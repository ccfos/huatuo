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
	"bufio"
	"context"
	"fmt"
	"html"
	"io"
	"math"
	"strings"

	"github.com/ccfos/huatuo/internal/profiling/formatter/flamegraph"
)

const (
	ioProfileImageWidth   = 1280
	ioProfileFrameHeight  = 18
	ioProfileMargin       = 24
	ioProfileTextHeight   = 19
	ioProfileMinLatencyNS = 10000.0
	ioProfileMaxLatencyNS = 100000000.0
)

type ioProfileGraph struct {
	group *Group
	depth int
}

// RenderSVG writes one host IO direction as an interactive SVG.
// The result must come from Decode; the caller owns output.
func RenderSVG(
	ctx context.Context,
	out io.Writer,
	result *Profile,
	direction string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	group := &Group{
		Direction: direction,
		Root:      &Node{},
	}
	for i := range result.Groups {
		current := &result.Groups[i]
		if current.Scope == ScopeHost && current.Direction == direction {
			group = current
			break
		}
	}

	graph := ioProfileGraph{
		group: group,
		depth: ioProfileDepth(group.Root),
	}
	y := 57
	if !result.NumericComplete {
		y += 40
	}

	height := y + 130 + graph.depth*ioProfileFrameHeight
	if group.FailedOperations != 0 {
		height += ioProfileTextHeight
	}

	w := bufio.NewWriter(out)
	fmt.Fprintln(w, `<?xml version="1.0" standalone="no"?>`)
	fmt.Fprintf(w,
		`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" onload="init(evt)">`+"\n",
		ioProfileImageWidth,
		height,
		ioProfileImageWidth,
		height,
	)
	fmt.Fprintln(w, flamegraph.SVGInteractionScript())
	fmt.Fprintln(w, `<style>.func_g:hover { stroke:black; stroke-width:0.5; cursor:pointer; }</style>`)
	fmt.Fprintf(w, `<rect width="%d" height="%d" fill="#ffffff"/>`+"\n", ioProfileImageWidth, height)
	for i := 0; i < 200; i++ {
		latency := ioProfileMinLatencyNS * math.Pow(ioProfileMaxLatencyNS/ioProfileMinLatencyNS, float64(i)/199)
		fmt.Fprintf(w,
			`<rect x="%d" y="20" width="3" height="14" fill="%s"/>`+"\n",
			ioProfileMargin+i*3,
			ioProfileLatencyColor(latency),
		)
	}
	ioProfileText(
		w,
		ioProfileMargin,
		50,
		11,
		"10 us                 100 us                  1 ms                  10 ms                 100 ms (fixed log scale)",
	)
	if !result.NumericComplete {
		fmt.Fprintf(w, `<rect x="%d" y="59" width="%d" height="26" fill="#fff0f0"/>`+"\n",
			ioProfileMargin, ioProfileImageWidth-2*ioProfileMargin)
		fmt.Fprintf(w,
			`<text x="%d" y="76" font-family="Verdana" font-size="13" font-weight="bold" fill="#a4161a">`+
				`INCOMPLETE: numeric data loss detected; totals and mean latencies describe retained operations only.</text>`+"\n",
			ioProfileMargin+6,
		)
	}
	// The shared SVG script initializes its details node on load.
	fmt.Fprintln(w, `<text id="details" visibility="hidden"> </text>`)
	fmt.Fprintf(w,
		`<text id="search" x="%d" y="32" text-anchor="end" font-family="Verdana" font-size="12" `+
			`onmouseover="searchover()" onmouseout="searchout()" onclick="search_prompt()" `+
			`style="opacity:0.1;cursor:pointer">Search</text>`+"\n",
		ioProfileImageWidth-ioProfileMargin,
	)
	fmt.Fprintf(w,
		`<text id="matched" x="%d" y="%d" text-anchor="end" font-family="Verdana" font-size="12"> </text>`+"\n",
		ioProfileImageWidth-ioProfileMargin,
		height-12,
	)
	if err := ctx.Err(); err != nil {
		return err
	}

	graph.render(w, y)
	fmt.Fprintln(w, "</svg>")

	return w.Flush()
}

func ioProfileDepth(node *Node) int {
	var depth int
	for _, child := range node.Children {
		depth = max(depth, ioProfileDepth(child))
	}
	return depth + 1
}

func (g *ioProfileGraph) render(w *bufio.Writer, top int) {
	group := g.group
	title := strings.ToUpper(group.Direction) + " / " + ScopeHost
	ioProfileText(
		w,
		ioProfileMargin,
		top+20,
		16,
		title,
	)

	ioProfileText(
		w,
		ioProfileMargin,
		top+42,
		12,
		statsText(group.Root.Stats),
	)
	graphTop := top + 60
	if group.Root.Stats.Bytes > 0 {
		fmt.Fprintf(w, `<text id="unzoom" onclick="unzoom()" x="%d" y="%d" `+
			`text-anchor="end" font-family="Verdana" font-size="12" `+
			`style="opacity:0;cursor:pointer">Reset Zoom</text>`+"\n",
			ioProfileImageWidth-ioProfileMargin,
			top+20,
		)
		g.drawNode(w, group.Root, 0, 0, graphTop)
	} else {
		ioProfileText(
			w,
			ioProfileMargin,
			graphTop+15,
			12,
			"No bytes were read or written.",
		)
	}
	if group.FailedOperations != 0 {
		ioProfileText(
			w,
			ioProfileMargin,
			graphTop+g.depth*ioProfileFrameHeight+22,
			12,
			fmt.Sprintf("Failed operations: %d", group.FailedOperations),
		)
	}
}

func (g *ioProfileGraph) drawNode(
	w *bufio.Writer,
	node *Node,
	depth int,
	left int64,
	top int,
) {
	margin := float64(flamegraph.DefaultStyle.XMargin)
	usable := ioProfileImageWidth - 2*margin
	total := float64(g.group.Root.Stats.Bytes)
	x := margin + float64(left)/total*usable
	width := float64(node.Stats.Bytes) / total * usable
	y := top + (g.depth-depth-1)*ioProfileFrameHeight
	name := node.Frame.Name
	if node.IsKernel {
		name += " [kernel]"
	}
	color := ioProfileLatencyColor(node.Stats.MeanDurationNS())
	if name == "[unknown user stack]" {
		color = "#b6bec7"
	}
	details := statsText(node.Stats)
	if node.Frame.File != "" {
		details += fmt.Sprintf("; %s:%d", node.Frame.File, node.Frame.Line)
	}

	title := name + " (" + details + ")"
	// Keep rounding below the shared zoom script's coordinate tolerance.
	fmt.Fprintf(w,
		`<g class="func_g" onclick="zoom(this)"><title>%s</title>`+
			`<rect x="%.6f" y="%d" width="%.6f" height="%d" fill="%s" stroke="white" stroke-width="0.5"/>`+"\n",
		html.EscapeString(title),
		x,
		y,
		width,
		ioProfileFrameHeight,
		color,
	)
	fmt.Fprintf(w,
		`<text x="%.3f" y="%d" font-family="Verdana" font-size="11">%s</text></g>`+"\n",
		x+3,
		y+13,
		fitIOProfileText(name, width-6),
	)
	childLeft := left
	for _, child := range node.Children {
		g.drawNode(
			w,
			child,
			depth+1,
			childLeft,
			top,
		)
		childLeft += child.Stats.Bytes
	}
}

func fitIOProfileText(text string, width float64) string {
	characters := int(width / 6.8)
	if characters < 3 {
		return ""
	}
	runes := []rune(text)
	if len(runes) > characters {
		return html.EscapeString(string(runes[:characters-2])) + ".."
	}

	return html.EscapeString(string(runes))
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

func ioProfileText(
	w *bufio.Writer,
	x,
	y,
	size int,
	text string,
) {
	fmt.Fprintf(w,
		`<text x="%d" y="%d" font-family="Verdana" font-size="%d" fill="#233044">%s</text>`+"\n",
		x,
		y,
		size,
		html.EscapeString(text),
	)
}
