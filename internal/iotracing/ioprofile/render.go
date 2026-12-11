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

// File IO rendering keeps measured totals separate from representative-stack
// attribution by rendering each IO direction independently.
package ioprofile

import (
	"context"
	"fmt"
	"html"
	"io"
	"math"
	"strings"

	"github.com/ccfos/huatuo/internal/profiling/formatter/flamegraph"
)

const (
	ioProfileMinLatencyNS = 10000.0
	ioProfileMaxLatencyNS = 100000000.0
)

// RenderSVG writes one host IO direction as an interactive SVG.
func RenderSVG(
	ctx context.Context,
	out io.Writer,
	result *Profile,
	direction string,
	warning string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	root := &Node{}
	var failedOperations int64
	for i := range result.Groups {
		group := &result.Groups[i]
		if group.Scope == ScopeHost && group.Direction == direction {
			root = group.Root
			failedOperations = group.FailedOperations
			break
		}
	}

	style := flamegraph.DefaultStyle
	style.ImageWidth = 1280
	style.FrameHeight = 18
	lines := []string{}
	if !result.NumericComplete {
		lines = append(lines, "INCOMPLETE: numeric data loss detected; totals and mean latencies describe retained operations only.")
	}
	if warning != "" {
		lines = append(lines, strings.Split(warning, ". ")...)
		if result.NumericComplete {
			lines = append(lines, "Totals and mean latencies describe operations with observed returns only.")
		}
	}
	lines = append(lines, statsText(root.Stats))
	if root.Stats.Bytes == 0 {
		lines = append(lines, "No successful bytes recorded in this direction.")
	}
	if failedOperations != 0 {
		lines = append(lines, fmt.Sprintf("Failed operations: %d", failedOperations))
	}
	style.FramesYOffset = 80 + len(lines)*19

	frames := ioSVGFrames(root)
	if err := ctx.Err(); err != nil {
		return err
	}
	return flamegraph.RenderSVG(out, frames, &flamegraph.SVGOptions{
		Style: style,
		Title: strings.ToUpper(direction) + " / " + ScopeHost + " · synchronous ext4/XFS I/O",
		Header: func(w io.Writer) {
			writeLatencyLegend(w, lines)
		},
	})
}

func writeLatencyLegend(w io.Writer, lines []string) {
	const margin = 24
	for i := 0; i < 200; i++ {
		latency := ioProfileMinLatencyNS * math.Pow(ioProfileMaxLatencyNS/ioProfileMinLatencyNS, float64(i)/199)
		fmt.Fprintf(
			w,
			`<rect x="%d" y="40" width="3" height="14" fill="%s"/>`+"\n",
			margin+i*3,
			ioProfileLatencyColor(latency),
		)
	}
	fmt.Fprintf(
		w,
		`<text x="%d" y="70" font-family="Verdana" font-size="11">%s</text>`+"\n",
		margin,
		"10 us                 100 us                  1 ms                  10 ms                 100 ms (fixed log scale)",
	)
	for i, line := range lines {
		fmt.Fprintf(
			w,
			`<text x="%d" y="%d" font-family="Verdana" font-size="12">%s</text>`+"\n",
			margin,
			90+i*19,
			html.EscapeString(line),
		)
	}
}

func ioSVGFrames(root *Node) []flamegraph.SVGFrame {
	if root.Stats.Bytes <= 0 {
		return nil
	}

	type positionedNode struct {
		node  *Node
		left  int64
		depth int
	}

	scale := 100 / float64(root.Stats.Bytes)
	queue := []positionedNode{{node: root}}
	var frames []flamegraph.SVGFrame
	for i := 0; i < len(queue); i++ {
		entry := queue[i]
		node := entry.node
		name := node.Frame.Name
		color := ioProfileLatencyColor(node.Stats.MeanDurationNS())
		if name == "[unknown user stack]" {
			color = "#b6bec7"
		}
		details := statsText(node.Stats)
		if node.Frame.File != "" {
			details += fmt.Sprintf("; %s:%d", node.Frame.File, node.Frame.Line)
		}

		frames = append(frames, flamegraph.SVGFrame{
			Name:         name,
			Title:        name + " (" + details + ")",
			Color:        color,
			LeftPercent:  float32(float64(entry.left) * scale),
			WidthPercent: float32(float64(node.Stats.Bytes) * scale),
			Depth:        entry.depth,
		})

		left := entry.left
		for _, child := range node.Children {
			queue = append(queue, positionedNode{
				node:  child,
				left:  left,
				depth: entry.depth + 1,
			})
			left += child.Stats.Bytes
		}
	}

	return frames
}

func ioProfileLatencyColor(latencyNS float64) string {
	t := math.Log10(max(latencyNS, ioProfileMinLatencyNS)/ioProfileMinLatencyNS) /
		math.Log10(ioProfileMaxLatencyNS/ioProfileMinLatencyNS)
	t = min(t, 1)
	start, end := [3]float64{65, 171, 93}, [3]float64{254, 224, 139}
	if t > 0.5 {
		start, end = end, [3]float64{215, 48, 39}
		t = (t - 0.5) * 2
	} else {
		t *= 2
	}

	return fmt.Sprintf(
		"rgb(%d,%d,%d)",
		int(start[0]+(end[0]-start[0])*t),
		int(start[1]+(end[1]-start[1])*t),
		int(start[2]+(end[2]-start[2])*t),
	)
}

func statsText(stats Stats) string {
	if stats.Count == 0 {
		return fmt.Sprintf("%d bytes; 0 operations; mean size n/a; mean latency n/a", stats.Bytes)
	}

	return fmt.Sprintf(
		"%d bytes; %d operations; mean size %.1f B; mean latency %.3f ms",
		stats.Bytes,
		stats.Count,
		stats.MeanSizeBytes(),
		stats.MeanDurationNS()/1e6,
	)
}
