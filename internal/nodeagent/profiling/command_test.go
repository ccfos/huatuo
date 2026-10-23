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

package profiling

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ccfos/huatuo/pkg/observation"
	profilingdomain "github.com/ccfos/huatuo/pkg/profiling"
)

func testProfilingConfig(t *testing.T) *Config {
	t.Helper()
	return &Config{
		ToolBinDir:              "/opt/huatuo",
		BPFObjDir:               "/opt/huatuo/bpf",
		ToolstreamSocketPath:    "/var/run/huatuo-toolstream.sock",
		ToolDir:                 "/opt/huatuo/tools",
		AggregationInterval:     10 * time.Second,
		MaxConcurrentProcesses:  4,
		CommandOutputLimitBytes: 4096,
	}
}

func testProfilingRequest() *StartRequest {
	return &StartRequest{
		RequestID: "job-1",
		Duration:  time.Minute,
		Scope:     observation.ScopeTypeHost,
		Spec: profilingdomain.Spec{
			Type:     profilingdomain.TypeCPU,
			Language: profilingdomain.LanguageGo,
			Mode:     profilingdomain.ModeOnCPU,
		},
	}
}

func TestBuildCommandUsesTypedRequestWithoutShellExpansion(t *testing.T) {
	config := testProfilingConfig(t)
	request := testProfilingRequest()
	request.Spec.Mode = profilingdomain.ModeOffCPU
	request.Spec.BinaryMatchPath = "/usr/bin/service worker"

	spec, err := buildCommand(request, config)
	if err != nil {
		t.Fatalf("buildCommand() error = %v", err)
	}
	want := []string{
		"--type", "cpu",
		"--language", "go",
		"--duration", "60",
		"--aggr-interval", "10",
		"--max-concurrent-procs", "4",
		"--output-format", "remote-store",
		"--output-path", "/var/run/huatuo-toolstream.sock",
		"--task-id", "job-1",
		"--tool-path", "/opt/huatuo/tools",
		"--cpu-mode", "offcpu",
		"--binary-match-path", "/usr/bin/service worker",
	}
	if spec.Path != "/opt/huatuo/profiler" || !slices.Equal(spec.Args, want) {
		t.Fatalf("command spec = %+v, want args %q", spec, want)
	}
	if spec.StopSignal != 0 {
		t.Fatalf("StopSignal = %v, want default SIGTERM to abort without publishing", spec.StopSignal)
	}

	if spec.MaxStdoutBytes != config.CommandOutputLimitBytes {
		t.Fatalf("MaxStdoutBytes = %d", spec.MaxStdoutBytes)
	}
}

func TestBuildCommandUsesOnePythonAggregationWindow(t *testing.T) {
	config := testProfilingConfig(t)
	request := testProfilingRequest()
	request.Duration = 45 * time.Second
	request.Scope = observation.ScopeTypeContainer
	request.ContainerID = strings.Repeat("a", 64)
	request.Spec.Language = profilingdomain.LanguagePython
	request.Spec.BinaryMatchPath = "/usr/bin/python"

	spec, err := buildCommand(request, config)
	if err != nil {
		t.Fatalf("buildCommand() error = %v", err)
	}
	joined := strings.Join(spec.Args, " ")
	for _, value := range []string{
		"--aggr-interval 45",
		"--container-id " + request.ContainerID,
		"--tool-path /opt/huatuo/tools",
	} {
		if !strings.Contains(joined, value) {
			t.Fatalf("command args = %q, want %q", joined, value)
		}
	}
}

func TestValidateRequestRejectsUnsupportedScope(t *testing.T) {
	request := testProfilingRequest()
	request.Spec.Language = profilingdomain.LanguageJava
	err := validateRequest(request)
	if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("validateRequest() error = %v", err)
	}
}

func TestBuildCommandPassesSharedToolDir(t *testing.T) {
	for _, language := range []profilingdomain.Language{
		profilingdomain.LanguageJava, profilingdomain.LanguagePython, profilingdomain.LanguageGo,
	} {
		t.Run(string(language), func(t *testing.T) {
			config := testProfilingConfig(t)
			config.ToolDir = "/opt/profiling tools"
			request := testProfilingRequest()
			request.Spec.Language = language
			command, err := buildCommand(request, config)
			if err != nil {
				t.Fatal(err)
			}
			index := slices.Index(command.Args, "--tool-path")

			if index == -1 || index+1 >= len(command.Args) || command.Args[index+1] != config.ToolDir {
				t.Fatalf("command args = %q, want shared root as one --tool-path argument", command.Args)
			}
		})
	}
}

func TestBuildIRQCommandUsesCommonPublicationAndFixedCollectionPolicy(t *testing.T) {
	config := testProfilingConfig(t)
	request := testProfilingRequest()
	request.Spec = profilingdomain.Spec{
		Type: profilingdomain.TypeIRQ,
		Mode: profilingdomain.ModeSoftIRQ,
	}
	command, err := buildCommand(request, config)
	if err != nil {
		t.Fatal(err)
	}
	expected := []string{
		"--bpf-path", "/opt/huatuo/bpf/irqtracing.o",
		"--duration", "60",
		"--max-events-per-second-per-cpu", "1000",
		"--output-format", "remote-store",
		"--output-path", config.ToolstreamSocketPath,
		"--task-id", request.RequestID,
	}
	if command.Path != "/opt/huatuo/irqtracing" || !slices.Equal(command.Args, expected) {
		t.Fatalf("IRQ command = %+v, want args %q", command, expected)
	}
	if command.StopSignal != 0 || command.MaxStdoutBytes != config.CommandOutputLimitBytes {
		t.Fatalf("IRQ process policy differs from other profiling tools: %+v", command)
	}
	request.Scope = observation.ScopeTypeContainer
	request.ContainerID = strings.Repeat("a", 64)
	if err := validateRequest(request); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("container IRQ request error = %v", err)
	}
}

func TestBuildCommandPassesCPUList(t *testing.T) {
	for _, typ := range []profilingdomain.Type{profilingdomain.TypeCPU, profilingdomain.TypeIRQ} {
		t.Run(string(typ), func(t *testing.T) {
			request := testProfilingRequest()
			request.Spec.Type = typ
			request.Spec.HostCPUList = "1,3-10"
			command, err := buildCommand(request, testProfilingConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			index := slices.Index(command.Args, "--cpu-list")
			if index < 0 || index+1 >= len(command.Args) || command.Args[index+1] != "1,3-10" {
				t.Fatalf("missing CPU list: %q", command.Args)
			}
		})
	}
}

func TestBuildPythonMemoryCommandSelectsRuntimePath(t *testing.T) {
	config := testProfilingConfig(t)
	config.ToolDir = ""
	request := testProfilingRequest()
	request.Scope = observation.ScopeTypeContainer
	request.ContainerID = strings.Repeat("a", 64)
	request.Spec = profilingdomain.Spec{
		Type:     profilingdomain.TypeMemory,
		Language: profilingdomain.LanguagePython,
		Mode:     profilingdomain.ModeObjectUsage,
	}
	if err := validateRequest(request); err != nil {
		t.Fatal(err)
	}
	command, err := buildCommand(request, config)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(command.Args, "--tool-path") {
		t.Fatalf("Memray command overrides the bundled runtime: %q", command.Args)
	}
	joined := strings.Join(command.Args, " ")
	for _, want := range []string{
		"--container-id " + request.ContainerID,
		"--memory-mode object_usage",
		"--output-format remote-store",
		"--aggr-interval 10",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("command %q does not contain %q", command.Args, want)
		}
	}
	for _, toolDir := range []string{"/opt/separate profiling tools", "relative tools"} {
		config.ToolDir = toolDir
		command, err := buildCommand(request, config)
		if err != nil {
			t.Fatal(err)
		}
		want, err := filepath.Abs(filepath.Join(toolDir, "memray"))
		if err != nil {
			t.Fatal(err)
		}
		index := slices.Index(command.Args, "--tool-path")
		if index == -1 || index+1 >= len(command.Args) || command.Args[index+1] != want {
			t.Fatalf("Memray command args = %q, want bundle %q", command.Args, want)
		}
	}
}
