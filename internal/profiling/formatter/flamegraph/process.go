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
	"sort"
	"strings"

	"github.com/ccfos/huatuo/pkg/types"
)

// A display name alone cannot distinguish a function containing spaces
// from a shorter function followed by a file name.
type frameKey struct {
	types.ProfileFrame
	kernel bool
}

var foldedReplacer = strings.NewReplacer(
	";",
	":",
	"\r",
	" ",
	"\n",
	" ",
)

type processor struct {
	frames   []frame
	index    map[frameKey]int
	maxDepth int
}

func (p *processor) Process(stack []frameKey, samples int64) {
	frames := &p.frames
	index := &p.index

	depth := 0
	for _, key := range stack {
		// Preserve folded output normalization without encoding and splitting stacks.
		key.Name = strings.TrimSpace(foldedReplacer.Replace(key.Name))
		if key.Name == "" && key.File == "" {
			continue
		}

		if key.File == "" || key.Line <= 0 {
			key.File, key.Line = "", 0
		} else if key.kernel {
			key.Name = kernelFunction(key.Name)
		}

		// Small fan-outs avoid a map allocation; wide trees use indexed lookup.
		if *index == nil && len(*frames) > 8 {
			*index = make(map[frameKey]int, len(*frames))
			for i := range *frames {
				(*index)[(*frames)[i].key] = i
			}
		}

		var fr *frame
		if *index != nil {
			if i, ok := (*index)[key]; ok {
				fr = &(*frames)[i]
			}
		} else {
			fr = findFrame(*frames, key)
		}

		if fr == nil {
			f := frame{
				key:   key,
				Name:  key.displayName(),
				Depth: depth,
			}
			*frames = append(*frames, f)
			if *index != nil {
				(*index)[key] = len(*frames) - 1
			}

			fr = &(*frames)[len(*frames)-1]
		}

		fr.SampleCount += samples
		frames = &fr.Children
		index = &fr.childIndex
		depth++
	}

	if depth > p.maxDepth {
		p.maxDepth = depth
	}
}

func (p *processor) Finalize() {
	p.sort(p.frames)

	var total int64
	for i := range p.frames {
		total += p.frames[i].SampleCount
	}

	p.calcPcts(p.frames, total, 0)
}

func (p *processor) Result() (frames []frame, maxDepth int) {
	return p.frames, p.maxDepth
}

func (p *processor) sort(frames []frame) {
	sort.Slice(frames, func(i, j int) bool {
		return frames[i].Name < frames[j].Name
	})

	for i := range frames {
		p.sort(frames[i].Children)
	}
}

// calcPcts expresses every frame as a share of the whole profile, because the
// renderer turns SamplePercent/LeftPercent into absolute pixel offsets. Summing
// one level at a time stretches children across the parent's full span and makes
// the "N samples, P%" title disagree with its own sample count.
func (p *processor) calcPcts(frames []frame, total int64, leftPct float32) {
	if total == 0 {
		return
	}

	d := leftPct

	for i := range frames {
		pct := float32(frames[i].SampleCount) / float32(total) * 100
		frames[i].SamplePercent = pct
		frames[i].LeftPercent = d
		d += pct
	}

	for i := range frames {
		p.calcPcts(frames[i].Children, total, frames[i].LeftPercent)
	}
}

func findFrame(frames []frame, key frameKey) *frame {
	for i := range frames {
		if frames[i].key == key {
			return &frames[i]
		}
	}

	return nil
}
