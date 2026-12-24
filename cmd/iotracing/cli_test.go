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
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/internal/iotracing/ioprofile"
	"github.com/ccfos/huatuo/internal/profiling/aggregation"
	"github.com/ccfos/huatuo/internal/profiling/formatter"
	"github.com/ccfos/huatuo/internal/profiling/formatter/flamegraph"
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
			args := []string{"--output", "json", "--io-stack-mode", "io_time", "--io-stack-period", period}
			require.ErrorContains(t, runIOProfileCLI(t, args, mainAction), "--io-stack-period")
		})
	}
}

func TestIOProfileRemoteOutputRequiresTaskID(t *testing.T) {
	for _, args := range [][]string{
		{"--output-storage", "/test/socket"},
		{"--output-storage", "/test/socket", "--task-id", ""},
	} {
		require.ErrorContains(t, runIOProfileCLI(t, args, mainAction), "--task-id must not be empty")
	}
}

func TestIOProfileOptions(t *testing.T) {
	for _, test := range []struct {
		name       string
		args       []string
		interval   time.Duration
		every      uint64
		noSVG      bool
		wantFormat formatter.OutputFormat
	}{
		{
			name:       "default text",
			every:      100,
			wantFormat: formatter.FormatSVG,
		},
		{
			name:       "JSON with time sampling",
			args:       []string{"--output", "json", "--io-stack-mode", "io_time"},
			interval:   time.Millisecond,
			wantFormat: formatter.FormatSVG,
		},
		{
			name: "JSON without SVG",
			args: []string{
				"--output", "json", "--no-io-profile-svg",
				"--io-stack-mode", "io_time", "--io-stack-period", "0.002",
			},
			interval:   2 * time.Millisecond,
			noSVG:      true,
			wantFormat: formatter.FormatSVG,
		},
		{
			name:       "device with count sampling",
			args:       []string{"--device", "8:0", "--io-stack-mode", "io_count", "--io-stack-period", "17"},
			every:      17,
			wantFormat: formatter.FormatSVG,
		},
		{
			name:       "storage without local output",
			args:       []string{"--output-storage", "/test/socket", "--task-id", "io-1", "--no-io-profile-svg"},
			every:      100,
			wantFormat: formatter.FormatRemoteStore,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := runIOProfileCLI(t, test.args, func(c *cli.Context) error {
				options, err := loadIOProfileOptions(c)
				if err != nil {
					return err
				}
				assert.Equal(t, test.interval, options.stackInterval)
				assert.Equal(t, test.every, options.stackEvery)
				assert.Equal(t, test.noSVG, options.isProfileDisabled)
				assert.Equal(t, test.wantFormat, options.output.OutputFormat)
				if test.wantFormat == formatter.FormatRemoteStore {
					assert.Equal(t, "io-1", options.output.ID)
				}
				return nil
			})
			require.NoError(t, err)
		})
	}
}

func readIOProfileSVG(t *testing.T, title string) []byte {
	t.Helper()
	paths, err := filepath.Glob("flamegraph_*.svg")
	require.NoError(t, err)
	for _, path := range paths {
		svg, err := os.ReadFile(path)
		require.NoError(t, err)
		if bytes.Contains(svg, []byte(title)) {
			return svg
		}
	}
	t.Fatalf("missing IO graph %q in %v", title, paths)
	return nil
}

func TestStandaloneIOProfileSVGsGroupByDirection(t *testing.T) {
	render := func(data *aggregation.Aggregator, columns []types.SampleType) {
		t.Helper()
		f, err := flamegraph.NewFormatter(formatter.Config{
			Destination: ".",
			SVG:         ioSVGOptions(),
		})
		require.NoError(t, err)
		defer f.Close()
		require.NoError(t, f.Add(t.Context(), &types.AggregationWindow{
			SampleTypes: columns,
			Aggregated:  data.Drain(),
		}))
		require.NoError(t, f.Complete(t.Context()))
	}

	data := aggregation.New()
	for d, direction := range []string{ioprofile.DirectionRead, ioprofile.DirectionWrite} {
		for i, name := range []string{"first", "second"} {
			require.NoError(t, data.Add(&aggregation.Sample{
				Labels: []types.ProfileLabel{
					types.ProfileStringLabel(types.ProfileLabelComm, "worker"),
					types.ProfileStringLabel(types.ProfileLabelIODirection, direction),
					types.ProfilePIDLabel(uint32(41 + i)),
				},
				UserFrames: []types.ProfileFrame{{Name: "parent"}, {Name: direction + "_" + name}},
				Value:      []int64{int64(i + 1), int64(2-d) * 600, int64((i+1)*(d+1)) * 100},
			}))
		}
	}
	t.Chdir(t.TempDir())
	render(data, types.IOProfileSampleTypes())
	for _, unit := range []string{"bytes", "mean latency (ns)"} {
		svg := readIOProfileSVG(t, "READ=&#34;"+unit+"&#34;")
		var doc struct {
			Groups []struct {
				Title string `xml:"title"`
				Rect  struct {
					Y      int `xml:"y,attr"`
					Height int `xml:"height,attr"`
				} `xml:"rect"`
			} `xml:"g"`
		}
		require.NoError(t, xml.Unmarshal(svg, &doc))
		text := string(svg)
		rows := make(map[int][]string)
		bottom, height := 0, 0
		for _, group := range doc.Groups {
			bottom = max(bottom, group.Rect.Y)
			height = group.Rect.Height
			rows[group.Rect.Y] = append(rows[group.Rect.Y], group.Title)
		}

		// Both directions share one row, with the two processes directly above each.
		require.Len(t, rows[bottom], 2)
		require.Len(t, rows[bottom-height], 4)
		roots := strings.Join(rows[bottom], " ")
		processes := strings.Join(rows[bottom-height], " ")
		for d, direction := range []string{"read", "write"} {
			first, second := (d+1)*100, (d+1)*200
			if unit == "mean latency (ns)" {
				first, second = (2-d)*600, (2-d)*300
			}
			label := strings.ToUpper(direction) + `="` + unit + `"`
			assert.Contains(t, roots, fmt.Sprintf("%s (%d samples,", label, first+second))
			assert.Contains(t, processes, fmt.Sprintf(`process="worker (PID 41)" (%d samples,`, first))
			assert.Contains(t, processes, fmt.Sprintf(`process="worker (PID 42)" (%d samples,`, second))
			assert.Contains(t, text, fmt.Sprintf("%s_first (%d samples,", direction, first))
			assert.Contains(t, text, fmt.Sprintf("%s_second (%d samples,", direction, second))
		}
	}

	t.Run("zero-byte reads retain latency", func(t *testing.T) {
		t.Chdir(t.TempDir())
		// Exercise column selection with bytes before duration.
		columns := types.IOProfileSampleTypes()
		columns[1], columns[2] = columns[2], columns[1]
		reads := aggregation.New()
		for i := range 2 {
			require.NoError(t, reads.Add(&aggregation.Sample{
				Labels:     []types.ProfileLabel{types.ProfileStringLabel(types.ProfileLabelIODirection, "read")},
				UserFrames: []types.ProfileFrame{{Name: fmt.Sprintf("stack-%d", i)}},
				Value:      []int64{int64(i + 1), 0, 1200},
			}))
		}
		render(reads, columns)
		paths, err := filepath.Glob("flamegraph_*.svg")
		require.NoError(t, err)
		require.Len(t, paths, 1)
		svg := readIOProfileSVG(t, "READ=&#34;mean latency (ns)&#34;")
		assert.Contains(t, string(svg), "(1800 samples, 100.00%)")
	})
}
