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
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/pkg/types"
)

// failFrame returns a diagnostic frame string for unresolvable addresses.
func failFrame(reason, path string) string {
	if reason == "" && path == "" {
		return "unknown"
	}

	return "unknown " + reason + path
}

// formatName returns the symbol name, the outermost source function name,
// or an address, in that order. Stack filters rely on kernel offsets and modules.
// Unnamed user frames show the translated ELF address when available,
// otherwise the original runtime PC. Both include the mapped path when known.
func (f *ResolvedFrame) formatName(pc uint64) string {
	if f != nil && f.Symbol != nil {
		if f.Symbol.Module != "" {
			return fmt.Sprintf("%s/+%d %s", f.Symbol.Name, f.Offset, f.Symbol.Module)
		}
		return f.Symbol.Name
	}
	if name := f.outerFunctionName(); name != "" {
		return name
	}

	addressText, path := f.formatAddress(pc)
	if isMappedFilePath(path) {
		// Keep arbitrary filename bytes distinct in UTF-8 output and escape
		// the folded-stack delimiter separately.
		quoted := strconv.Quote(path)
		path = strings.ReplaceAll(quoted[1:len(quoted)-1], ";", `\x3b`)
		return addressText + " [" + path + "]"
	}
	return addressText
}

// A stripped ELF may only have names in pclntab or DWARF. The last frame
// names the enclosing function after any inlined calls.
func (f *ResolvedFrame) outerFunctionName() string {
	if f == nil || len(f.LineInfo.Frames) == 0 {
		return ""
	}
	return f.LineInfo.Frames[len(f.LineInfo.Frames)-1].Name
}

// Keep the path separate so a short address can fit the profile text budget.
func (f *ResolvedFrame) formatAddress(pc uint64) (addressText, path string) {
	addressPrefix, address, path := f.selectAddress(pc)
	return addressPrefix + "0x" + strconv.FormatUint(address, 16), path
}

// Select the ELF address when known, otherwise use the runtime PC.
// The budget calculation needs only the prefix, before formatting the address.
func (f *ResolvedFrame) selectAddress(pc uint64) (addressPrefix string, address uint64, path string) {
	if f == nil { // A user stack without a PID.
		return "PC ", pc, ""
	}

	failure := f.userSymbolFailure()
	if failure == nil {
		return "", pc, ""
	}
	if failure.hasELFPC && !failure.useRuntimePC {
		return "ELF ", failure.elfPC, failure.path
	}
	return "PC ", pc, failure.path
}

// appendFrames expands one physical PC in leaf-first order. The outer
// frame retains the original symbol, including its kernel offset and module.
func (f *ResolvedFrame) appendFrames(dst []types.ProfileFrame, pc uint64) []types.ProfileFrame {
	if f == nil || len(f.LineInfo.Frames) == 0 {
		return append(dst, types.ProfileFrame{Name: f.formatName(pc)})
	}
	dst = append(dst, f.LineInfo.Frames...)
	dst[len(dst)-1].Name = f.formatName(pc)
	return dst
}

// FormatBatchFrames expands inline frames in root-first order within the batch limits.
// A stack with only PCs preserves unresolved user addresses.
func (s ResolvedStack) FormatBatchFrames() []types.ProfileFrame {
	return formatFrames(s.PCs, s.Frames, types.MaxProfileSampleFrames, types.MaxProfileBatchTextBytes)
}

// FormatAllFrames returns every resolved frame in root-first order for direct
// output. Consumers that enqueue samples must use FormatBatchFrames instead.
func (s ResolvedStack) FormatAllFrames() []types.ProfileFrame {
	return formatFrames(s.PCs, s.Frames, 0, 0)
}

// Two zero limits skip batch accounting for direct output.
func formatFrames(pcs []uint64, resolved []ResolvedFrame, maxFrames, maxSampleTextBytes int) []types.ProfileFrame {
	// For a partial result, keep any unresolved PCs before the padding.
	if len(resolved) < len(pcs) {
		if end := slices.Index(pcs[len(resolved):], uint64(0)); end >= 0 {
			pcs = pcs[:len(resolved)+end]
		}
	}
	frameAt := func(i int) *ResolvedFrame {
		if i >= len(resolved) {
			return nil
		}
		return &resolved[i]
	}

	const maxPCBytes = len("0xffffffffffffffff")
	applyLimits := maxFrames != 0 || maxSampleTextBytes != 0
	var reservedBytes, textBytesLeft int
	if applyLimits {
		// User and kernel stacks are cached independently, so each gets half
		// the text budget left after reserving space for native and IRQ labels.
		const labelBytes = 256
		textBytesLeft = (maxSampleTextBytes - labelBytes) / 2

		// Reserve space for each PC so inline frames cannot crowd out callers.
		for i, pc := range pcs {
			addressPrefix, _, _ := frameAt(i).selectAddress(pc)
			reservedBytes += maxPCBytes + len(addressPrefix)
		}
	}

	frames := make([]types.ProfileFrame, 0, len(pcs))
	for i, pc := range pcs {
		frame := frameAt(i)
		start := len(frames)
		frames = frame.appendFrames(frames, pc)
		if !applyLimits {
			continue
		}

		chain := frames[start:]
		chainBytes := 0
		for _, f := range chain {
			chainBytes += len(f.Name) + len(f.File)
		}

		remainingPCs := len(pcs) - i - 1
		addressPrefix, _, _ := frame.selectAddress(pc)
		reservedBytes -= maxPCBytes + len(addressPrefix)
		availableBytes := textBytesLeft - reservedBytes
		if len(frames)+remainingPCs > maxFrames || chainBytes > availableBytes {
			chain[0] = frame.formatSingleFrame(chain, pc, availableBytes)
			clear(chain[1:])
			frames = frames[:start+1]
			chainBytes = len(chain[0].Name) + len(chain[0].File)
		}
		textBytesLeft -= chainBytes
	}
	// Both the sampled PCs and their inline frames arrive leaf first.
	// Reverse them together so the aggregator sees main → outer → inner.
	slices.Reverse(frames)
	return frames
}

// Only the first position describes the sampled instruction. Other locations
// are call sites and must not be attributed to the physical PC.
func (f *ResolvedFrame) formatSingleFrame(chain []types.ProfileFrame, pc uint64, availableBytes int) types.ProfileFrame {
	frame := types.ProfileFrame{Name: chain[len(chain)-1].Name}
	leaf := chain[0]
	hasPosition := hasSourcePosition(leaf)
	needsRoom := hasPosition && len(frame.Name)+len(leaf.File) > availableBytes
	if len(frame.Name) > availableBytes {
		frame.Name, _ = f.formatAddress(pc)
	} else if needsRoom && f.Symbol == nil && f.outerFunctionName() == "" {
		// Prefer the sampled location to an optional path.
		if addressText, _ := f.formatAddress(pc); len(addressText)+len(leaf.File) <= availableBytes {
			frame.Name = addressText
		}
	}
	if hasPosition && len(frame.Name)+len(leaf.File) <= availableBytes {
		frame.File, frame.Line = leaf.File, leaf.Line
	}
	return frame
}

func hasSourcePosition(frame types.ProfileFrame) bool {
	return frame.File != "" && frame.Line > 0
}

// FormatFramesByPC groups frames by sampled PC, innermost first. Each group ends
// with the physical function name or the original address on lookup failure.
func (s ResolvedStack) FormatFramesByPC() [][]types.ProfileFrame {
	if len(s.PCs) == 0 {
		return nil
	}
	locations := make([][]types.ProfileFrame, 0, len(s.PCs))
	frames := make([]types.ProfileFrame, 0, len(s.PCs))
	for i, pc := range s.PCs {
		if pc == 0 {
			break
		}
		start := len(frames)
		if s.Err != nil || i >= len(s.Frames) {
			frames = append(frames, types.ProfileFrame{Name: fmt.Sprintf("0x%x", pc)})
		} else {
			frames = s.Frames[i].appendFrames(frames, pc)
			for j := start; j < len(frames); j++ {
				if !hasSourcePosition(frames[j]) {
					frames[j].File, frames[j].Line = "", 0
				}
			}
		}
		// Appending to one chain must not overwrite the next PC's frames.
		locations = append(locations, frames[start:len(frames):len(frames)])
	}
	return locations
}

// WriteStackLocations prints physical frames followed by source chains at the same indices.
func WriteStackLocations(w io.Writer, locations [][]types.ProfileFrame) error {
	for i, chain := range locations {
		if len(chain) == 0 {
			continue
		}
		if _, err := fmt.Fprintf(w, "\t#%-2d  %s\n", i, chain[len(chain)-1].Name); err != nil {
			return err
		}
	}
	for i, chain := range locations {
		for _, frame := range chain {
			if !hasSourcePosition(frame) {
				continue
			}
			if _, err := fmt.Fprintf(w, "\t  #%d %q %q:%d\n", i, frame.Name, frame.File, frame.Line); err != nil {
				return err
			}
		}
	}
	return nil
}

// FormatKernelText formats one physical frame per line, leaf first.
// Scheduler tick and TCP retransmit events distinguish addresses below the
// first kernel symbol from failures to read the symbol table.
func (s ResolvedStack) FormatKernelText() string {
	var text strings.Builder
	for i, pc := range s.PCs {
		if pc == 0 {
			break
		}
		if i > 0 {
			text.WriteByte('\n')
		}

		resolved := s.Err == nil && i < len(s.Frames)
		switch {
		case resolved && s.Frames[i].Symbol != nil:
			text.WriteString(s.Frames[i].formatName(pc))
		case resolved && errors.Is(s.Frames[i].SymbolErr, errBeforeFirstKernelSymbol):
			fmt.Fprintf(&text, "%s/+%d ", ksymUnknown.Name, pc)
		default:
			text.WriteString("unknown ksym-not-found")
		}
	}

	return text.String()
}
