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
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const requiredConfig = `
[Agent.Auth]
BearerToken = "node-secret"

[[Auth.Users]]
ID = "admin"
BearerToken = "user-secret"
Admin = true
`

func TestLoadFileDefaults(t *testing.T) {
	config := loadTestConfig(t, requiredConfig)

	if config.Log.Level != "Info" {
		t.Fatalf("Log.Level = %q, want Info", config.Log.Level)
	}
	if config.Runtime != (RuntimeConfig{CPULimitCores: 20, MemoryLimitMiB: 4096}) {
		t.Fatalf("Runtime = %+v", config.Runtime)
	}
	if config.APIServer.ListenAddress != ":12740" ||
		config.APIServer.RequestRateLimit != (RequestRateLimitConfig{200, 200}) {
		t.Fatalf("APIServer = %+v", config.APIServer)
	}
	if config.Jobs.Profiling != (JobQuotaConfig{3, 500}) ||
		config.Jobs.Tracing != (JobQuotaConfig{5, 1000}) {
		t.Fatalf("Jobs quotas = %+v", config.Jobs)
	}
	wantController := JobControllerConfig{
		StatusPollIntervalSeconds:         5,
		PendingTimeoutSeconds:             30,
		CompletionGracePeriodSeconds:      60,
		NodeUnavailableGracePeriodSeconds: 30,
		JobRetentionPeriodHours:           30 * 24,
	}
	if config.Jobs.Controller != wantController || config.Jobs.StoreDSN != "jobs.db" {
		t.Fatalf("Jobs lifecycle = %+v", config.Jobs)
	}
	if config.Agent.HTTPPort != 19704 || config.Agent.Auth.BearerToken != "node-secret" {
		t.Fatalf("Agent = %+v", config.Agent)
	}
	if config.Elasticsearch.Index != "huatuo_bamai" {
		t.Fatalf("Elasticsearch.Index = %q, want huatuo_bamai", config.Elasticsearch.Index)
	}
	if config.Grafana.DashboardBaseURL != "" {
		t.Fatalf("Grafana = %+v", config.Grafana)
	}
	if got := config.ProfilingConfig(); got != (ProfilingConfig{ExecutionGrace: 60 * time.Second}) {
		t.Fatalf("default profiling configuration = %+v", got)
	}
	if len(config.Tracing.Tools) != 0 {
		t.Fatalf("Tracing.Tools = %v", config.Tracing.Tools)
	}
}

func TestLoadFileCanonicalOverrides(t *testing.T) {
	config := loadTestConfig(t, `
[APIServer.RequestRateLimit]
RequestsPerSecond = 80
Burst = 120

[Jobs]
StoreDSN = "state/jobs.db"

[Jobs.Profiling]
MaxConcurrentPerHost = 2
MaxConcurrent = 100

[Jobs.Tracing]
MaxConcurrentPerHost = 4
MaxConcurrent = 200

[Jobs.Controller]
StatusPollIntervalSeconds = 7
PendingTimeoutSeconds = 40
CompletionGracePeriodSeconds = 80
NodeUnavailableGracePeriodSeconds = 50
JobRetentionPeriodHours = 48

[Agent]
HTTPPort = 29704

[Agent.Auth]
BearerToken = "node-override"

[Grafana]
DashboardBaseURL = "https://grafana.example/d"

[Tracing]
Tools = ["custom-cli"]

[[Auth.Users]]
ID = "operator"
BearerToken = "operator-secret"
Permissions = ["GET /v1/profiling/**"]
`)

	if config.Jobs.Profiling != (JobQuotaConfig{2, 100}) ||
		config.Jobs.Tracing != (JobQuotaConfig{4, 200}) {
		t.Fatalf("Jobs quotas = %+v", config.Jobs)
	}
	if config.APIServer.RequestRateLimit != (RequestRateLimitConfig{RequestsPerSecond: 80, Burst: 120}) {
		t.Fatalf("RequestRateLimit = %+v", config.APIServer.RequestRateLimit)
	}
	wantController := JobControllerConfig{7, 40, 80, 50, 48}
	if config.Jobs.Controller != wantController || config.Jobs.StoreDSN != "state/jobs.db" {
		t.Fatalf("Jobs lifecycle = %+v", config.Jobs)
	}
	if config.Agent.HTTPPort != 29704 || config.Agent.Auth.BearerToken != "node-override" {
		t.Fatalf("Agent = %+v", config.Agent)
	}
	if config.Grafana.DashboardBaseURL != "https://grafana.example/d" {
		t.Fatalf("Grafana = %+v", config.Grafana)
	}
	wantProfiling := ProfilingConfig{
		DashboardBaseURL: "https://grafana.example/d",
		ExecutionGrace:   80 * time.Second,
	}
	if got := config.ProfilingConfig(); got != wantProfiling {
		t.Fatalf("ProfilingConfig() = %+v, want %+v", got, wantProfiling)
	}
	if !slices.Equal(config.Tracing.Tools, []string{"custom-cli"}) {
		t.Fatalf("Tracing.Tools = %v, want the configured tool", config.Tracing.Tools)
	}
}

func TestLoadFileEmptyTracingPolicy(t *testing.T) {
	config := loadTestConfig(t, requiredConfig+"\n[Tracing]\nTools = []\n")
	if len(config.Tracing.Tools) != 0 {
		t.Fatalf("explicit empty tool list: %v", config.Tracing.Tools)
	}
}

func TestLoadFileCompletionGracePeriodBounds(t *testing.T) {
	const maxSeconds = math.MaxInt64 / int64(time.Second)
	if int64(math.MaxInt) <= maxSeconds {
		t.Skip("all positive int values fit in a duration expressed in seconds")
	}

	const settings = requiredConfig + "\n[Jobs.Controller]\nCompletionGracePeriodSeconds = %d\n"
	cfg := loadTestConfig(t, fmt.Sprintf(settings, maxSeconds))
	if got := cfg.Jobs.Controller.CompletionGracePeriod(); got != time.Duration(maxSeconds)*time.Second {
		t.Fatalf("CompletionGracePeriod() = %v at the maximum supported value", got)
	}

	_, err := LoadFile(writeTestConfig(t, fmt.Sprintf(settings, maxSeconds+1)))
	if err == nil || !strings.Contains(err.Error(), "CompletionGracePeriodSeconds") {
		t.Fatalf("LoadFile() error = %v, want CompletionGracePeriodSeconds overflow", err)
	}
}

func TestTracingToolAdmission(t *testing.T) {
	for _, tc := range []struct {
		tools   string
		cli     string
		allowed bool
	}{
		{`[]`, "dropwatch", false},
		{`["dropwatch"]`, "dropwatch", true},
		{`["dropwatch"]`, "Dropwatch", false},
		{`["dropwatch"]`, "iotracing", false},
		{`["*"]`, "custom-cli", true},
		{`["*"]`, "profiler", false},
		{`["*"]`, "irqtracing", false},
	} {
		cfg := loadTestConfig(t, requiredConfig+"\n[Tracing]\nTools = "+tc.tools)
		if err := cfg.Tracing.CheckTool(tc.cli); (err == nil) != tc.allowed {
			t.Errorf("CheckTool(%q) with %s = %v", tc.cli, tc.tools, err)
		}
	}
	for _, tools := range []string{`["profiler"]`, `["irqtracing"]`, `["dropwatch", "profiler", "irqtracing"]`} {
		_, err := LoadFile(writeTestConfig(t, requiredConfig+"\n[Tracing]\nTools = "+tools))
		if err == nil || !strings.Contains(err.Error(), "Tracing.Tools") || !strings.Contains(err.Error(), "/v1/profiling") {
			t.Errorf("LoadFile with %s = %v, want reserved tool error", tools, err)
		}
	}
}

func TestLoadFileRejectsRemovedConfiguration(t *testing.T) {
	removed := []string{
		"[Tracing]\nAllowedCLIs = []",
		"[Tracing]\nAllowedTools = []",
		"[Tracing]\nDisabledCLIs = []",
		`[APIServer.RateLimit]
RequestsPerSecond = 80
Burst = 120
`,
		`TaskConfig = { JobStoreDSN = "jobs.db" }`,
		`[Agent.StatusPolling]
IntervalSeconds = 5`,
		`[Grafana]
AggregationIntervalSeconds = 10`,
	}
	for _, value := range removed {
		t.Run(strings.Split(value, "\n")[0], func(t *testing.T) {
			if _, err := LoadFile(writeTestConfig(t, value+requiredConfig)); err == nil {
				t.Fatal("LoadFile() error = nil")
			}
		})
	}
}

func TestConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:    "tool path",
			mutate:  func(config *Config) { config.Tracing.Tools = []string{"../profiler"} },
			wantErr: "Tracing.Tools",
		},
		{
			name:    "mixed wildcard",
			mutate:  func(config *Config) { config.Tracing.Tools = []string{"*", "dropwatch"} },
			wantErr: "Tracing.Tools",
		},
		{
			name: "profiling quota",
			mutate: func(config *Config) {
				config.Jobs.Profiling.MaxConcurrentPerHost = 0
			},
			wantErr: "profiling jobs per host",
		},
		{
			name: "controller polling interval",
			mutate: func(config *Config) {
				config.Jobs.Controller.StatusPollIntervalSeconds = 0
			},
			wantErr: "status poll interval seconds",
		},
		{
			name: "controller retention",
			mutate: func(config *Config) {
				config.Jobs.Controller.JobRetentionPeriodHours = 0
			},
			wantErr: "Job retention period hours",
		},
		{
			name: "Agent token missing",
			mutate: func(config *Config) {
				config.Agent.Auth.BearerToken = ""
			},
			wantErr: "Agent Auth BearerToken is required",
		},
		{
			name: "Agent token whitespace",
			mutate: func(config *Config) {
				config.Agent.Auth.BearerToken = "node secret"
			},
			wantErr: "must not contain whitespace",
		},
		{
			name: "dashboard scheme",
			mutate: func(config *Config) {
				config.Grafana.DashboardBaseURL = "ftp://grafana.example/d"
			},
			wantErr: "requires an HTTP or HTTPS host",
		},
		{
			name: "dashboard credentials",
			mutate: func(config *Config) {
				config.Grafana.DashboardBaseURL = "https://user:secret@grafana.example/d"
			},
			wantErr: "must not include credentials",
		},
		{
			name: "dashboard query",
			mutate: func(config *Config) {
				config.Grafana.DashboardBaseURL = "https://grafana.example/d?orgId=2"
			},
			wantErr: "must not include a query or fragment",
		},
		{
			name: "dashboard empty query",
			mutate: func(config *Config) {
				config.Grafana.DashboardBaseURL = "https://grafana.example/d?"
			},
			wantErr: "must not include a query or fragment",
		},
		{
			name: "dashboard fragment",
			mutate: func(config *Config) {
				config.Grafana.DashboardBaseURL = "https://grafana.example/d#panel=1"
			},
			wantErr: "must not include a query or fragment",
		},
		{
			name: "dashboard empty fragment",
			mutate: func(config *Config) {
				config.Grafana.DashboardBaseURL = "https://grafana.example/d#"
			},
			wantErr: "must not include a query or fragment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := validConfig()
			tt.mutate(&config)
			if err := config.Validate(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func validConfig() Config {
	config := defaultConfig()
	config.Agent.Auth.BearerToken = "node-secret"
	config.Auth.Users = []UserConfig{{
		ID:          "admin",
		BearerToken: "user-secret",
		Admin:       true,
	}}
	return config
}

func loadTestConfig(t *testing.T, contents string) *Config {
	t.Helper()
	config, err := LoadFile(writeTestConfig(t, contents))
	if err != nil {
		t.Fatalf("LoadFile() error = %v", err)
	}
	return config
}

func writeTestConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "huatuo-apiserver.conf")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("os.WriteFile() error = %v", err)
	}
	return path
}

func TestMCPConfigLimitsAndStorage(t *testing.T) {
	defaults := loadTestConfig(t, requiredConfig).MCP
	if time.Duration(defaults.MaxQueryTimeRange) != 12*time.Hour || defaults.MaxRegionsPerQuery != 1 || defaults.MaxOutputPerQuery != 1<<20 || time.Duration(defaults.ToolTimeout) != 30*time.Second {
		t.Fatalf("MCP defaults=%+v", defaults)
	}
	for _, tc := range []struct{ name, value string }{
		{"zero window", `MaxQueryTimeRange = "0s"`},
		{"long window", `MaxQueryTimeRange = "12h1ns"`},
		{"numeric window", `MaxQueryTimeRange = 1`},
		{"unitless window", `MaxQueryTimeRange = "100"`},
		{"multiple regions", `MaxRegionsPerQuery = 2`},
		{"zero regions", `MaxRegionsPerQuery = 0`},
		{"small output", `MaxOutputPerQuery = 4095`},
		{"numeric timeout", `ToolTimeout = 1`},
		{"negative timeout", `ToolTimeout = "-1s"`},
		{"overflow timeout", `ToolTimeout = "9223372036854775807h"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadFile(writeTestConfig(t, requiredConfig+"\n[MCP]\n"+tc.value)); err == nil {
				t.Fatal("invalid MCP configuration accepted")
			}
		})
	}
	for _, tc := range []struct{ name, storage string }{
		{"invalid regex", `[[MCP.Storage.Prometheus]]
RegionPattern = "["
Address = "http://localhost:9090"`},
		{"credentials in url", `[[MCP.Storage.Prometheus]]
RegionPattern = ".*"
Address = "http://user:secret@localhost:9090"`},
		{"duplicate pattern", `[[MCP.Storage.Prometheus]]
RegionPattern = ".*"
Address = "http://localhost:9090"
[[MCP.Storage.Prometheus]]
RegionPattern = ".*"
Address = "http://localhost:9091"`},
		{"incomplete elasticsearch", `[[MCP.Storage.Elasticsearch]]
RegionPattern = ".*"
Address = "http://localhost:9200"
Index = "observations"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadFile(writeTestConfig(t, requiredConfig+"\n"+tc.storage)); err == nil {
				t.Fatal("invalid storage configuration accepted")
			}
		})
	}
	config := loadTestConfig(t, requiredConfig+`
[MCP]
MaxQueryTimeRange = "12h"
MaxRegionsPerQuery = 1
MaxOutputPerQuery = 4096
ToolTimeout = "90s"
[[MCP.Storage.Prometheus]]
RegionPattern = "test-.*"
Address = "http://localhost:9090"
`)
	if time.Duration(config.MCP.ToolTimeout) != 90*time.Second || len(config.MCP.Storage.Prometheus) != 1 {
		t.Fatalf("MCP=%+v", config.MCP)
	}
}
