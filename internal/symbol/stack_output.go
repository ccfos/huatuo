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

package symbol

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/pkg/types"
)

type outType uint8

const (
	outTypeString outType = iota
	outTypeBytes
)

type stackFrames struct {
	strings []string
	bytes   [][]byte
}

// failFrame returns a diagnostic frame string for unresolvable addresses.
func failFrame(reason, path string) string {
	if reason == "" && path == "" {
		return "unknown"
	}

	return "unknown " + reason + path
}

// resolveStack preserves frame order and stops at the first zero PC.
func resolveStack(stack []uint64, resolve func(addr uint64) string, out ...outType) stackFrames {
	mode := outTypeString
	if len(out) > 0 {
		mode = out[0]
	}
	frames := stackFrames{
		strings: []string{},
		bytes:   [][]byte{},
	}
	if mode == outTypeBytes {
		frames.bytes = make([][]byte, 0, len(stack))
	} else {
		frames.strings = make([]string, 0, len(stack))
	}
	valid := len(stack)
	for i, addr := range stack {
		if addr == 0 {
			valid = i
			break
		}
	}

	for i := 0; i < valid; i++ {
		addr := stack[i]
		name := resolve(addr)
		if name == "" {
			name = failFrame("", "")
		}
		if mode == outTypeBytes {
			frames.bytes = append(frames.bytes, []byte(name))
		} else {
			frames.strings = append(frames.strings, name)
		}
	}
	return frames
}

// PhysicalName preserves the kernel offset and module used by stack filters.
// Unnamed user frames show the translated ELF address when available,
// otherwise the original runtime PC. Both include the mapped path when known.
func (f *ResolvedFrame) PhysicalName(pc uint64) string {
	if f != nil && f.Symbol != nil {
		if f.Symbol.Module != "" {
			return fmt.Sprintf("%s/+%d %s", f.Symbol.Name, f.Offset, f.Symbol.Module)
		}
		return f.Symbol.Name
	}
	if name := f.sourceFunction(); name != "" {
		return name
	}

	address, path := f.fallbackAddress(pc)
	if isLibPath(path) {
		// Keep arbitrary filename bytes distinct in UTF-8 output and escape
		// the folded-stack delimiter separately.
		quoted := strconv.Quote(path)
		path = strings.ReplaceAll(quoted[1:len(quoted)-1], ";", `\x3b`)
		return address + " [" + path + "]"
	}
	return address
}

// A stripped ELF may have a name only in pclntab or DWARF.
func (f *ResolvedFrame) sourceFunction() string {
	if f == nil || len(f.LineInfo.Frames) == 0 {
		return ""
	}
	return f.LineInfo.Frames[len(f.LineInfo.Frames)-1].Name
}

func (f *ResolvedFrame) fallbackAddress(pc uint64) (address, path string) {
	label, addr, path := f.addressParts(pc)
	return label + "0x" + strconv.FormatUint(addr, 16), path
}

func (f *ResolvedFrame) addressParts(pc uint64) (label string, address uint64, path string) {
	if f == nil { // A user stack without a PID.
		return "PC ", pc, ""
	}

	//nolint:errorlint // The resolver stores the miss directly, with its cause inside.
	miss, ok := f.SymbolErr.(*userSymbolError)
	if !ok {
		return "", pc, ""
	}
	if miss.hasELFPC {
		return "ELF ", miss.elfPC, miss.path
	}
	return "PC ", pc, miss.path
}

// AppendProfileFrames expands one physical PC in leaf-first order. The outer
// frame retains the original symbol, including its kernel offset and module.
func (f *ResolvedFrame) AppendProfileFrames(dst []types.ProfileFrame, pc uint64) []types.ProfileFrame {
	if f == nil || len(f.LineInfo.Frames) == 0 {
		return append(dst, types.ProfileFrame{Name: f.PhysicalName(pc)})
	}
	dst = append(dst, f.LineInfo.Frames...)
	dst[len(dst)-1].Name = f.PhysicalName(pc)
	return dst
}

// RootFirstProfileFrames builds one side of a sample. User and kernel stacks
// are cached independently, so each gets half the text left after reserving
// space for the fixed native and IRQ labels (comm, PID, CPU and reason or IRQ).
func RootFirstProfileFrames(pcs []uint64, resolved []ResolvedFrame, maxFrames, maxSampleTextBytes int) []types.ProfileFrame {
	const labelBytes = 256
	frameAt := func(i int) *ResolvedFrame {
		if i >= len(resolved) {
			return nil
		}
		return &resolved[i]
	}

	// Reserve each address with its own label. Kernel addresses have none.
	const maxPCBytes = len("0xffffffffffffffff")
	reserved := 0
	for i, pc := range pcs {
		if pc == 0 {
			pcs = pcs[:i]
			break
		}
		label, _, _ := frameAt(i).addressParts(pc)
		reserved += maxPCBytes + len(label)
	}

	textLeft := (maxSampleTextBytes - labelBytes) / 2
	frames := make([]types.ProfileFrame, 0, len(pcs))
	for i, pc := range pcs {
		frame := frameAt(i)
		start := len(frames)
		frames = frame.AppendProfileFrames(frames, pc)
		chain := frames[start:]
		text := 0
		for _, f := range chain {
			text += len(f.Name) + len(f.File)
		}

		remaining := len(pcs) - i - 1
		label, _, _ := frame.addressParts(pc)
		reserved -= maxPCBytes + len(label)
		available := textLeft - reserved
		if len(frames)+remaining > maxFrames || text > available {
			chain[0] = frame.singleProfileFrame(chain, pc, available)
			clear(chain[1:])
			frames = frames[:start+1]
			text = len(chain[0].Name) + len(chain[0].File)
		}
		textLeft -= text
	}
	slices.Reverse(frames)
	return frames
}

// Only the first position describes the sampled instruction. Other locations
// are call sites and must not be attributed to the physical PC.
func (f *ResolvedFrame) singleProfileFrame(chain []types.ProfileFrame, pc uint64, available int) types.ProfileFrame {
	frame := types.ProfileFrame{Name: chain[len(chain)-1].Name}
	leaf := chain[0]
	hasPosition := !missingPosition(leaf)
	needsRoom := hasPosition && len(frame.Name)+len(leaf.File) > available
	if len(frame.Name) > available {
		frame.Name, _ = f.fallbackAddress(pc)
	} else if needsRoom && f.Symbol == nil && f.sourceFunction() == "" {
		// Prefer the sampled location to an optional path.
		if address, _ := f.fallbackAddress(pc); len(address)+len(leaf.File) <= available {
			frame.Name = address
		}
	}
	if hasPosition && len(frame.Name)+len(leaf.File) <= available {
		frame.File, frame.Line = leaf.File, leaf.Line
	}
	return frame
}

func missingPosition(frame types.ProfileFrame) bool {
	return frame.File == "" || frame.Line <= 0
}

// EventStack retains one physical name per PC for event filters. Source chains
// use the same indices and are omitted when none of the PCs has a location.
func EventStack(pcs []uint64, resolved []ResolvedFrame) ([]string, [][]types.ProfileFrame) {
	names := make([]string, len(resolved))
	var locations [][]types.ProfileFrame
	for i := range resolved {
		frame := &resolved[i]
		names[i] = frame.PhysicalName(pcs[i])
		chain := frame.LineInfo.Frames
		if len(chain) == 0 || len(chain) == 1 && missingPosition(chain[0]) {
			continue
		}
		if len(chain) == 1 && chain[0].Name == "" {
			chain = slices.Clone(chain)
			chain[0].Name = names[i]
		} else if len(chain) > 1 && slices.ContainsFunc(chain, missingPosition) {
			chain = slices.DeleteFunc(slices.Clone(chain), missingPosition)
			if len(chain) == 0 {
				continue
			}
		}
		if locations == nil {
			locations = make([][]types.ProfileFrame, len(resolved))
		}
		locations[i] = chain
	}
	return names, locations
}

// FormatStackLines numbers nonempty stack lines from zero.
func FormatStackLines(w io.Writer, stack string) error {
	i := 0
	for _, frame := range strings.Split(strings.TrimRight(stack, "\n"), "\n") {
		if frame == "" {
			continue
		}
		if _, err := fmt.Fprintf(w, "\t#%-2d  %s\n", i, frame); err != nil {
			return err
		}
		i++
	}
	return nil
}

// FormatStackLocations prints source chains with their zero-based physical frame index.
func FormatStackLocations(w io.Writer, locations [][]types.ProfileFrame) error {
	for i, chain := range locations {
		for _, frame := range chain {
			if missingPosition(frame) {
				continue
			}
			if _, err := fmt.Fprintf(w, "\t  #%d %q %q:%d\n", i, frame.Name, frame.File, frame.Line); err != nil {
				return err
			}
		}
	}
	return nil
}
