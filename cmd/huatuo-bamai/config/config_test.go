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

package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	internalconfig "github.com/ccfos/huatuo/internal/config"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	testutils "github.com/ccfos/huatuo/internal/testing"
)

func writeConfigFile(t *testing.T, dir, name, content string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	content += `

[HTTPServer.Auth]
BearerToken = "test-node-secret"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config file %s: %v", path, err)
	}

	return path
}

func TestLoad(t *testing.T) {
	tmpDir := t.TempDir()
	path := writeConfigFile(t, tmpDir, "huatuo-bamai.conf", `
BlackList = ["netdev_hw", "metax_gpu"]

[Log]
Level = "Warn"
File = "service.log"
RotationSizeMiB = 0

[Runtime]
StartupCPULimitCores = 0.75
CPULimitCores = 1.5
MemoryLimitMiB = 2

[HTTPServer]
ListenAddress = "127.0.0.1:29704"
MaxEventStreamClients = 25
EventStreamKeepAliveIntervalSeconds = 15

[Operations]
MaxConcurrent = 7

[Profiling]
ToolDir = "/opt/huatuo/tools"

[Pod.KubeletSync]
Mode = "ServiceAccount"
KubeletAddress = "node:10250"
CredentialFile = "/etc/kubernetes/kubelet-ca.pem"

[Storage.LocalFile]
Path = "records"
RotationSizeMiB = 64
MaxRotatedFiles = 4

[AutoTracing]
IssuesList = [["dload", "jbd2"]]

[AutoTracing.IRQTracing]
SampleInterval = 4
CPUsThreshold = 2
PercentDeltaThreshold = 25
SampleThreshold = 8
PercentThreshold = 85

[EventTracing]
IssuesList = [["net_rx_latency", "kernel_sched_tick"]]

[EventTracing.SchedTick]
IntervalThreshold = 20000000

[[EventTracing.NetRxLatency.Filter.Excluded]]
Field = "container_qos"
Pattern = "(?i)^besteffort$"

[EventTracing.TCPRetransmit]
Filter = "dst port 443"
EnableTLP = true
EnableDropwatch = true
MaxEventsPerSecond = 42

[AutoTracing.MemoryBurst]
DumpProcessMaxNum = 3

[AutoTracing.MemoryThresholdSnapshot]
ThresholdPercent = 85
IntervalTracing = 60
RunTracingToolTimeout = 3
MaxMemoryObjectEntries = 7

[MetricCollector.Vmstat]
IncludedOnHost = "pgscan_direct"
ExcludedOnHost = "total"
IncludedOnContainer = "inactive_file"
ExcludedOnContainer = "writeback"
`)
	if path == "" {
		return
	}

	if err := Load(path, Options{}); err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if len(Get().BlackList) != 2 {
		t.Errorf("unexpected BlackList length: %d", len(Get().BlackList))
	}
	if Get().Log != (log.Config{Level: "Warn", File: "service.log", RotationSizeMiB: 0}) {
		t.Errorf("unexpected log settings: %+v", Get().Log)
	}
	if Get().Runtime.StartupCPULimitCores != 0.75 ||
		Get().Runtime.CPULimitCores != 1.5 {
		t.Errorf("Runtime = %+v, want CPU overrides", Get().Runtime)
	}
	if Get().Runtime.MemoryLimitMiB != 2 {
		t.Errorf("MemoryLimitMiB = %d, want 2", Get().Runtime.MemoryLimitMiB)
	}
	if Get().HTTPServer.ListenAddress != "127.0.0.1:29704" ||
		Get().HTTPServer.MaxEventStreamClients != 25 ||
		Get().HTTPServer.EventStreamKeepAliveIntervalSeconds != 15 {
		t.Errorf("HTTPServer = %+v, want overrides", Get().HTTPServer)
	}
	if Get().Profiling.ToolDir != "/opt/huatuo/tools" {
		t.Errorf("Profiling.ToolDir = %q, want /opt/huatuo/tools", Get().Profiling.ToolDir)
	}
	if Get().Operations.MaxConcurrent != 7 {
		t.Errorf("Operations.MaxConcurrent = %d, want 7", Get().Operations.MaxConcurrent)
	}
	if got := Get().Pod.KubeletSync; got.Mode != pod.KubeletSyncServiceAccount || got.KubeletAddress != "node:10250" || got.CredentialFile != "/etc/kubernetes/kubelet-ca.pem" {
		t.Fatalf("kubelet sync settings = %+v", got)
	}

	if Get().Storage.LocalFile != (LocalFileConfig{
		Path:            "records",
		RotationSizeMiB: 64,
		MaxRotatedFiles: 4,
	}) {
		t.Errorf("Storage.LocalFile = %+v, want overrides", Get().Storage.LocalFile)
	}
	if got := Get().AutoTracing.MemoryBurst.SlidingWindowLength; got != 60 {
		t.Errorf("omitted SlidingWindowLength = %d, want 60", got)
	}
	if len(Get().AutoTracing.IssuesList) != 1 {
		t.Errorf("unexpected AutoTracing.IssuesList length: %d", len(Get().AutoTracing.IssuesList))
	}
	if irq := Get().AutoTracing.IRQTracing; irq.SampleInterval != 4 || irq.CPUsThreshold != 2 ||
		irq.PercentDeltaThreshold != 25 || irq.SampleThreshold != 8 || irq.PercentThreshold != 85 {
		t.Errorf("AutoTracing.IRQTracing = %+v, want configured sample interval and thresholds", irq)
	}
	if Get().EventTracing.SchedTick.IntervalThreshold != 20000000 {
		t.Errorf(
			"EventTracing.SchedTick.IntervalThreshold = %d, want 20000000",
			Get().EventTracing.SchedTick.IntervalThreshold,
		)
	}
	if Get().AutoTracing.CPUSys.IntervalTracing != 1800 {
		t.Errorf(
			"unexpected CPUSys.IntervalTracing: %d",
			Get().AutoTracing.CPUSys.IntervalTracing,
		)
	}
	if len(Get().EventTracing.IssuesList) != 1 {
		t.Errorf("unexpected EventTracing.IssuesList length: %d", len(Get().EventTracing.IssuesList))
	}
	if Get().MetricCollector.Vmstat.IncludedOnHost != "pgscan_direct" {
		t.Errorf("unexpected Vmstat.IncludedOnHost: %q", Get().MetricCollector.Vmstat.IncludedOnHost)
	}
	if Get().MetricCollector.Vmstat.IncludedOnContainer != "inactive_file" {
		t.Errorf("unexpected Vmstat.IncludedOnContainer: %q", Get().MetricCollector.Vmstat.IncludedOnContainer)
	}
	if filter := Get().EventTracing.NetRxLatency.Filter; filter == nil || len(filter.Excluded) != 1 || filter.Excluded[0].Pattern != "(?i)^besteffort$" {
		t.Fatalf("unexpected NetRxLatency filter: %#v", filter)
	}
	if Get().EventTracing.TCPRetransmit.Filter != "dst port 443" {
		t.Errorf("unexpected TCPRetransmit.Filter: %q", Get().EventTracing.TCPRetransmit.Filter)
	}
	if !Get().EventTracing.TCPRetransmit.EnableTLP {
		t.Errorf("TCPRetransmit.EnableTLP should be true")
	}
	if !Get().EventTracing.TCPRetransmit.EnableDropwatch {
		t.Errorf("TCPRetransmit.EnableDropwatch should be true")
	}
	if Get().EventTracing.TCPRetransmit.MaxEventsPerSecond != 42 {
		t.Errorf("unexpected TCPRetransmit.MaxEventsPerSecond: %d", Get().EventTracing.TCPRetransmit.MaxEventsPerSecond)
	}
	snapshot := Get().AutoTracing.MemoryThresholdSnapshot
	if snapshot.ThresholdPercent != 85 {
		t.Errorf("MemoryThresholdSnapshot.ThresholdPercent = %d, want 85", snapshot.ThresholdPercent)
	}
	if snapshot.IntervalTracing != 60 {
		t.Errorf("MemoryThresholdSnapshot.IntervalTracing = %d, want 60", snapshot.IntervalTracing)
	}
	if snapshot.RunTracingToolTimeout != 3 {
		t.Errorf("MemoryThresholdSnapshot.RunTracingToolTimeout = %d, want 3", snapshot.RunTracingToolTimeout)
	}
	if snapshot.MaxMemoryObjectEntries != 7 {
		t.Errorf("MemoryThresholdSnapshot.MaxMemoryObjectEntries = %d, want 7", snapshot.MaxMemoryObjectEntries)
	}
	if Get().Storage.Elasticsearch.Enabled() {
		t.Error("Elasticsearch is enabled without connection settings")
	}
	if Get().ProfilingStoreConfig() != nil {
		t.Error("profiling storage is configured with LocalFile only")
	}
	if Get().AutoTracing.Dload.EnableProfiling {
		t.Error("dload profiling is enabled by default")
	}
}

func TestLoadLegacyBlacklist(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name: "previous default blacklist",
			input: `[
				"netdev_hw", "netdev_qdisc", "net_conntrack", "metax_gpu",
				"ascend_npu", "diskio", "tcp_retransmit", "mthreads_gpu", "mthreads_xid"
			]`,
			want: []string{
				"netdev_hw", "netdev_qdisc", "net_conntrack", "metax_gpu",
				"ascend_npu", "blk_iostat", "tcp_retransmit", "mthreads_gpu", "mthreads_xid",
			},
		},
		{
			name:  "disk statistics",
			input: `["diskio"]`,
			want:  []string{"blk_iostat"},
		},
		{
			name:  "block tracing",
			input: `["iolatency"]`,
			want:  []string{"blk_iotrace"},
		},
		{
			name:  "device health",
			input: `["io_health"]`,
			want:  []string{"blk_device_health"},
		},
		{
			name:  "io cost",
			input: `["iocost"]`,
			want:  []string{"blk_iocost"},
		},
		{
			name:  "current names",
			input: `["blk_iostat", "blk_iotrace", "blk_device_health", "blk_iocost"]`,
			want:  []string{"blk_iostat", "blk_iotrace", "blk_device_health", "blk_iocost"},
		},
		{
			name:  "mixed names",
			input: `["diskio", "blk_iostat", "iotracing", "blk_throtl", "unknown"]`,
			want:  []string{"blk_iostat", "blk_iostat", "iotracing", "blk_throtl", "unknown"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfigFile(
				t,
				t.TempDir(),
				"huatuo-bamai.conf",
				"BlackList = "+tt.input,
			)
			if err := Load(path, Options{}); err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if got := Get().BlackList; !slices.Equal(got, tt.want) {
				t.Fatalf("BlackList = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestLoadAcceptsTCPRetransmitFilter(t *testing.T) {
	path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", `
[EventTracing.TCPRetransmit]
Filter = "tcp port 8443"
`)

	if err := Load(path, Options{}); err != nil {
		t.Fatalf("Load() error = %v, want strict decoder to accept TCPRetransmit.Filter", err)
	}
	if got := Get().EventTracing.TCPRetransmit.Filter; got != "tcp port 8443" {
		t.Fatalf("TCPRetransmit.Filter = %q, want %q", got, "tcp port 8443")
	}
}

func TestLoadRepositoryConfig(t *testing.T) {
	path := filepath.Join("..", "..", "..", "huatuo-bamai.conf")
	if err := Load(path, Options{}); err != nil {
		t.Fatalf("Load(%q) error = %v", path, err)
	}
	snapshot := Get().AutoTracing.MemoryThresholdSnapshot
	if snapshot.ThresholdPercent != 90 {
		t.Errorf("MemoryThresholdSnapshot.ThresholdPercent = %d, want default 90", snapshot.ThresholdPercent)
	}
	if snapshot.IntervalTracing != 300 {
		t.Errorf("MemoryThresholdSnapshot.IntervalTracing = %d, want default 300", snapshot.IntervalTracing)
	}
	if snapshot.RunTracingToolTimeout != 2 {
		t.Errorf("MemoryThresholdSnapshot.RunTracingToolTimeout = %d, want default 2", snapshot.RunTracingToolTimeout)
	}
	if snapshot.MaxMemoryObjectEntries != 10 {
		t.Errorf("MemoryThresholdSnapshot.MaxMemoryObjectEntries = %d, want default 10", snapshot.MaxMemoryObjectEntries)
	}
}

func TestLoadSchedBlameDefaults(t *testing.T) {
	config := loadConfigDefaults(t).AutoTracing.SchedBlame

	if config.Filter != nil ||
		config.SliceDropPercent != 0 ||
		config.ExternalContentionP99Factor != 1 ||
		config.SliceBatchMaxSize != 128 ||
		config.PerfPerCPUBufferBytes != 524288 ||
		config.PerfWakeupWatermarkBytes != 8192 ||
		config.PerfQueueMaxRecords != 8192 ||
		config.PerfQueueDrainIntervalMs != 100 {
		t.Fatalf("unexpected SchedBlame defaults: %#v", config)
	}
}

func TestSchedBlameFilterConfigRoundTrip(t *testing.T) {
	const example = `
[AutoTracing.SchedBlame]
    ExternalContentionP99Factor = 0.0
    PerfQueueMaxRecords = 321
[[AutoTracing.SchedBlame.Filter.Included]]
    Field = "container_type"
    Pattern = ".*"
[[AutoTracing.SchedBlame.Filter.Included]]
    Field = "container_qos"
    Pattern = "^(guaranteed|burstable)$"
`
	path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", example)
	if err := Load(path, Options{}); err != nil {
		t.Fatal(err)
	}
	if err := internalconfig.Sync(path, Get()); err != nil {
		t.Fatal(err)
	}
	if err := Load(path, Options{}); err != nil {
		t.Fatal(err)
	}
	c := Get().AutoTracing.SchedBlame
	if c.ExternalContentionP99Factor != 0 || c.PerfQueueMaxRecords != 321 || c.PerfQueueDrainIntervalMs != 100 {
		t.Fatalf("unexpected engine options after reload: %+v", c.Config)
	}
	if c.Filter == nil || len(c.Filter.Included) != 2 || c.Filter.Included[1].Pattern != "^(guaranteed|burstable)$" {
		t.Fatalf("unexpected included rules after reload: %+v", c.Filter)
	}
}

func TestLoadSelectsProfilingStorageAtStartup(t *testing.T) {
	path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", `
[AutoTracing.Dload]
EnableProfiling = true

[Storage.Elasticsearch]
Address = "http://127.0.0.1:9200"
Username = "elastic"
Password = "secret"
`)

	if err := Load(path, Options{}); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !Get().Storage.Elasticsearch.Enabled() {
		t.Fatal("Elasticsearch is disabled with complete connection settings")
	}
	if Get().Storage.Elasticsearch.Index != "huatuo_bamai" {
		t.Fatalf("Elasticsearch index = %q, want default", Get().Storage.Elasticsearch.Index)
	}
	store := Get().ProfilingStoreConfig()
	if store == nil || !slices.Equal(store.Addresses, []string{"http://127.0.0.1:9200"}) || store.Index != "huatuo_bamai" {
		t.Fatal("profiling storage did not use the loaded Elasticsearch settings")
	}

	if err := Update(map[string]any{"Storage.Elasticsearch": internalconfig.ElasticsearchConfig{}}); err != nil {
		t.Fatalf("disable Elasticsearch in updated config: %v", err)
	}
	if Get().Storage.Elasticsearch.Enabled() {
		t.Error("updated Elasticsearch settings did not take effect in the config snapshot")
	}
	if store := Get().ProfilingStoreConfig(); store == nil || !slices.Equal(store.Addresses, []string{"http://127.0.0.1:9200"}) {
		t.Error("config update changed the profiling storage selected at startup")
	}

	if err := Load(path, Options{DisableStorage: true}); err != nil {
		t.Fatalf("Load() with storage disabled: %v", err)
	}
	if !Get().Storage.Elasticsearch.Enabled() || Get().ProfilingStoreConfig() != nil {
		t.Error("--disable-storage did not override the Elasticsearch settings for profiling")
	}
	if !Get().AutoTracing.Dload.EnableProfiling {
		t.Error("--disable-storage overwrote the requested dload profiling setting")
	}
	if err := Update(map[string]any{"Storage.Elasticsearch.Index": "another_index"}); err != nil {
		t.Fatalf("update Elasticsearch index: %v", err)
	}
	if Get().ProfilingStoreConfig() != nil {
		t.Error("config update enabled profiling storage after starting with --disable-storage")
	}
}

func TestLoadRejectsPartialElasticsearchConfig(t *testing.T) {
	path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", `
[Storage.Elasticsearch]
Address = "http://127.0.0.1:9200"
`)

	err := Load(path, Options{})
	if err == nil || !strings.Contains(
		err.Error(),
		"address, username, and password must be configured together",
	) {
		t.Fatalf("Load() error = %v, want incomplete Elasticsearch error", err)
	}
}

func TestLoadRejectsLegacyKeys(t *testing.T) {
	tests := []struct {
		name     string
		contents string
	}{
		{name: "tracing CLI list", contents: "[Tracing]\nAllowedCLIs = []"},
		{name: "tracing allowed tools", contents: "[Tracing]\nAllowedTools = []"},
		{name: "tracing disabled tools", contents: "[Tracing]\nDisabledCLIs = []"},
		{name: "runtime cgroup", contents: "[RuntimeCgroup]\nLimitCPU = 2"},
		{name: "api server", contents: "[APIServer]\nTCPAddr = \":19704\""},
		{name: "task", contents: "[Task]\nMaxRunningTask = 10"},
		{name: "events watch", contents: "[EventsWatch]\nMaxClients = 100"},
		{name: "storage es", contents: "[Storage.ES]\nIndex = \"huatuo_bamai\""},
		{
			name:     "local file rotation size",
			contents: "[Storage.LocalFile]\nRotationSize = 100",
		},
		{
			name:     "memory threshold snapshot",
			contents: "[EventTracing.BeforeOOMMemsnap]\nEnabled = false",
		},
		{
			name:     "event tracing memory threshold snapshot",
			contents: "[EventTracing.MemoryThresholdSnapshot]\nThresholdPercent = 90",
		},
		{
			name:     "snapshot enablement",
			contents: "[AutoTracing.MemoryThresholdSnapshot]\nEnabled = false",
		},
		{
			name:     "snapshot go timeout",
			contents: "[AutoTracing.MemoryThresholdSnapshot]\nGoTimeoutMS = 100",
		},
		{
			name:     "snapshot java timeout",
			contents: "[AutoTracing.MemoryThresholdSnapshot]\nJavaTimeoutMS = 2000",
		},
		{
			name:     "snapshot python timeout",
			contents: "[AutoTracing.MemoryThresholdSnapshot]\nPythonTimeoutMS = 2000",
		},
		{
			name:     "snapshot top k",
			contents: "[AutoTracing.MemoryThresholdSnapshot]\nTopK = 10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", tt.contents)
			if err := Load(path, Options{}); err == nil {
				t.Fatal("Load() error = nil, want strict legacy-key rejection")
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name: "invalid log level",
			mutate: func(cfg *Config) {
				cfg.Log.Level = "verbose"
			},
			wantErr: "unsupported log level",
		},
		{
			name: "invalid startup cpu limit",
			mutate: func(cfg *Config) {
				cfg.Runtime.StartupCPULimitCores = 0
			},
			wantErr: "startup cpu limit",
		},
		{
			name: "invalid listen address",
			mutate: func(cfg *Config) {
				cfg.HTTPServer.ListenAddress = "missing-port"
			},
			wantErr: "invalid listen address",
		},
		{
			name: "invalid event stream clients",
			mutate: func(cfg *Config) {
				cfg.HTTPServer.MaxEventStreamClients = 0
			},
			wantErr: "maximum event stream clients",
		},
		{
			name: "auth token unicode whitespace",
			mutate: func(cfg *Config) {
				cfg.HTTPServer.Auth.BearerToken = "node\u00a0secret"
			},
			wantErr: "auth bearer token must not contain whitespace",
		},
		{
			name: "invalid operation concurrency",
			mutate: func(cfg *Config) {
				cfg.Operations.MaxConcurrent = 0
			},
			wantErr: "maximum concurrent operations",
		},
		{
			name:    "ambiguous CLI whitelist",
			mutate:  func(cfg *Config) { cfg.Tracing.Tools = []string{"*", "profiler"} },
			wantErr: "Tools cannot mix",
		},
		{
			name: "invalid local rotation size",
			mutate: func(cfg *Config) {
				cfg.Storage.LocalFile.RotationSizeMiB = 0
			},
			wantErr: "local file rotation size",
		},
		{
			name: "invalid kubelet address",
			mutate: func(cfg *Config) {
				cfg.Pod.KubeletSync.KubeletAddress = "https://10.0.0.1:10250"
			},
			wantErr: "invalid KubeletAddress",
		},
		{
			name: "invalid kubelet port",
			mutate: func(cfg *Config) {
				cfg.Pod.KubeletSync.KubeletAddress = "node:65536"
			},
			wantErr: "invalid KubeletAddress port",
		},
		{
			name: "invalid autotracing issue expression",
			mutate: func(cfg *Config) {
				cfg.AutoTracing.IssuesList = [][]string{{"broken", "["}}
			},
			wantErr: "validating autotracing config: validating issues list",
		},
		{
			name: "invalid sched-blame queue capacity",
			mutate: func(cfg *Config) {
				cfg.AutoTracing.SchedBlame.PerfQueueMaxRecords = 0
			},
			wantErr: "validating sched-blame config: perf queue max records",
		},
		{
			name: "invalid scheduler tick threshold",
			mutate: func(cfg *Config) {
				cfg.EventTracing.SchedTick.IntervalThreshold = 0
			},
			wantErr: "validating event tracing config: scheduler tick interval threshold",
		},
		{
			name: "invalid event tracing issue shape",
			mutate: func(cfg *Config) {
				cfg.EventTracing.IssuesList = [][]string{{"missing-expression"}}
			},
			wantErr: "validating event tracing config: validating issues list",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := loadConfigDefaults(t)
			tt.mutate(cfg)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() error = %v, want contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadRejectsInvalidIssuesListExpression(t *testing.T) {
	path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", `
[EventTracing]
IssuesList = [["broken", "["]]
`)
	err := Load(path, Options{})
	if err == nil || !strings.Contains(err.Error(),
		`rule 0 "broken" has invalid regular expression "["`) {
		t.Fatalf("Load() error = %v, want actionable expression error", err)
	}
}

func loadConfigDefaults(t *testing.T) *Config {
	t.Helper()
	path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", "")
	if err := Load(path, Options{}); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	return Get().Clone()
}

func TestIRQTracingRateLimitDefault(t *testing.T) {
	cfg := loadConfigDefaults(t)
	if got := cfg.AutoTracing.IRQTracing.MaxEventsPerSecond; got != 1000 {
		t.Fatalf("AutoTracing.IRQTracing.MaxEventsPerSecond = %d, want 1000", got)
	}
}

func TestIRQTracingConfigValidatedWhenBlacklisted(t *testing.T) {
	path := writeConfigFile(t, t.TempDir(), "huatuo-bamai.conf", `
BlackList = ["irqtracing"]

[AutoTracing.IRQTracing]
    SampleInterval = -1
`)
	err := Load(path, Options{})
	if err == nil || !strings.Contains(err.Error(), "SampleInterval") {
		t.Fatalf("Load() error = %v, want invalid irq tracing interval", err)
	}
}

func TestConfigCloneDoesNotShareMutableReferences(t *testing.T) {
	source := &Config{}
	testutils.PopulateCloneSource(t, source)

	testutils.AssertDeepClone(t, source, source.Clone())
}

func TestUpdateAndSync(t *testing.T) {
	tmpDir := t.TempDir()
	path := writeConfigFile(t, tmpDir, "huatuo-bamai.conf", `
BlackList = ["netdev_hw"]

[AutoTracing]
IssuesList = [["dload", "jbd2"]]

[EventTracing]
IssuesList = [["net_rx_latency", "kernel_sched_tick"]]

[MetricCollector.Vmstat]
IncludedOnHost = "pgscan_direct"
ExcludedOnHost = "total"
IncludedOnContainer = "inactive_file"
ExcludedOnContainer = "writeback"
`)
	if path == "" {
		return
	}

	if err := Load(path, Options{}); err != nil {
		t.Fatalf("Load returned error: %v", err)
	}

	if err := UpdateAndSync(map[string]any{
		"Tracing.Tools":                []string{"dropwatch", "tcpshark"},
		"BlackList":                    []string{"netdev_hw", "metax_gpu"},
		"AutoTracing.IssuesList":       [][]string{{"cpuidle", "perf"}},
		"AutoTracing.CPUIdle.ToolName": "profiler",
		"AutoTracing.CPUSys.ToolName":  "perf",
		"EventTracing.IssuesList":      [][]string{{"dropwatch", "kfree_skb"}},
		"AutoTracing.MemoryThresholdSnapshot.ThresholdPercent":       85,
		"AutoTracing.MemoryThresholdSnapshot.IntervalTracing":        60,
		"AutoTracing.MemoryThresholdSnapshot.RunTracingToolTimeout":  3,
		"AutoTracing.MemoryThresholdSnapshot.MaxMemoryObjectEntries": 7,
		"EventTracing.TCPRetransmit.Filter":                          "tcp port 443",
		"MetricCollector.Vmstat.IncludedOnHost":                      "pgsteal_direct",
		"MetricCollector.Vmstat.IncludedOnContainer":                 "workingset_refault_file",
	}); err != nil {
		t.Fatalf("UpdateAndSync returned error: %v", err)
	}

	if err := Load(path, Options{}); err != nil {
		t.Fatalf("Load after Sync returned error: %v", err)
	}

	if !slices.Equal(Get().Tracing.Tools, []string{"dropwatch", "tcpshark"}) {
		t.Fatalf("CLI whitelist was not persisted: %v", Get().Tracing.Tools)
	}
	if len(Get().BlackList) != 2 {
		t.Errorf("unexpected BlackList length after reload: %d", len(Get().BlackList))
	}
	if Get().AutoTracing.CPUIdle.ToolName != "profiler" || Get().AutoTracing.CPUSys.ToolName != "perf" {
		t.Fatalf("CPU tools were not independently persisted: cpuidle=%q cpusys=%q",
			Get().AutoTracing.CPUIdle.ToolName, Get().AutoTracing.CPUSys.ToolName)
	}
	if got := Get().EventTracing.TCPRetransmit.Filter; got != "tcp port 443" {
		t.Errorf("TCPRetransmit.Filter after reload = %q, want TCP port 443", got)
	}
	if Get().MetricCollector.Vmstat.IncludedOnHost != "pgsteal_direct" {
		t.Errorf("unexpected Vmstat.IncludedOnHost after reload: %q", Get().MetricCollector.Vmstat.IncludedOnHost)
	}
	if Get().MetricCollector.Vmstat.IncludedOnContainer != "workingset_refault_file" {
		t.Errorf("unexpected Vmstat.IncludedOnContainer after reload: %q", Get().MetricCollector.Vmstat.IncludedOnContainer)
	}
	if len(Get().AutoTracing.IssuesList) != 1 || len(Get().AutoTracing.IssuesList[0]) != 2 || Get().AutoTracing.IssuesList[0][0] != "cpuidle" {
		t.Errorf("unexpected AutoTracing.IssuesList after reload: %#v", Get().AutoTracing.IssuesList)
	}
	if len(Get().EventTracing.IssuesList) != 1 || len(Get().EventTracing.IssuesList[0]) != 2 || Get().EventTracing.IssuesList[0][0] != "dropwatch" {
		t.Errorf("unexpected EventTracing.IssuesList after reload: %#v", Get().EventTracing.IssuesList)
	}
	snapshot := Get().AutoTracing.MemoryThresholdSnapshot
	if snapshot.ThresholdPercent != 85 {
		t.Errorf("MemoryThresholdSnapshot.ThresholdPercent after reload = %d, want 85", snapshot.ThresholdPercent)
	}
	if snapshot.IntervalTracing != 60 {
		t.Errorf("MemoryThresholdSnapshot.IntervalTracing after reload = %d, want 60", snapshot.IntervalTracing)
	}
	if snapshot.RunTracingToolTimeout != 3 {
		t.Errorf("MemoryThresholdSnapshot.RunTracingToolTimeout after reload = %d, want 3", snapshot.RunTracingToolTimeout)
	}
	if snapshot.MaxMemoryObjectEntries != 7 {
		t.Errorf("MemoryThresholdSnapshot.MaxMemoryObjectEntries after reload = %d, want 7", snapshot.MaxMemoryObjectEntries)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read synced config: %v", err)
	}
	if !strings.Contains(string(raw), "[AutoTracing]") || !strings.Contains(string(raw), "IssuesList = [[\"cpuidle\", \"perf\"]]") {
		t.Errorf("synced config should persist AutoTracing.IssuesList, got %s", string(raw))
	}
	if !strings.Contains(string(raw), "[EventTracing]") || !strings.Contains(string(raw), "IssuesList = [[\"dropwatch\", \"kfree_skb\"]]") {
		t.Errorf("synced config should persist EventTracing.IssuesList, got %s", string(raw))
	}
	if !strings.Contains(string(raw), "[MetricCollector.Vmstat]") || !strings.Contains(string(raw), "IncludedOnContainer = \"workingset_refault_file\"") {
		t.Errorf("synced config should persist MetricCollector.Vmstat.IncludedOnContainer, got %s", string(raw))
	}
	if !strings.Contains(string(raw), "MemoryLimitMiB = 2048") {
		t.Errorf("synced config should preserve the public memory unit, got %s", string(raw))
	}
	if !strings.Contains(string(raw), "[AutoTracing.MemoryThresholdSnapshot]") {
		t.Error("synced config omitted AutoTracing.MemoryThresholdSnapshot")
	}
	if strings.Contains(string(raw), "BeforeOOMMemsnap") {
		t.Error("synced config contains the old memory threshold snapshot key")
	}
	if err := UpdateAndSync(map[string]any{"Tracing.Tools": []string{"*", "dropwatch"}}); !errors.Is(err, ErrInvalidUpdate) {
		t.Fatalf("invalid Tracing.Tools update = %v", err)
	}
	unchanged, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(unchanged, raw) || !slices.Equal(Get().Tracing.Tools, []string{"dropwatch", "tcpshark"}) {
		t.Fatalf("rejected update changed the published or persisted Tracing.Tools: %v", err)
	}
}

func TestUpdateLegacyBlacklist(t *testing.T) {
	for _, isPersistent := range []bool{false, true} {
		t.Run(fmt.Sprintf("persist=%t", isPersistent), func(t *testing.T) {
			path := writeConfigFile(
				t,
				t.TempDir(),
				"huatuo-bamai.conf",
				"",
			)
			if err := Load(path, Options{}); err != nil {
				t.Fatalf("Load() error = %v", err)
			}

			blacklist := []string{"diskio", "iolatency", "io_health", "iocost"}
			original := slices.Clone(blacklist)
			updateConfig := Update
			if isPersistent {
				updateConfig = UpdateAndSync
			}
			if err := updateConfig(map[string]any{"BlackList": blacklist}); err != nil {
				t.Fatalf("update config: %v", err)
			}

			want := []string{"blk_iostat", "blk_iotrace", "blk_device_health", "blk_iocost"}
			if got := Get().BlackList; !slices.Equal(got, want) {
				t.Fatalf("BlackList = %v, want %v", got, want)
			}
			if !slices.Equal(blacklist, original) {
				t.Fatalf("caller blacklist changed to %v, want %v", blacklist, original)
			}
			if isPersistent {
				var persisted Config
				if err := internalconfig.Load(path, &persisted); err != nil {
					t.Fatalf("load persisted config: %v", err)
				}
				if !slices.Equal(persisted.BlackList, want) {
					t.Fatalf("persisted BlackList = %v, want %v", persisted.BlackList, want)
				}
			}
		})
	}
}

func TestUpdateRollsBackInvalidBatch(t *testing.T) {
	loadConfigDefaults(t)
	before := Get()

	err := Update(map[string]any{
		"BlackList": []string{"dropwatch"},
		"NotExist":  1,
	})
	if !errors.Is(err, ErrInvalidUpdate) {
		t.Fatalf("Update() error = %v, want ErrInvalidUpdate", err)
	}
	if Get() != before {
		t.Fatal("Update() published a partial config")
	}
}

func TestUpdateRejectsInvalidCPUProfileTool(t *testing.T) {
	for _, key := range []string{"AutoTracing.CPUIdle.ToolName", "AutoTracing.CPUSys.ToolName"} {
		for _, value := range []string{"", "unknown"} {
			t.Run(key+"/"+value, func(t *testing.T) {
				loadConfigDefaults(t)
				before := Get()
				err := Update(map[string]any{
					"BlackList": []string{"dropwatch"},
					key:         value,
				})
				if !errors.Is(err, ErrInvalidUpdate) || !strings.Contains(err.Error(), key) {
					t.Fatalf("Update() error = %v, want invalid %s", err, key)
				}
				if Get() != before {
					t.Fatal("invalid tool update published a partial config")
				}
			})
		}
	}
}

func TestUpdateRejectsOverlappingKeys(t *testing.T) {
	loadConfigDefaults(t)

	err := Update(map[string]any{
		"Runtime":                Get().Runtime,
		"Runtime.MemoryLimitMiB": int64(1024),
	})
	if !errors.Is(err, ErrInvalidUpdate) || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("Update() error = %v, want overlapping-fields error", err)
	}
}

func TestUpdateDetachesCallerValues(t *testing.T) {
	loadConfigDefaults(t)
	blacklist := []string{"dropwatch"}

	if err := Update(map[string]any{"BlackList": blacklist}); err != nil {
		t.Fatalf("Update() error = %v", err)
	}
	blacklist[0] = "netdev_hw"

	if got := Get().BlackList[0]; got != "dropwatch" {
		t.Fatalf("BlackList[0] = %q, want detached value", got)
	}
}

func TestUpdatePublishesConsistentSnapshots(t *testing.T) {
	loadConfigDefaults(t)

	type limits struct {
		cpu    float64
		memory int64
	}
	pairs := []limits{{cpu: 3, memory: 300}, {cpu: 4, memory: 400}}
	valid := map[limits]bool{
		{cpu: Get().Runtime.CPULimitCores, memory: Get().Runtime.MemoryLimitMiB}: true,
		pairs[0]: true,
		pairs[1]: true,
	}

	start := make(chan struct{})
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	for _, pair := range pairs {
		wg.Add(1)
		go func(pair limits) {
			defer wg.Done()
			<-start
			for range 200 {
				if err := Update(map[string]any{
					"Runtime.CPULimitCores":  pair.cpu,
					"Runtime.MemoryLimitMiB": pair.memory,
				}); err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
			}
		}(pair)
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 1_000 {
				snapshot := Get()
				got := limits{
					cpu:    snapshot.Runtime.CPULimitCores,
					memory: snapshot.Runtime.MemoryLimitMiB,
				}
				if !valid[got] {
					select {
					case errCh <- fmt.Errorf("observed mixed config snapshot: %+v", got):
					default:
					}
					return
				}
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestEnabledModulesConfiguration(t *testing.T) {
	path := writeConfigFile(t, t.TempDir(), "bamai.conf", "")
	if err := Load(path, Options{}); err != nil {
		t.Fatal(err)
	}
	if len(Get().EnabledModules) != 0 {
		t.Fatalf("default EnabledModules = %v", Get().EnabledModules)
	}
	names := []string{"cpu_stat", "cpu_stat"}
	if err := UpdateAndSync(map[string]any{"EnabledModules": names}); err != nil {
		t.Fatal(err)
	}
	names[0] = "missing"
	if got := Get().EnabledModules[0]; got != "cpu_stat" {
		t.Fatalf("caller changed published modules: %s", got)
	}
	clone := Get().Clone()
	clone.EnabledModules[0] = "missing"
	before := Get()
	fileBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, names := range [][]string{{""}, {"missing"}, {"CPU_STAT"}, {"cpu_stat "}, {"diskio"}} {
		if err := UpdateAndSync(map[string]any{"EnabledModules": names}); !errors.Is(err, ErrInvalidUpdate) {
			t.Fatalf("EnabledModules %v: error = %v", names, err)
		}
		fileAfter, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(fileAfter, fileBefore) || Get() != before {
			t.Fatalf("invalid update changed configuration: error = %v", err)
		}
	}
	if err := Load(path, Options{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(Get().EnabledModules, []string{"cpu_stat", "cpu_stat"}) {
		t.Fatalf("persisted EnabledModules = %v", Get().EnabledModules)
	}
	invalid := writeConfigFile(t, t.TempDir(), "bamai.conf", `EnabledModules = ["missing"]`)
	if err := Load(invalid, Options{}); err == nil {
		t.Fatal("invalid module accepted on load")
	}
	if err := UpdateAndSync(map[string]any{"EnabledModules": []string{}}); err != nil {
		t.Fatal(err)
	}
	if len(Get().EnabledModules) != 0 {
		t.Fatal("failed to restore default mode")
	}
}
