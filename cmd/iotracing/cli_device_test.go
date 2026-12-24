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

package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/flamegraph"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

func TestParseDeviceNumbersRejectsInvalidSpecs(t *testing.T) {
	cases := []string{
		"",
		" ",
		",",
		"4096:0",
		"8:1048576",
		"8",
		"8:0:1",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			if _, err := parseDeviceNumbers(tc); err == nil {
				t.Fatalf("parseDeviceNumbers(%q) error = nil, want error", tc)
			}
		})
	}
}

func TestParseDeviceNumbersAcceptsBoundaryValues(t *testing.T) {
	got, err := parseDeviceNumbers("8:0,4095:1048575")
	if err != nil {
		t.Fatalf("parseDeviceNumbers() error = %v", err)
	}

	want := []uint32{
		8 << 20,
		4095<<20 | 1048575,
	}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("device[%d] = %d, want %d", i, got[i], want[i])
		}
	}
}

func runIOProfileCLI(t *testing.T, args []string, action cli.ActionFunc) error {
	t.Helper()
	app := &cli.App{
		Flags:     appFlags(),
		Writer:    io.Discard,
		ErrWriter: io.Discard,
		Before:    validateFlags,
		Action:    action,
	}
	argv := append([]string{"iotracing", "--bpf-path", "/missing/iotracing.o"}, args...)
	return app.RunContext(t.Context(), argv)
}

func TestMainActionRejectsInvalidIOSamplingFlags(t *testing.T) {
	// Bad sampling flags must fail before BPF setup, even with SVG disabled.
	args := []string{"--no-io-profile-svg", "--io-stack-mode", "time"}
	require.ErrorContains(t, runIOProfileCLI(t, args, mainAction), "unsupported IO stack sampling mode")

	for _, period := range []string{"0", "0.5"} {
		t.Run("count/"+period, func(t *testing.T) {
			args := []string{"--no-io-profile-svg", "--io-stack-period", period}
			require.ErrorContains(t, runIOProfileCLI(t, args, mainAction), "--io-stack-period")
		})
	}
	for _, period := range []string{"0", "-1", "1ms", "NaN", "9223372037"} {
		t.Run("time/"+period, func(t *testing.T) {
			args := []string{"--output-format", "json", "--io-stack-mode", "io_time", "--io-stack-period", period}
			require.ErrorContains(t, runIOProfileCLI(t, args, mainAction), "--io-stack-period")
		})
	}
}

func TestIOProfileAutotracingOutputRequiresTaskID(t *testing.T) {
	args := []string{"--output-format=stream", "--output-path=/test/socket", "--tracer-type", "autotracing"}
	require.ErrorContains(t, runIOProfileCLI(t, args, mainAction), "--tracer-task-id is required")
}

func TestIOProfileOptions(t *testing.T) {
	options := func(args ...string) ioProfileOptions {
		t.Helper()
		var opts ioProfileOptions
		require.NoError(t, runIOProfileCLI(t, args, func(c *cli.Context) error {
			out, err := toolcli.ParseOutput(c, toolcli.EventOutput)
			if err != nil {
				return err
			}
			opts, err = loadIOProfileOptions(c, out)
			return err
		}))
		return opts
	}

	local := options()
	require.False(t, local.isProfileDisabled)
	require.Equal(t, output.SVG, local.output.OutputFormat)
	require.Equal(t, uint64(100), local.stackEvery)
	require.Zero(t, local.stackInterval)
	require.Equal(t, uint64(17), options("--io-stack-period", "17").stackEvery)
	require.Equal(t, time.Millisecond, options("--io-stack-mode", "io_time").stackInterval)

	timed := options("--io-stack-mode=io_time", "--io-stack-period=0.002", "--no-io-profile-svg")
	require.True(t, timed.isProfileDisabled)
	require.Equal(t, 2*time.Millisecond, timed.stackInterval)
	require.Zero(t, timed.stackEvery)

	const format = "--output-format=stream"
	const remote = "--output-path=/test/socket"
	manual := options(format, remote, "--no-io-profile-svg")
	require.False(t, manual.isProfileDisabled)
	require.Equal(t, output.Stream, manual.output.OutputFormat)
	require.NoError(t, observation.ValidateID(manual.output.ID))
	require.True(t, options(format, remote, "--tracer-type=event").isProfileDisabled)

	const id = "d0000000000000000010"
	autotracing := options(format, remote, "--tracer-type=autotracing", "--tracer-task-id="+id)
	require.False(t, autotracing.isProfileDisabled)
	require.Equal(t, output.Stream, autotracing.output.OutputFormat)
	require.Equal(t, id, autotracing.output.ID)
}

func TestStandaloneIOProfileZeroByteReads(t *testing.T) {
	s := traceSession{}
	s.options.output.OutputFormat = output.SVG
	display := s.profiler().DefaultDisplay
	direction := types.ProfileStringLabel(types.ProfileLabelIODirection, "read")
	labels, err := types.NormalizeLabels(types.ProfileProcessLabels(42, "worker", direction))
	require.NoError(t, err)
	require.Equal(t, []types.ProfileLabel{
		types.ProfileStringLabel("READ", "mean latency (ns)"),
		types.ProfileStringLabel("process", "worker (PID 42)"),
	}, display.SVGLabels(types.IODuration, labels))

	dir := t.TempDir()
	f, err := flamegraph.NewFormatter(formatter.Config{Destination: dir, Display: &display})
	require.NoError(t, err)
	defer f.Close()

	// Use bytes first to check that both latency operands follow the sample types.
	metrics := types.IOProfileSampleTypes()
	data := aggregation.New()
	require.NoError(t, data.Add(&aggregation.Sample{
		Labels:     labels,
		UserFrames: []types.ProfileFrame{{Name: "read_file"}},
		Value:      []int64{0, 2, 1200},
	}))
	require.NoError(t, f.Add(t.Context(), &types.AggregationWindow{
		ProfileName: profiling.ProfileNameIO,
		SampleTypes: []types.SampleType{metrics[2], metrics[0], metrics[1]},
		Aggregated:  data.Drain(),
	}))
	require.NoError(t, f.Complete(t.Context()))

	paths, err := filepath.Glob(filepath.Join(dir, "flamegraph_*.svg"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	svg, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	require.Contains(t, string(svg), "read_file (600 samples,")
}
