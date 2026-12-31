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
	"fmt"
	"sort"
	"strings"

	"github.com/ccfos/huatuo/pkg/types"
)

// Stack holds a root-to-leaf call stack and its aggregate weight.
type Stack struct {
	Frames  []types.ProfileFrame
	Samples int64 // Measured in the profile's selected unit.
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
	index    map[types.ProfileFrame]int
	maxDepth int
}

func (p *processor) Process(stack Stack) {
	frames := &p.frames
	index := &p.index

	depth := 0
	for _, key := range stack.Frames {
		// Preserve folded output normalization without encoding and splitting stacks.
		key.Name = strings.TrimSpace(foldedReplacer.Replace(key.Name))
		if key.Name == "" && key.File == "" {
			continue
		}

		if key.File == "" || key.Line <= 0 {
			key.File, key.Line = "", 0
		}

		// Small fan-outs avoid a map allocation; wide trees use indexed lookup.
		if *index == nil && len(*frames) > 8 {
			*index = make(map[types.ProfileFrame]int, len(*frames))
			for i := range *frames {
				(*index)[(*frames)[i].ProfileFrame] = i
			}
		}

		fr := findFrame(*frames, *index, key)
		if fr == nil {
			f := frame{
				ProfileFrame: key,
				Depth:        depth,
			}
			*frames = append(*frames, f)
			if *index != nil {
				(*index)[key] = len(*frames) - 1
			}

			fr = &(*frames)[len(*frames)-1]
		}

		fr.SampleCount += stack.Samples
		frames = &fr.Children
		index = &fr.childIndex
		depth++
	}

	if depth > p.maxDepth {
		p.maxDepth = depth
	}
}

func (p *processor) Finalize() int64 {
	var total int64
	for i := range p.frames {
		total += p.frames[i].SampleCount
	}

	p.layout(p.frames, p.index, 0)
	p.index = nil
	return total
}

func (p *processor) Result() (frames []frame, maxDepth int) {
	return p.frames, p.maxDepth
}

func (p *processor) layout(frames []frame, index map[types.ProfileFrame]int, left int64) {
	// A literal sibling can already have the name of a formatted location.
	// Keep literal names intact, including those that look like our suffix.
	for i := range frames {
		f := &frames[i]
		if f.File == "" {
			continue
		}

		name := displayName(f.ProfileFrame)
		label := name
		for n := 1; findFrame(frames, index, types.ProfileFrame{Name: label}) != nil; n++ {
			label = fmt.Sprintf("%s [source %d]", name, n)
		}
		f.ProfileFrame = types.ProfileFrame{Name: label}
	}

	if len(frames) > 1 {
		sort.Slice(frames, func(i, j int) bool {
			return frames[i].Name < frames[j].Name
		})
	}

	// Accumulate weights exactly so adjacent frames share a pixel boundary.
	for i := range frames {
		f := &frames[i]
		f.LeftSamples = left
		p.layout(f.Children, f.childIndex, left)
		f.childIndex = nil
		left += f.SampleCount
	}
}

func findFrame(frames []frame, index map[types.ProfileFrame]int, key types.ProfileFrame) *frame {
	if index != nil {
		if i, ok := index[key]; ok {
			return &frames[i]
		}
		return nil
	}

	for i := range frames {
		if frames[i].ProfileFrame == key {
			return &frames[i]
		}
	}

	return nil
}
