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

package flamegraph

import (
	_ "embed"
	"fmt"
	"html"
	"io"
)

type frame struct {
	Children      []frame
	childIndex    map[string]int
	Name          string
	SampleCount   int64
	Depth         int     // 0 = outermost frame
	LeftPercent   float32 // absolute left-edge position as % of image width
	SamplePercent float32
}

// SVGFrame describes a frame that has already been positioned within the graph.
type SVGFrame struct {
	Name         string
	Title        string
	Color        string
	LeftPercent  float32
	WidthPercent float32
	Depth        int
}

// SVGOptions controls the appearance of an SVG drawn from positioned frames.
type SVGOptions struct {
	Style Style
	Title string
	// Header may write SVG annotations above Style.FramesYOffset.
	Header func(io.Writer)
}

// Style controls the visual appearance of the SVG flame graph.
type Style struct {
	ImageWidth    int
	FontFamily    string
	FontSize      int
	FontWidth     float32 // average glyph width relative to font size
	XMargin       float32
	FramesYOffset int
	FrameHeight   int
}

// Color returns a deterministic warm color for the given frame name.
func (s Style) Color(name string) string {
	v := nameHash(name)

	r := 205 + int(50*v)
	g := int(230 * v)
	b := int(55 * v)

	return fmt.Sprintf(
		"rgb(%d,%d,%d)",
		r,
		g,
		b,
	)
}

// DefaultStyle is the out-of-the-box SVG style.
var DefaultStyle = Style{
	ImageWidth:    1200,
	FontFamily:    "Verdana",
	FontSize:      12,
	FontWidth:     0.59,
	XMargin:       10,
	FramesYOffset: 12 * 3,
	FrameHeight:   16,
}

// errWriter wraps an io.Writer and accumulates the first write error,
// allowing callers to chain multiple writes without per-call error checks.
type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) Write(data []byte) (int, error) {
	if ew.err != nil {
		return 0, ew.err
	}

	var n int
	n, ew.err = ew.w.Write(data)
	return n, ew.err
}

func (ew *errWriter) printf(format string, args ...any) {
	if ew.err != nil {
		return
	}

	_, ew.err = fmt.Fprintf(ew.w, format, args...)
}

func (ew *errWriter) println(s string) {
	if ew.err != nil {
		return
	}

	_, ew.err = fmt.Fprintln(ew.w, s)
}

type renderer struct {
	style         Style
	maxFrameDepth int
}

//go:embed svg.js
var javascript string

func newRenderer(style Style, maxFrameDepth int) renderer {
	return renderer{
		style:         style,
		maxFrameDepth: maxFrameDepth,
	}
}

func (r *renderer) Start(ew *errWriter, title string) {
	topMargin := r.style.FontSize * 3
	bottomMargin := r.style.FontSize*2 + 10

	h := r.maxFrameDepth*r.style.FrameHeight + r.style.FramesYOffset + topMargin + bottomMargin
	w := r.style.ImageWidth

	ew.println(`<?xml version="1.0" standalone="no"?>`)
	ew.println(`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd">`)
	ew.printf(
		`<svg version="1.1" width="%d" height="%d" onload="init(evt)" viewBox="0 0 %d %d" `+
			`xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink">`+"\n",
		w,
		h,
		w,
		h,
	)
	ew.println(`<defs >
	<linearGradient id="background" y1="0" y2="1" x1="0" x2="0" >
		<stop stop-color="#eeeeee" offset="5%" />
		<stop stop-color="#eeeeb0" offset="95%" />
	</linearGradient>
</defs>`)
	ew.println(`<style type="text/css">
	.func_g:hover { stroke:black; stroke-width:0.5; cursor:pointer; }
</style>`)
	ew.println(`<script type="text/ecmascript">
<![CDATA[`)
	ew.println(javascript)
	ew.println("]]>")
	ew.println("</script>")
	ew.printf(`<rect x="0.0" y="0" width="%d" height="%d" fill="url(#background)"/>`+"\n", w, h)
	ew.printf(
		`<text text-anchor="middle" x="%d" y="%d" font-size="%d" font-family="%s" fill="rgb(0,0,0)">%s</text>`+"\n",
		r.style.ImageWidth/2,
		r.style.FontSize*2,
		r.style.FontSize*3/2,
		r.style.FontFamily,
		html.EscapeString(title),
	)
	ew.printf(
		`<text text-anchor="" x="%.1f" y="%d" font-size="%d" font-family="%s" fill="rgb(0,0,0)" id="details" > </text>`+"\n",
		r.style.XMargin,
		h-topMargin/2,
		r.style.FontSize,
		r.style.FontFamily,
	)
	ew.printf(
		`<text text-anchor="" x="%.1f" y="%d" font-size="%d" font-family="%s" fill="rgb(0,0,0)" `+
			`id="unzoom" onclick="unzoom()" style="opacity:0.0;cursor:pointer" >Reset Zoom</text>`+"\n",
		r.style.XMargin,
		r.style.FontSize*2,
		r.style.FontSize,
		r.style.FontFamily,
	)
	ew.printf(
		`<text text-anchor="" x="%.1f" y="%d" font-size="%d" font-family="%s" fill="rgb(0,0,0)" `+
			`id="search" onmouseover="searchover()" onmouseout="searchout()" onclick="search_prompt()" `+
			`style="opacity:0.1;cursor:pointer" >Search</text>`+"\n",
		float32(r.style.ImageWidth)-r.style.XMargin-100,
		r.style.FontSize*2,
		r.style.FontSize,
		r.style.FontFamily,
	)
	ew.printf(
		`<text text-anchor="" x="%.1f" y="%d" font-size="%d" font-family="%s" fill="rgb(0,0,0)" id="matched" > </text>`+"\n",
		float32(r.style.ImageWidth)-r.style.XMargin-100,
		h-bottomMargin/2,
		r.style.FontSize,
		r.style.FontFamily,
	)
}

func (r *renderer) End(ew *errWriter) {
	ew.println(`</svg>`)
}

func (r *renderer) DrawFrame(root *frame, ew *errWriter) {
	queue := make([]*frame, 0, 64)
	queue = append(queue, root)

	for i := 0; i < len(queue); i++ {
		r.drawFrame(queue[i], ew)
		for j := range queue[i].Children {
			queue = append(queue, &queue[i].Children[j])
		}
	}
}

func (r *renderer) drawFrame(f *frame, ew *errWriter) {
	title := fmt.Sprintf(
		"%s (%d samples, %.2f%%)",
		f.Name,
		f.SampleCount,
		f.SamplePercent,
	)
	r.drawSVGFrame(&SVGFrame{
		Name:         f.Name,
		Title:        title,
		Color:        r.style.Color(f.Name),
		LeftPercent:  f.LeftPercent,
		WidthPercent: f.SamplePercent,
		Depth:        f.Depth,
	}, ew)
}

func (r *renderer) drawSVGFrame(f *SVGFrame, ew *errWriter) {
	usableWidth := float32(r.style.ImageWidth) - r.style.XMargin*2

	w := f.WidthPercent / 100 * usableWidth
	h := r.style.FrameHeight
	x := r.style.XMargin + (f.LeftPercent / 100 * usableWidth)
	y := r.style.FramesYOffset + (r.maxFrameDepth-f.Depth-1)*r.style.FrameHeight

	// Keep symbol data out of JavaScript source. XML entities are decoded
	// before event handlers run, so escaping a quote inside s('...') would not
	// prevent a crafted symbol from terminating that string.
	attributeTitle := html.EscapeString(f.Title)

	ew.printf(
		`<g class="func_g" data-title="%s" onmouseover="s(this.getAttribute('data-title'))" `+
			`onmouseout="c()" onclick="zoom(this)">`+"\n",
		attributeTitle,
	)
	ew.printf("  <title>%s</title>\n", attributeTitle)
	ew.printf(
		`  <rect x="%.1f" y="%d" width="%.1f" height="%d" fill="%s" rx="2" ry="2"/>`+"\n",
		x,
		y,
		w,
		h,
		html.EscapeString(f.Color),
	)

	text := r.fitText(f.Name, w)

	ew.printf(
		`  <text text-anchor="" x="%.1f" y="%.1f" font-size="%d" font-family="%s" fill="rgb(0,0,0)">%s</text>`+"\n",
		x+3,
		3+float32(y)+float32(h)/2,
		r.style.FontSize,
		r.style.FontFamily,
		text,
	)

	ew.printf("</g>\n")
}

// nameHash maps a frame name to a deterministic float32 in [0, 1)
// via FNV-1a to avoid per-call allocations.
func nameHash(n string) float32 {
	var h uint32 = 2166136261
	for i := range len(n) {
		h ^= uint32(n[i])
		h *= 16777619
	}

	return float32(h&0xFFFF) / 0x10000
}

func (r *renderer) fitText(text string, width float32) string {
	avail := int(width / (float32(r.style.FontSize) * r.style.FontWidth))
	if avail < 3 {
		return ""
	}

	if len(text) < avail {
		return html.EscapeString(text)
	}

	return html.EscapeString(text[:avail-2]) + ".."
}

func (proc *processor) render(out io.Writer, style Style) error {
	proc.Finalize()

	frames, maxDepth := proc.Result()
	render := newRenderer(style, maxDepth)
	ew := &errWriter{w: out}

	render.Start(ew, "Flame Graph")

	for i := range frames {
		render.DrawFrame(&frames[i], ew)
	}

	render.End(ew)

	return ew.err
}

// RenderSVG draws positioned frames in their supplied order.
func RenderSVG(out io.Writer, frames []SVGFrame, options *SVGOptions) error {
	title := options.Title
	if title == "" {
		title = "Flame Graph"
	}
	var maxDepth int
	for i := range frames {
		maxDepth = max(maxDepth, frames[i].Depth+1)
	}

	render := newRenderer(options.Style, maxDepth)
	ew := &errWriter{w: out}
	render.Start(ew, title)
	if options.Header != nil {
		options.Header(ew)
	}
	for i := range frames {
		render.drawSVGFrame(&frames[i], ew)
	}
	render.End(ew)

	return ew.err
}
