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

package autotracing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/document"
	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/procfs/blockdevice"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/storage/localfile"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"

	promblockdevice "github.com/prometheus/procfs/blockdevice"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A blocking backend observes the real writer path before persistence completes.
type blockingIOTracingBackend struct {
	driver.Backend
	started chan driver.Record
	release chan struct{}
	saveErr error
}

func (*blockingIOTracingBackend) Init(context.Context, string, []driver.Index) error {
	return nil
}

func (b *blockingIOTracingBackend) Save(
	ctx context.Context,
	record driver.Record,
	_ driver.SaveOptions,
) error {
	b.started <- record
	select {
	case <-b.release:
		return b.saveErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*blockingIOTracingBackend) Close(context.Context) error { return nil }

func TestHandleIOTracingEventCompletesAfterSave(t *testing.T) {
	const overflow = "IO profile aggregation overflow: 4 operations counted in host totals without process, container, or stack attribution"

	exitErr := errors.New("child failed")
	saveErr := errors.New("save failed")
	for _, test := range []struct {
		name             string
		exitErr          error
		saveErr          error
		profileMode      string
		profileError     string
		wantProfileError string
		publishErr       error
	}{
		{name: "success"},
		{
			name:        "profile published",
			profileMode: "valid",
		},
		{
			name:             "overflow warning published with event and profile",
			profileMode:      "valid",
			profileError:     overflow,
			wantProfileError: overflow,
		},
		{
			name:             "invalid supplement preserves original",
			profileMode:      "invalid",
			wantProfileError: "IO event requires one complete capture with a valid time range",
		},
		{
			name:             "decode failure preserves collection warning",
			profileMode:      "invalid",
			profileError:     "IO profile stack map rejected 1 sample",
			wantProfileError: "IO profile stack map rejected 1 sample. IO event requires one complete capture with a valid time range",
		},
		{
			name:             "publication failure preserves original",
			profileMode:      "valid",
			publishErr:       errors.New("storage unavailable"),
			wantProfileError: "publish IO profile: storage unavailable",
		},
		{name: "failed child keeps partial report", exitErr: exitErr},
		{name: "save failure", saveErr: saveErr},
		{name: "child and save failure", exitErr: exitErr, saveErr: saveErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			taskID := t.Name()
			var profileLogs bytes.Buffer
			if test.wantProfileError != "" {
				log.SetOutput(&profileLogs)
				t.Cleanup(func() { log.SetOutput(os.Stdout) })
			}
			backend := &blockingIOTracingBackend{
				started: make(chan driver.Record, 1),
				release: make(chan struct{}),
				saveErr: test.saveErr,
			}
			driver.RegisterBackend("localfile", func(*driver.Config) (driver.Backend, error) {
				return backend, nil
			})
			t.Cleanup(func() {
				driver.RegisterBackend("localfile", func(cfg *driver.Config) (driver.Backend, error) {
					return localfile.NewBackend(cfg.LocalFilePath, cfg.LocalFileRotationSize, cfg.LocalFileMaxRotation), nil
				})
			})
			store, err := tracingstore.NewFromConfig(t.Context(), tracingstore.Config{
				LocalFile: &tracingstore.LocalFileConfig{
					Path:            t.TempDir(),
					RotationSizeMiB: 1,
					MaxRotatedFiles: 1,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				tracing.DisableDocumentWriter()
				if err := store.Close(context.Background()); err != nil {
					t.Errorf("close tracing store: %v", err)
				}
			})
			if err := tracing.EnableDocumentWriter(store, document.New(&observation.Metadata{
				Region:   "test-region",
				Hostname: "test-node",
			})); err != nil {
				t.Fatal(err)
			}
			pending := &pendingIOTracingCondition{
				conditionSnapshot: &types.IOConditionSnapshot{
					Type:     string(ioReasonUtil),
					Device:   "sda",
					IOStatus: types.IODiskStatus{IOUtil: 95},
				},
				startedTimestamp: timeutil.Now(),
				received:         make(chan struct{}),
				result:           make(chan error, 1),
			}
			var supplement *types.ProfilingWindow
			if test.profileMode != "" {
				window := &types.ProfilingWindow{ProfileType: "invalid"}
				if test.profileMode == "valid" {
					builder := ioprofile.NewBuilder(time.Now().Add(-2*time.Second).UnixNano(), int64(time.Second))
					if err := builder.Add([]types.ProfileFrame{{Name: "writer"}}, []types.ProfileLabel{
						types.ProfilePIDLabel(42),
						types.ProfileStringLabel("direction", "write"),
						types.ProfileStringLabel("attribution", "other"),
						types.ProfileStringLabel("cgroup_css", "0"),
						types.ProfileStringLabel("cgroup_id", "0"),
						types.ProfileStringLabel("result", "success"),
					}, ioprofile.Stats{
						Bytes:      4096,
						Count:      1,
						DurationNS: 1000,
					}); err != nil {
						t.Fatal(err)
					}
					profile, err := builder.Profile(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					window = &types.ProfilingWindow{
						ProfileType: ioprofile.ProfileType,
						Profile:     profile,
					}
				}
				supplement = window
			}
			pendingIOConditions.Store(taskID, pending)
			report := &types.IOTracingSnapshot{
				IOProfile:      supplement,
				IOProfileError: test.profileError,
				Processes: []types.ProcessFileIOStats{{
					PID:               42,
					Comm:              "writer",
					ContainerHostname: "original-process-host",
					TotalDiskWriteBps: 4096,
				}},
				StallStacks: []types.IOScheduleEvent{{
					PID: 42, TID: 43, CPU: 2, Comm: "writer", ScheduleLatencyUS: 2500,
					ContainerHostname: "original-stall-host", Stack: []string{"io_schedule"},
				}},
			}
			if test.exitErr != nil {
				report.FailureReason = types.IOTracingFailureReader
			}
			waitDone := make(chan error, 1)
			go func() {
				waitDone <- waitForSnapshotAfterExit(t.Context(), taskID, pending, test.exitErr, time.Second, time.Second)
			}()
			select {
			case err := <-waitDone:
				t.Fatalf("wait returned before snapshot delivery: %v", err)
			case <-time.After(10 * time.Millisecond):
			}
			if value, ok := pendingIOConditions.Load(taskID); !ok || value != pending {
				t.Fatal("child exit did not retain its pending condition snapshot")
			}
			handlerDone := make(chan error, 1)
			handlerStopped := make(chan struct{})
			type publication struct {
				id     string
				window *types.ProfilingWindow
			}
			published := make(chan publication, 1)
			go func() {
				defer close(handlerStopped)
				handlerDone <- saveIotracingEvent(t.Context(),
					&toolstream.Request[types.IOTracingSnapshot]{TaskID: taskID, Data: report},
					func(_ context.Context, id string, window *types.ProfilingWindow) error {
						published <- publication{id: id, window: window}
						return test.publishErr
					})
			}()
			t.Cleanup(func() {
				select {
				case <-backend.release:
				default:
					close(backend.release)
				}
				select {
				case <-handlerStopped:
				case <-time.After(time.Second):
					t.Error("handler did not stop after releasing save")
				}
				pendingIOConditions.Delete(taskID)
			})
			var record driver.Record
			select {
			case record = <-backend.started:
			case <-time.After(time.Second):
				t.Fatal("save did not start")
			}
			var document struct {
				TracerID         string             `json:"tracer_id"`
				TracerName       string             `json:"tracer_name"`
				TracerRunType    string             `json:"tracer_type"`
				StartedTimestamp timeutil.Timestamp `json:"started_timestamp"`
				TracerData       ioStatusData       `json:"tracer_data"`
			}
			if err := json.Unmarshal(record.Data, &document); err != nil {
				t.Fatal(err)
			}
			if document.TracerID != taskID || document.TracerName != types.TracerNameIOTracing ||
				document.TracerRunType != types.TracerRunTypeAutotracing ||
				!document.StartedTimestamp.Equal(pending.startedTimestamp.Time) {
				t.Fatalf("saved document metadata = %+v", document)
			}
			wantData := ioStatusData{
				IOPayload: types.IOPayload{
					Condition:     pending.conditionSnapshot,
					FailureReason: report.FailureReason,
					Processes:     report.Processes,
					StallStacks:   report.StallStacks,
				},
			}
			assert.NotContains(t, string(record.Data), `"io_profile"`)
			wantData.IOProfileError = test.wantProfileError
			if test.profileMode == "valid" {
				require.Len(t, published, 1)
				result := <-published
				assert.Equal(t, taskID, result.id)
				assert.Equal(t, ioprofile.ProfileType, result.window.ProfileType)
				require.Len(t, result.window.Profile.Sample, 1)
				assert.Equal(t, []int64{4096, 1, 1000}, result.window.Profile.Sample[0].Value)
				// This sample has no start time, so a PID match alone cannot supply its hostname.
				assert.NotContains(t, result.window.Profile.StringTable, "original-process-host")
				assert.NotContains(t, result.window.Profile.StringTable, "original-stall-host")
				assert.NotContains(t, result.window.Profile.StringTable, "cgroup_css")
				assert.NotContains(t, result.window.Profile.StringTable, "cgroup_id")
				if test.profileError != "" {
					require.Len(t, result.window.Profile.Comment, 1)
					assert.Equal(t, test.profileError, result.window.Profile.StringTable[result.window.Profile.Comment[0]])
					assert.Empty(t, result.window.DroppedSamples)
				} else {
					assert.Empty(t, result.window.Profile.Comment)
				}
				if test.publishErr == nil {
					assert.EqualValues(t, time.Second, result.window.Profile.DurationNanos)
					assert.Equal(t, "ready", document.TracerData.ProfileStatus)
					wantData.ProfileStatus = "ready"
					assert.NotContains(t, string(record.Data), "frame_table")
				}
			} else {
				select {
				case unexpected := <-published:
					t.Fatalf("unexpected publication for %q: %v", test.profileMode, unexpected.id)
				default:
				}
			}
			if !reflect.DeepEqual(document.TracerData, wantData) {
				t.Fatalf("saved snapshot = %+v, want %+v", document.TracerData, wantData)
			}
			if _, ok := pendingIOConditions.Load(taskID); ok {
				t.Fatal("handler retained the delivered pending condition snapshot")
			}
			select {
			case <-pending.received:
			default:
				t.Fatal("handler did not signal snapshot receipt before save")
			}
			select {
			case err := <-waitDone:
				t.Fatalf("snapshot wait completed before save returned: %v", err)
			case <-time.After(10 * time.Millisecond):
			}
			close(backend.release)
			select {
			case err := <-handlerDone:
				if !errors.Is(err, test.saveErr) {
					t.Fatalf("handler error = %v, want %v", err, test.saveErr)
				}
			case <-time.After(time.Second):
				t.Fatal("handler did not finish after save returned")
			}
			if test.wantProfileError != "" {
				reported := profileLogs.String()
				assert.Equal(t, 1, strings.Count(reported, "iotracing IO profile is incomplete"))
				assert.Contains(t, reported, taskID)
				assert.Contains(t, reported, wantData.IOProfileError)
			}
			select {
			case err := <-waitDone:
				if (test.exitErr == nil && test.saveErr == nil && err != nil) ||
					(test.exitErr != nil && !errors.Is(err, test.exitErr)) ||
					(test.saveErr != nil && !errors.Is(err, test.saveErr)) {
					t.Fatalf("wait error = %v, want child %v and save %v", err, test.exitErr, test.saveErr)
				}
			case <-time.After(time.Second):
				t.Fatal("snapshot wait did not finish after save returned")
			}
		})
	}
}

func TestWaitForSnapshotExitConditions(t *testing.T) {
	for _, test := range []struct {
		name          string
		hasSnapshot   bool
		isCanceled    bool
		exitError     error
		reportTimeout time.Duration
		saveTimeout   time.Duration
		wantError     string
	}{
		{
			name: "snapshot not received", reportTimeout: time.Millisecond, saveTimeout: time.Second,
			wantError: "iotracing exited without sending a snapshot",
		},
		{
			name: "snapshot save", hasSnapshot: true, reportTimeout: time.Second, saveTimeout: time.Millisecond,
			wantError: "timed out waiting for iotracing snapshot save",
		},
		{
			name: "canceled after failed child", isCanceled: true, exitError: errors.New("child failed"),
			reportTimeout: time.Second, saveTimeout: time.Second,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			taskID := t.Name()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pending := &pendingIOTracingCondition{
				received: make(chan struct{}),
				result:   make(chan error, 1),
			}
			if test.hasSnapshot {
				close(pending.received)
			} else {
				pendingIOConditions.Store(taskID, pending)
				t.Cleanup(func() { pendingIOConditions.Delete(taskID) })
			}
			if test.isCanceled {
				cancel()
			}

			err := waitForSnapshotAfterExit(
				ctx,
				taskID,
				pending,
				test.exitError,
				test.reportTimeout,
				test.saveTimeout,
			)
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("waitForSnapshotAfterExit() error = %v, want nil", err)
				}
			} else if err == nil || err.Error() != test.wantError {
				t.Fatalf("waitForSnapshotAfterExit() error = %v, want %q", err, test.wantError)
			}
			if _, ok := pendingIOConditions.Load(taskID); ok {
				t.Fatal("snapshot wait retained its pending condition snapshot")
			}
		})
	}
}

func TestNewIOTracer(t *testing.T) {
	tests := []struct {
		name          string
		updateConfig  func(*Config)
		expectedError string
	}{
		{
			name: "valid config",
		},
		{
			name: "zero read throughput threshold",
			updateConfig: func(config *Config) {
				config.IOTracing.RbpsThreshold = 0
			},
			expectedError: "io read bps threshold must be positive",
		},
		{
			name: "zero write throughput threshold",
			updateConfig: func(config *Config) {
				config.IOTracing.WbpsThreshold = 0
			},
			expectedError: "io write bps threshold must be positive",
		},
		{
			name: "zero utilization threshold",
			updateConfig: func(config *Config) {
				config.IOTracing.UtilThreshold = 0
			},
			expectedError: "io util threshold must be positive",
		},
		{
			name: "zero await threshold",
			updateConfig: func(config *Config) {
				config.IOTracing.AwaitThreshold = 0
			},
			expectedError: "io await threshold must be positive",
		},
		{
			name: "zero tracing duration",
			updateConfig: func(config *Config) {
				config.IOTracing.RunTracingToolTimeout = 0
			},
			expectedError: "io tracing duration must be positive",
		},
		{
			name: "zero process limit",
			updateConfig: func(config *Config) {
				config.IOTracing.MaxProcDump = 0
			},
			expectedError: "io max process dump must be positive",
		},
		{
			name: "zero file limit",
			updateConfig: func(config *Config) {
				config.IOTracing.MaxFilesPerProcDump = 0
			},
			expectedError: "io max files per process dump must be positive",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validIOTracingConfig()
			if test.updateConfig != nil {
				test.updateConfig(config)
			}

			tracer, err := newIOTracer(config)
			if test.expectedError == "" {
				if err != nil {
					t.Fatalf("newIOTracer() error = %v", err)
				}
				if tracer == nil {
					t.Fatal("newIOTracer() returned nil tracer")
				}

				return
			}
			if err == nil {
				t.Fatalf("newIOTracer() error = nil, want %q", test.expectedError)
			}
			if !strings.Contains(err.Error(), test.expectedError) {
				t.Fatalf("newIOTracer() error = %q, want substring %q", err, test.expectedError)
			}
		})
	}
}

func TestNewIOTracerBindsConfig(t *testing.T) {
	config := validIOTracingConfig()

	tracer, err := newIOTracer(config)
	if err != nil {
		t.Fatalf("newIOTracer() error = %v", err)
	}

	config.IOTracing.RbpsThreshold = 999
	config.IOTracing.RunTracingToolTimeout = 999
	config.IOTracing.MaxProcDump = 999
	config.IOTracing.MaxFilesPerProcDump = 999

	if tracer.thresholds.RBPSThreshold != 1 {
		t.Errorf("read bps threshold = %d, want 1", tracer.thresholds.RBPSThreshold)
	}
	if tracer.runDurationSeconds != 5 {
		t.Errorf("run duration = %d, want 5", tracer.runDurationSeconds)
	}
	if tracer.maxProcesses != 10 {
		t.Errorf("max processes = %d, want 10", tracer.maxProcesses)
	}
	if tracer.maxFilesPerProcess != 5 {
		t.Errorf("max files per process = %d, want 5", tracer.maxFilesPerProcess)
	}
}

func validIOTracingConfig() *Config {
	config := &Config{}
	config.IOTracing.RbpsThreshold = 1
	config.IOTracing.WbpsThreshold = 1
	config.IOTracing.UtilThreshold = 1
	config.IOTracing.AwaitThreshold = 1
	config.IOTracing.RunTracingToolTimeout = 5
	config.IOTracing.MaxProcDump = 10
	config.IOTracing.MaxFilesPerProcDump = 5
	return config
}

func metricTestSnapshot(
	at time.Time,
	device string,
	major,
	minor uint32,
	stats *promblockdevice.IOStats,
) *rawDiskstatsSnapshot {
	disk := blockdevice.Diskstats{
		Info: promblockdevice.Info{
			DeviceName:  device,
			MajorNumber: major,
			MinorNumber: minor,
		},
		IOStats: *stats,
	}
	return &rawDiskstatsSnapshot{
		timestamp: at,
		devices:   map[string]blockdevice.Diskstats{device: disk},
		order:     []string{device},
	}
}

func TestNewIOTracingRegistersDiagnosticsOnly(t *testing.T) {
	previousConfig := configSnapshot()
	t.Cleanup(func() { Set(previousConfig) })
	Set(validIOTracingConfig())

	attr, err := newIOTracing()
	require.NoError(t, err)
	assert.Equal(t, tracing.FlagTracing, attr.Flag)
}

// Diskstats snapshots, elapsed time, and counter transitions.

func TestBuildDiskMetricConvertsDiskstatsDeltas(t *testing.T) {
	previous := blockdevice.Diskstats{
		IOStats: promblockdevice.IOStats{
			ReadIOs:         10,
			ReadSectors:     100,
			ReadTicks:       20,
			WriteIOs:        15,
			WriteSectors:    200,
			WriteTicks:      30,
			IOsTotalTicks:   250,
			WeightedIOTicks: 200,
		},
	}
	current := blockdevice.Diskstats{
		IOStats: promblockdevice.IOStats{
			ReadIOs:         15,
			ReadSectors:     112,
			ReadTicks:       45,
			WriteIOs:        22,
			WriteSectors:    222,
			WriteTicks:      72,
			IOsTotalTicks:   2150,
			WeightedIOTicks: 5200,
		},
	}

	got, ok := buildDiskMetric(&previous, &current, 2*time.Second)
	require.True(t, ok)
	assert.Equal(t, diskMetricStatus{
		ReadBPS:    3072,
		ReadIOPS:   2.5,
		ReadAwait:  5,
		WriteBPS:   5632,
		WriteIOPS:  3.5,
		WriteAwait: 6,
		IOUtil:     95,
		QueueSize:  2.5,
	}, got)
}

func TestBuildDiskMetricRejectsInvalidWindows(t *testing.T) {
	previous := blockdevice.Diskstats{
		Info: promblockdevice.Info{
			MajorNumber: 8,
			MinorNumber: 0,
		},
		IOStats: promblockdevice.IOStats{
			ReadIOs:         10,
			ReadSectors:     100,
			ReadTicks:       20,
			WriteIOs:        10,
			WriteSectors:    100,
			WriteTicks:      20,
			IOsTotalTicks:   20,
			WeightedIOTicks: 20,
		},
	}

	tests := []struct {
		name   string
		mutate func(*blockdevice.Diskstats)
	}{
		{name: "major changed", mutate: func(s *blockdevice.Diskstats) { s.MajorNumber++ }},
		{name: "minor changed", mutate: func(s *blockdevice.Diskstats) { s.MinorNumber++ }},
		{name: "read IOs reset", mutate: func(s *blockdevice.Diskstats) { s.ReadIOs-- }},
		{name: "read sectors reset", mutate: func(s *blockdevice.Diskstats) { s.ReadSectors-- }},
		{name: "read ticks reset", mutate: func(s *blockdevice.Diskstats) { s.ReadTicks-- }},
		{name: "write IOs reset", mutate: func(s *blockdevice.Diskstats) { s.WriteIOs-- }},
		{name: "write sectors reset", mutate: func(s *blockdevice.Diskstats) { s.WriteSectors-- }},
		{name: "write ticks reset", mutate: func(s *blockdevice.Diskstats) { s.WriteTicks-- }},
		{name: "IO ticks reset", mutate: func(s *blockdevice.Diskstats) { s.IOsTotalTicks-- }},
		{name: "weighted IO ticks reset", mutate: func(s *blockdevice.Diskstats) { s.WeightedIOTicks-- }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			current := previous
			test.mutate(&current)
			_, ok := buildDiskMetric(&previous, &current, time.Second)
			assert.False(t, ok)
		})
	}
}

func TestBuildDiskStatusSnapshotDropsInvalidAndDisappearedDevices(t *testing.T) {
	start := time.Unix(100, 0)
	previous := &rawDiskstatsSnapshot{
		timestamp: start,
		devices: map[string]blockdevice.Diskstats{
			"sda": {
				Info: promblockdevice.Info{
					DeviceName:  "sda",
					MajorNumber: 8,
					MinorNumber: 0,
				},
			},
			"sdb": {
				Info: promblockdevice.Info{
					DeviceName:  "sdb",
					MajorNumber: 8,
					MinorNumber: 16,
				},
				IOStats: promblockdevice.IOStats{ReadSectors: 10},
			},
			"sdc": {
				Info: promblockdevice.Info{
					DeviceName:  "sdc",
					MajorNumber: 8,
					MinorNumber: 32,
				},
			},
		},
		order: []string{"sda", "sdb", "sdc"},
	}
	current := &rawDiskstatsSnapshot{
		timestamp: start.Add(time.Second),
		devices: map[string]blockdevice.Diskstats{
			"sda": {
				Info: promblockdevice.Info{
					DeviceName:  "sda",
					MajorNumber: 8,
					MinorNumber: 0,
				},
			},
			"sdb": {
				Info: promblockdevice.Info{
					DeviceName:  "sdb",
					MajorNumber: 8,
					MinorNumber: 16,
				},
				IOStats: promblockdevice.IOStats{ReadSectors: 9},
			},
		},
		order: []string{"sda", "sdb"},
	}

	got := buildDiskStatusSnapshot(previous, current)
	assert.Equal(t, []string{"sda"}, got.order)
	assert.Contains(t, got.devices, "sda")
	assert.NotContains(t, got.devices, "sdb")
	assert.NotContains(t, got.devices, "sdc")
	history := map[string]diskMetricStatus{"sda": {}, "sdb": {}, "sdc": {}}
	evaluateThresholds(current, got, history, ioThresholds{})
	assert.Equal(t, map[string]diskMetricStatus{"sda": {}}, history)
}

func TestIsMonitoredDiskFiltersPartitionsAndPseudoDevices(t *testing.T) {
	originalPrefix := filepath.Dir(procfs.DefaultPath())
	procfs.RootPrefix(t.TempDir())
	t.Cleanup(func() {
		procfs.RootPrefix(originalPrefix)
	})

	wholeDevicePath := filepath.Join(
		procfs.DefaultPathByType("sys"),
		"dev",
		"block",
		"8:0",
	)
	require.NoError(t, os.MkdirAll(wholeDevicePath, 0o755))

	partitionPath := filepath.Join(
		procfs.DefaultPathByType("sys"),
		"dev",
		"block",
		"8:1",
	)
	require.NoError(t, os.MkdirAll(partitionPath, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(partitionPath, "partition"),
		[]byte("1\n"),
		0o600,
	))

	tests := []struct {
		name string
		stat *blockdevice.Diskstats
		want bool
	}{
		{
			name: "whole disk",
			stat: &blockdevice.Diskstats{
				Info: promblockdevice.Info{
					DeviceName:  "sda",
					MajorNumber: 8,
					MinorNumber: 0,
				},
			},
			want: true,
		},
		{
			name: "partition",
			stat: &blockdevice.Diskstats{
				Info: promblockdevice.Info{
					DeviceName:  "sda1",
					MajorNumber: 8,
					MinorNumber: 1,
				},
			},
		},
		{
			name: "loop",
			stat: &blockdevice.Diskstats{
				Info: promblockdevice.Info{DeviceName: "loop0", MajorNumber: 8},
			},
		},
		{
			name: "ram",
			stat: &blockdevice.Diskstats{
				Info: promblockdevice.Info{DeviceName: "ram0", MajorNumber: 8},
			},
		},
		{
			name: "zram",
			stat: &blockdevice.Diskstats{
				Info: promblockdevice.Info{DeviceName: "zram0", MajorNumber: 8},
			},
		},
		{
			name: "floppy",
			stat: &blockdevice.Diskstats{
				Info: promblockdevice.Info{DeviceName: "fd0", MajorNumber: 8},
			},
		},
	}

	// Pseudo names also resolve to the valid 8:0 whole-device fixture, so
	// missing sysfs cannot hide a regression in the name exclusion rule.
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, isMonitoredDisk(test.stat))
		})
	}
}

func TestMDSnapshotDoesNotTriggerDiagnostic(t *testing.T) {
	status := diskMetricStatus{IOUtil: 100}
	snapshot := &diskStatusSnapshot{
		devices: map[string]diskMetricStatus{"md0": status},
		order:   []string{"md0"},
	}
	raw := &rawDiskstatsSnapshot{
		devices: map[string]blockdevice.Diskstats{
			"md0": {
				Info: promblockdevice.Info{
					DeviceName:  "md0",
					MajorNumber: 9,
					MinorNumber: 0,
				},
			},
		},
	}

	lastMetrics := map[string]diskMetricStatus{"md0": status}
	conditionSnapshot := evaluateThresholds(
		raw,
		snapshot,
		lastMetrics,
		ioThresholds{UtilThreshold: 90},
	)

	assert.Nil(t, conditionSnapshot)
	assert.Contains(t, lastMetrics, "md0")
}

func TestIOTracingThresholdsRequireConsecutiveWindows(t *testing.T) {
	thresholds := ioThresholds{
		UtilThreshold:  90,
		RBPSThreshold:  1,
		WBPSThreshold:  1,
		AwaitThreshold: 10,
	}
	busy := diskMetricStatus{IOUtil: 90.5}
	nvmeRead := diskMetricStatus{IOUtil: 90.5, ReadBPS: 1024*1024 + 0.5}
	nvmeWrite := diskMetricStatus{IOUtil: 90.5, WriteBPS: 1024*1024 + 0.5}
	readAwait := diskMetricStatus{ReadAwait: 10.5}
	writeAwait := diskMetricStatus{WriteAwait: 10.5}
	tests := []struct {
		name     string
		device   string
		previous diskMetricStatus
		current  diskMetricStatus
		want     thresholdReason
	}{
		{name: "disk busy twice", device: "sda", previous: busy, current: busy, want: ioReasonUtil},
		{name: "one busy window", device: "sda", current: busy, want: ioReasonNone},
		{name: "busy then idle", device: "sda", previous: busy, want: ioReasonNone},
		{
			name: "util equals threshold", device: "sda", previous: busy,
			current: diskMetricStatus{IOUtil: 90}, want: ioReasonNone,
		},
		{name: "NVMe util alone", device: "nvme0n1", previous: busy, current: busy, want: ioReasonNone},
		{
			name: "NVMe read throughput", device: "nvme0n1", previous: nvmeRead,
			current: nvmeRead, want: ioReasonReadBPS,
		},
		{
			name: "NVMe write throughput", device: "nvme0n1", previous: nvmeWrite,
			current: nvmeWrite, want: ioReasonWriteBPS,
		},
		{
			name: "NVMe throughput equals threshold", device: "nvme0n1", previous: nvmeRead,
			current: diskMetricStatus{IOUtil: 90.5, ReadBPS: 1024 * 1024}, want: ioReasonNone,
		},
		{
			name: "NVMe util equals threshold", device: "nvme0n1", previous: nvmeRead,
			current: diskMetricStatus{IOUtil: 90, ReadBPS: 1024*1024 + 0.5}, want: ioReasonNone,
		},
		{name: "read await", device: "sda", previous: readAwait, current: readAwait, want: ioReasonReadAwait},
		{
			name: "write await", device: "nvme0n1", previous: writeAwait,
			current: writeAwait, want: ioReasonWriteAwait,
		},
		{
			name: "await equals threshold", device: "sda", previous: readAwait,
			current: diskMetricStatus{ReadAwait: 10}, want: ioReasonNone,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := metricTestSnapshot(time.Unix(100, 0), test.device, 8, 0, &promblockdevice.IOStats{})
			lastMetrics := make(map[string]diskMetricStatus)
			for i, status := range []diskMetricStatus{test.previous, test.current} {
				snapshot := &diskStatusSnapshot{
					devices: map[string]diskMetricStatus{test.device: status},
					order:   []string{test.device},
				}
				conditionSnapshot := evaluateThresholds(raw, snapshot, lastMetrics, thresholds)
				if i == 0 || test.want == ioReasonNone {
					assert.Nil(t, conditionSnapshot)
					continue
				}
				require.NotNil(t, conditionSnapshot)
				assert.Equal(t, string(test.want), conditionSnapshot.Type)
				assert.Equal(t, test.device, conditionSnapshot.Device)
			}
		})
	}
}

func TestIOTracingDiagnosticRestartsAfterInvalidWindow(t *testing.T) {
	tests := []struct {
		name       string
		invalidate func(*blockdevice.Diskstats)
	}{
		{name: "major changed", invalidate: func(stat *blockdevice.Diskstats) { stat.MajorNumber++ }},
		{name: "minor changed", invalidate: func(stat *blockdevice.Diskstats) { stat.MinorNumber++ }},
		{name: "counter reset", invalidate: func(stat *blockdevice.Diskstats) { stat.ReadIOs = 0 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			previous := metricTestSnapshot(time.Unix(100, 0), "sda", 8, 0,
				&promblockdevice.IOStats{ReadIOs: 100, IOsTotalTicks: 1000})
			lastMetrics := make(map[string]diskMetricStatus)
			// A busy window, an invalid window, then two new busy windows.
			// Only the final window may trigger; old history cannot bridge the gap.
			for step := 0; step < 4; step++ {
				stat := previous.devices["sda"]
				stat.ReadIOs++
				stat.IOsTotalTicks += 950
				if step == 1 {
					test.invalidate(&stat)
				}
				current := metricTestSnapshot(previous.timestamp.Add(time.Second),
					"sda", stat.MajorNumber, stat.MinorNumber, &stat.IOStats)
				conditionSnapshot := evaluateThresholds(current,
					buildDiskStatusSnapshot(previous, current), lastMetrics,
					ioThresholds{UtilThreshold: 90})
				if step < 3 {
					assert.Nil(t, conditionSnapshot, "step %d", step)
				} else {
					require.NotNil(t, conditionSnapshot)
					assert.Equal(t, "ioutil", conditionSnapshot.Type)
					assert.Equal(t, "sda", conditionSnapshot.Device)
				}
				if step == 1 {
					assert.NotContains(t, lastMetrics, "sda")
				}
				previous = current
			}
		})
	}
}

func TestIOConditionSnapshotPreservesIntegerDiskStatusSchema(t *testing.T) {
	status := persistedDiskStatus(diskMetricStatus{
		ReadBPS:    1.75,
		ReadIOPS:   2.5,
		ReadAwait:  3.25,
		WriteBPS:   4.75,
		WriteIOPS:  5.5,
		WriteAwait: 6.25,
		IOUtil:     7.75,
		QueueSize:  8.5,
	})

	conditionSnapshot := types.IOConditionSnapshot{
		Type:     string(ioReasonUtil),
		Device:   "sda",
		IOStatus: status,
	}
	raw, err := json.Marshal(conditionSnapshot)
	require.NoError(t, err)
	assert.JSONEq(
		t,
		`{"type":"ioutil","device":"sda","major_num":0,"minor_num":0,"iostatus":`+
			`{"read_bps":1,"read_iops":2,"read_await":3,`+
			`"write_bps":4,"write_iops":5,"write_await":6,`+
			`"io_util":7,"queue_size":8},"summary":""}`,
		string(raw),
	)

	payload, err := json.Marshal(types.IOPayload{Condition: &conditionSnapshot})
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload, &fields))
	assert.JSONEq(t, string(raw), string(fields["reason_snapshot"]))
}
