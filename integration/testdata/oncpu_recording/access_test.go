// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package recording_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"
	"google.golang.org/protobuf/proto"

	apiv1 "github.com/ccfos/huatuo/apis/v1"
	nodeapi "github.com/ccfos/huatuo/apis/v1/node"
	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	"github.com/ccfos/huatuo/client"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers"
	profilinghandler "github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/job"
	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/types"
)

// Control only the Job lifecycle. A separate real Agent receives the requested result for each task.
type resultNode struct{}

func (n resultNode) StartOperation(ctx context.Context, host string, req *nodeapi.StartOperationRequest) (*nodeapi.Operation, error) {
	return n.GetOperation(ctx, host, req.RequestID)
}

func (resultNode) GetOperation(_ context.Context, host, id string) (*nodeapi.Operation, error) {
	op := &nodeapi.Operation{RequestID: id, Status: nodeapi.OperationStatusTerminal}
	switch host {
	case "running":
		op.Status = nodeapi.OperationStatusRunning
	case "failed":
		reason := string(nodeapi.ErrorCodeExecutionFailed)
		op.Terminal = &nodeapi.OperationTerminal{Outcome: nodeapi.OperationOutcomeFailed, Reason: &reason}
	case "unknown":
		return nil, &client.NodeError{StatusCode: http.StatusNotFound, Code: nodeapi.ErrorCodeOperationNotFound}
	default:
		op.Terminal = &nodeapi.OperationTerminal{Outcome: nodeapi.OperationOutcomeCompleted}
	}
	return op, nil
}

func (resultNode) StopOperation(_ context.Context, _, id string) (*nodeapi.Operation, error) {
	return &nodeapi.Operation{RequestID: id, Status: nodeapi.OperationStatusTerminal, Terminal: &nodeapi.OperationTerminal{Outcome: nodeapi.OperationOutcomeStopped}}, nil
}

func waitForJob(t *testing.T, jobs *job.Manager, id string, status job.Status, outcome job.Outcome) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		j, err := jobs.Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if j.Status == status {
			if status == job.StatusTerminal && (j.Terminal == nil || j.Terminal.Outcome != outcome) {
				t.Fatalf("terminal result %+v, want %s", j.Terminal, outcome)
			}
			return
		}
	}
	t.Fatalf("Job %s did not reach %s", id, status)
}

func startResultAPI(t *testing.T, jobs *job.Manager, summaries *store.Store, recordings *store.RecordingStore) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	read := []string{"GET /v1/profiling/**"}
	server, err := handlers.Start(&handlers.ServerOptions{
		Addr: addr, JobManager: jobs, ProfileStorage: summaries, RecordingStorage: recordings,
		ProfilingConfig: profilinghandler.Config{DashboardBaseURL: "https://grafana.example/d"},
		AuthUsers: []httpserver.UserConfig{
			{ID: "owner", BearerToken: "owner", Permissions: read},
			{ID: "other", BearerToken: "other", Permissions: read},
			{ID: "admin", BearerToken: "admin", IsAdmin: true},
			{ID: "restricted", BearerToken: "restricted", Permissions: []string{"GET /v1/profiling/*/raw"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return "http://" + addr + "/v1/profiling/"
}

func sendSummaryWindow(t *testing.T, ctx context.Context, id string) *toolstream.Client {
	t.Helper()
	client, err := toolstream.NewClient(&toolstream.ClientOptions{
		SockPath: toolstream.DefaultSockPath, ServiceName: profiling.StoreServiceName,
		ToolName: "profiler", TaskID: id, Version: "3",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	window := types.AggregationWindow{
		ProfileType: profiling.ProfileTypeCpuSample,
		Aggregated: types.AggregatedProfile{
			TimeNanos: time.Now().UnixNano(),
			Frames:    []types.ProfileFrame{{Name: "work"}},
			Stacks:    [][]uint32{{0}},
			Samples:   []types.AggregatedSample{{UserStack: 1, Value: 40000000}},
		},
	}
	if err := client.Send(ctx, &window, toolstream.SendOptions{}); err != nil {
		t.Fatal(err)
	}
	return client
}

func newResultJobs(t *testing.T, dsn string) *job.Manager {
	t.Helper()
	policy := job.Policy{MaxJobsPerHost: 10, MaxTotalJobs: 10}
	jobs, err := job.NewManager(t.Context(), resultNode{}, &job.ManagerConfig{
		StoreDSN: dsn, ProfilingPolicy: policy, TracingPolicy: policy,
		StatusPollInterval: 20 * time.Millisecond, PendingTimeout: time.Minute,
		CompletionGracePeriod: time.Minute, NodeUnavailableGracePeriod: time.Second, JobRetentionPeriod: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := jobs.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return jobs
}

func createResultJob(t *testing.T, jobs *job.Manager, host string, kind profiling.ResultKind) string {
	t.Helper()
	j, err := jobs.Create(t.Context(), &job.CreateRequest{
		UserID: "owner", Hostname: host, Duration: time.Minute, Scope: observation.ScopeTypeHost,
		Spec: job.Spec{Profiling: &profiling.Spec{
			Type: profiling.TypeCPU, Language: profiling.LanguageC,
			Mode: profiling.ModeOnCPU, ResultKind: kind,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return j.ID
}

func checkPublishedResults(t *testing.T, agent string, cfg *store.Config, index string, recordings *store.RecordingStore) {
	ctx := t.Context()
	dsn := filepath.Join(t.TempDir(), "jobs.db")
	jobs := newResultJobs(t, dsn)
	summaries, err := store.NewFromConfig(ctx, *cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := summaries.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	base := startResultAPI(t, jobs, summaries, recordings)
	const (
		recording = "/results/recording"
		flame     = recording + "/flamegraph?"
		elapsed   = flame + "time_basis=elapsed_ns"
		first     = elapsed + "&start=120000000&end=140000000"
		second    = elapsed + "&start=140000000&end=160000000"
		wall      = flame + "time_basis=unix_ms&start=1735732800119&end=1735732800139"
	)
	get := func(t *testing.T, user, id, path string, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+id+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if user != "" {
			req.Header.Set("Authorization", "Bearer "+user)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != status {
			t.Fatalf("%s GET %s: got %d, want %d: %.256s", user, path, resp.StatusCode, status, body)
		}
		if path == recording && status == http.StatusOK {
			if resp.Header.Get("Content-Type") != "application/octet-stream" || resp.ContentLength != int64(len(body)) {
				t.Fatalf("recording headers: %v", resp.Header)
			}
		} else if strings.HasPrefix(path, flame) && status == http.StatusOK {
			if resp.Header.Get("Content-Type") != "application/proto" {
				t.Fatalf("flame graph headers: %v", resp.Header)
			}
		} else if !json.Valid(body) {
			t.Fatalf("%s: expected JSON, got %.256s", path, body)
		}
		return body
	}

	stopped := createResultJob(t, jobs, "running", profiling.ResultRecording)
	waitForJob(t, jobs, stopped, job.StatusRunning, "")
	for _, path := range []string{recording, first} {
		get(t, "owner", stopped, path, http.StatusConflict)
	}
	failed := createResultJob(t, jobs, "failed", profiling.ResultRecording)
	unknown := createResultJob(t, jobs, "unknown", profiling.ResultSummary)
	legacy := createResultJob(t, jobs, "legacy", "")
	wrongTask := createResultJob(t, jobs, "completed", profiling.ResultRecording)
	invalid := createResultJob(t, jobs, "completed", profiling.ResultRecording)
	const epoch = 1_735_732_800_000_000_000
	data := encode(t, stopped, 4,
		oncpu.ClockSnapshot{MonotonicNS: 0, RealtimeBeforeNS: epoch - 5, RealtimeAfterNS: epoch + 5},
		oncpu.ClockSnapshot{MonotonicNS: 160_000_000, RealtimeBeforeNS: epoch + 159_999_995, RealtimeAfterNS: epoch + 160_000_005},
	)
	t.Run("publish", func(t *testing.T) {
		startAgent(t, agent, cfg, index)
		for _, id := range []string{unknown, legacy} {
			sender := sendSummaryWindow(t, ctx, id)
			if err := sender.Send(ctx, nil, toolstream.SendOptions{End: true, Commit: true}); err != nil {
				t.Fatal(err)
			}
		}
		for id, body := range map[string][]byte{
			stopped: data, failed: encode(t, failed, 4),
			wrongTask: data, invalid: []byte("invalid trace"),
		} {
			var bounds *profiling.RecordingTimeRange
			if id == stopped {
				bounds = &profiling.RecordingTimeRange{StartUnixNS: epoch - 5, EndUnixNS: epoch + 160_000_005}
			}
			if err := sendRecording(ctx, id, body, true, bounds); err != nil {
				t.Fatal(err)
			}
		}
	})
	if t.Failed() {
		return
	}
	// Agent has exited. The active Job and stopped Job see the same publications.
	for _, path := range []string{recording, first} {
		get(t, "", stopped, path, http.StatusUnauthorized)
		get(t, "other", stopped, path, http.StatusForbidden)
		get(t, "restricted", "missing-job", path, http.StatusForbidden)
		get(t, "admin", stopped, path, http.StatusOK)
		get(t, "owner", stopped, path, http.StatusOK)
	}
	get(t, "owner", stopped, "/raw", http.StatusNotFound)
	if _, err := jobs.Stop(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	waitForJob(t, jobs, stopped, job.StatusTerminal, job.OutcomeStopped)
	get(t, "owner", stopped, "/raw", http.StatusNotFound)
	if !bytes.Equal(get(t, "owner", stopped, recording, http.StatusOK), data) {
		t.Fatal("changed recording")
	}
	waitForJob(t, jobs, failed, job.StatusTerminal, job.OutcomeFailed)
	waitForJob(t, jobs, unknown, job.StatusTerminal, job.OutcomeUnknown)
	waitForJob(t, jobs, legacy, job.StatusTerminal, job.OutcomeCompleted)
	get(t, "owner", failed, recording, http.StatusOK)
	get(t, "owner", failed, "/raw", http.StatusNotFound)
	get(t, "owner", unknown, "/raw", http.StatusOK)
	checkLink := func(id string, want bool) {
		t.Helper()
		var result serverapi.ProfilingJobResponse
		if err := json.Unmarshal(get(t, "owner", id, "", http.StatusOK), &result); err != nil {
			t.Fatal(err)
		}
		link := result.Data.ResultURL
		if (link != nil) != want || (link != nil && (!strings.Contains(*link, "from=1735732799999&orgId=1&to=1735732800161&") || !strings.Contains(*link, "var-task_id="+id+"&var-type=native.oncpu"))) {
			t.Fatalf("recording %s, want link=%t, got %+v", id, want, result.Data)
		}
	}
	checkLink(stopped, true)
	checkLink(failed, false) // No clock snapshots. Both relative selections below remain readable.
	get(t, "owner", unknown, recording, http.StatusNotFound)
	// The only interrupt occurs at 130 ms. Both adjacent ranges weigh 20 ms.
	for _, id := range []string{stopped, failed} {
		checkSelection(t, get(t, "owner", id, first, http.StatusOK), 20_000_000, true)
		checkSelection(t, get(t, "owner", id, second, http.StatusOK), 20_000_000, false)
	}
	checkSelection(t, get(t, "owner", stopped, wall, http.StatusOK), 20_000_000, true)
	checkSelection(t, get(t, "owner", stopped, elapsed+"&start=130000000&end=130000001", http.StatusOK), 10_000_000, true)
	checkSelection(t, get(t, "owner", stopped, elapsed+"&start=131000000&end=132000000", http.StatusOK), 0, false)
	checkSelectionError(t, get(t, "owner", stopped, elapsed+"&start=161000000&end=162000000", http.StatusBadRequest), serverapi.ErrorCodeSelectionOutsideRecording)
	checkSelectionError(t, get(t, "owner", failed, wall, http.StatusConflict), serverapi.ErrorCodeRecordingClockUncertain)
	uncertain := flame + "time_basis=unix_ms&start=1735732800120&end=1735732800140"
	checkSelectionError(t, get(t, "owner", stopped, uncertain, http.StatusConflict), serverapi.ErrorCodeRecordingClockUncertain)
	get(t, "owner", stopped, elapsed+"&start=15&end=15", http.StatusBadRequest)
	get(t, "owner", stopped, flame+"start=1&end=2", http.StatusBadRequest)
	get(t, "owner", unknown, first, http.StatusNotFound)
	get(t, "owner", legacy, first, http.StatusNotFound)
	get(t, "owner", wrongTask, first, http.StatusServiceUnavailable)
	get(t, "owner", legacy, "/raw", http.StatusOK)
	get(t, "owner", legacy, recording, http.StatusNotFound)
	get(t, "owner", wrongTask, recording, http.StatusServiceUnavailable)
	get(t, "owner", invalid, recording, http.StatusServiceUnavailable)
	// An oversized publication must be rejected before fetching its blocks.
	es(t, http.MethodPost, cfg.Addresses[0]+"/"+index+"/_update/"+invalid+":native.oncpu:1:published",
		`{"doc":{"total_bytes":67108865,"block_count":65}}`)
	get(t, "owner", invalid, recording, http.StatusRequestEntityTooLarge)
	for _, blocked := range []string{cfg.Index, index} {
		t.Run("deny-"+blocked, func(t *testing.T) {
			settings := cfg.Addresses[0] + "/" + blocked + "/_settings"
			es(t, http.MethodPut, settings, `{"index.blocks.read":true}`)
			defer es(t, http.MethodPut, settings, `{"index.blocks.read":false}`)
			checkLink(stopped, blocked == cfg.Index)
			if blocked == cfg.Index {
				get(t, "owner", stopped, recording, http.StatusOK)
				checkSelection(t, get(t, "owner", stopped, first, http.StatusOK), 20_000_000, true)
				get(t, "owner", legacy, "/raw", http.StatusServiceUnavailable)
			} else {
				get(t, "owner", legacy, "/raw", http.StatusOK)
				get(t, "owner", stopped, recording, http.StatusServiceUnavailable)
				get(t, "owner", stopped, first, http.StatusServiceUnavailable)
			}
		})
	}
	es(t, http.MethodDelete, cfg.Addresses[0]+"/"+index+"/_doc/"+stopped+":native.oncpu:1:block:0", "")
	get(t, "owner", stopped, recording, http.StatusServiceUnavailable)
	get(t, "owner", stopped, first, http.StatusServiceUnavailable)
	// Navigation checks the marker only. Downloads still verify every block.
	checkLink(stopped, true)
	es(t, http.MethodDelete, cfg.Addresses[0]+"/"+index+"/_doc/"+stopped+":native.oncpu:1:published", "")
	checkLink(stopped, false)
	get(t, "owner", stopped, recording, http.StatusNotFound)
	// Simulate retention removing the Job while ES still holds its recording.
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "DELETE FROM jobs WHERE id = ?", failed); err != nil {
		t.Fatal(err)
	}
	get(t, "admin", failed, recording, http.StatusNotFound)
	get(t, "admin", failed, first, http.StatusNotFound)
}

func checkSelection(t *testing.T, body []byte, weight int64, interrupt bool) {
	t.Helper()
	var result querierv1.SelectMergeStacktracesResponse
	if err := proto.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	graph := result.Flamegraph
	if graph == nil || graph.Total != weight || slices.Contains(graph.Names, "apic_timer_interrupt_[k]") != interrupt {
		t.Fatalf("expected total %d, interrupt %t, got %v", weight, interrupt, graph)
	}
	if weight != 0 && (!slices.Contains(graph.Names, "[comm=worker,pid=10]") || !slices.Contains(graph.Names, "work")) {
		t.Fatalf("missing group or user frame: %v", graph)
	}
	t.Logf("selected weight_ns=%d interrupt=%t", graph.Total, interrupt)
}

func checkSelectionError(t *testing.T, body []byte, want apiv1.ErrorCode) {
	t.Helper()
	var result apiv1.ErrorResponse
	if err := json.Unmarshal(body, &result); err != nil || result.Error.Code != want {
		t.Fatalf("expected %s, got %s (%v)", want, body, err)
	}
}

// Search can return valid hits before reporting a timeout, failed shard or lost scroll.
func TestDashboardOptions(t *testing.T) {
	jobs := newResultJobs(t, filepath.Join(t.TempDir(), "jobs.db"))
	ids := []string{
		createResultJob(t, jobs, "probe", profiling.ResultRecording),
		createResultJob(t, jobs, "probe", profiling.ResultRecording),
	}
	slices.Sort(ids)
	hit := func(id string, startNS int64) map[string]any {
		return map[string]any{
			"_id": id + ":native.oncpu:1:published", "_index": "recordings",
			"_source": map[string]any{
				"source": "native.oncpu", "version": 1, "task_id": id, "region": "lab", "hostname": "probe",
				"block_count": 1, "total_bytes": 1, "sha256": strings.Repeat("1", 64),
				"time_range": map[string]int64{"start_unix_ns": startNS, "end_unix_ns": startNS + 5_000_000_000},
			},
		}
	}
	// Give the later capture the smaller ID so sorting by caption fails.
	const start = 1_100_000_000
	first, second := hit(ids[0], start+1), hit(ids[1], start)
	both := []string{"probe", "summary-host"}
	summary := []string{"summary-host"}
	for _, tc := range []struct {
		name               string
		hits               []any
		summaryTimeout     bool
		recordingTimeout   bool
		failedShard        bool
		lostScroll         bool
		wantIDs, wantHosts []string // nil expects HTTP 502, an empty slice expects HTTP 200 and [].
	}{
		{name: "one nanosecond apart", hits: []any{first, second}, wantIDs: ids, wantHosts: both},
		{name: "reversed IDs", hits: []any{hit(ids[1], start+2), first}, wantIDs: []string{ids[1], ids[0]}, wantHosts: both},
		{name: "equal timestamps", hits: []any{second, hit(ids[0], start)}, wantIDs: ids, wantHosts: both},
		{name: "different seconds", hits: []any{hit(ids[0], start+1_000_000_000), second}, wantIDs: ids, wantHosts: both},
		{name: "empty", wantIDs: []string{}, wantHosts: summary},
		{name: "timeout before hits", recordingTimeout: true, wantHosts: summary},
		{name: "timeout with hits", recordingTimeout: true, hits: []any{second}, wantHosts: summary},
		{name: "failed shard", failedShard: true, hits: []any{second}, wantHosts: summary},
		{name: "lost scroll", lostScroll: true, hits: []any{second}, wantHosts: summary},
		{name: "summary unavailable", summaryTimeout: true, hits: []any{first, second}, wantIDs: ids, wantHosts: []string{"probe"}},
		{name: "both failed", summaryTimeout: true, recordingTimeout: true, hits: []any{second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Elastic-Product", "Elasticsearch")
				switch r.URL.Path {
				case "/":
					_, _ = io.WriteString(w, `{"version":{"number":"8.15.5"}}`)
				case "/summaries/_search":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"timed_out":    tc.summaryTimeout,
						"aggregations": map[string]any{"sterms#terms": map[string]any{"buckets": []any{map[string]any{"key": "summary-host", "doc_count": 1}}}},
					})
				case "/recordings/_search":
					failed := 0
					if tc.failedShard {
						failed = 1
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"_scroll_id": "probe", "timed_out": tc.recordingTimeout, "_shards": map[string]int{"failed": failed},
						"hits": map[string]any{"hits": tc.hits},
					})
				case "/_search/scroll":
					switch {
					case r.Method == http.MethodDelete:
						_, _ = io.WriteString(w, `{"succeeded":true,"num_freed":1}`)
					case tc.lostScroll:
						http.Error(w, `{"error":{"type":"search_context_missing_exception","reason":"next page unavailable"}}`, http.StatusBadRequest)
					default:
						_, _ = io.WriteString(w, `{"_scroll_id":"probe","hits":{"hits":[]}}`)
					}
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(backend.Close)
			cfg := store.Config{Addresses: []string{backend.URL}, Index: "summaries"}
			summaries, err := store.NewFromConfig(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = summaries.Close(context.Background()) })
			recordings, err := store.NewRecordingStore(t.Context(), cfg, "recordings")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = recordings.Close(context.Background()) })
			base := startResultAPI(t, jobs, summaries, recordings)
			endpoint := strings.TrimSuffix(base, "/v1/profiling/") + "/v1/grafana/profiling/options?from=1000&to=8000&"
			checkDashboardOptions(t, endpoint+"field=id&scope=host&type=native.oncpu", tc.wantIDs)
			checkDashboardOptions(t, endpoint+"field=hostname", tc.wantHosts)
		})
	}
}

func checkDashboardOptions(t *testing.T, endpoint string, want []string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer admin")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if want == nil {
		if resp.StatusCode != http.StatusBadGateway {
			t.Errorf("%s: got %d, want 502", endpoint, resp.StatusCode)
		}
		return
	}
	var rows []struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatalf("%s: HTTP %d: %v", endpoint, resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || rows == nil || len(rows) != len(want) {
		t.Fatalf("%s: got HTTP %d %v, want 200 %v", endpoint, resp.StatusCode, rows, want)
	}
	for i, row := range rows {
		if row.Value != want[i] {
			t.Fatalf("%s: got %v, want %v", endpoint, rows, want)
		}
	}
}
