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
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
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
	for _, addr := range stack {
		if addr == 0 {
			break
		}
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

// IsCacheable reports whether a later sample can reuse this frame
// without hiding a failed lookup or an unverified mapping.
func (f *ResolvedFrame) IsCacheable() bool {
	if f.SymbolErr != nil {
		// A verified ELF may have no symbol for the PC, even with a Go line.
		failure := f.userSymbolFailure()
		if failure == nil || !failure.hasELFPC || failure.cause != nil {
			return false
		}
	} else if f.Symbol == nil || f.Symbol.Name == "" {
		return false
	}
	//nolint:errorlint // A joined error may also contain an I/O failure.
	if f.LineErr == ErrLinesDisabled {
		return f.Symbol != nil && f.Symbol.Module != ""
	}
	//nolint:errorlint // Only accept a standalone miss.
	if f.LineInfo.Fallback != nil && f.LineInfo.Fallback != addr2line.ErrNoInlineInfo {
		return false
	}
	if len(f.LineInfo.Frames) > 1 && !f.LineInfo.FullChain {
		return false
	}
	return f.LineErr == nil || isSourceInfoMissing(f.LineErr)
}

// A missing debug file in one search path must not mask another path's
// permission, I/O or budget error. All causes must be ordinary misses.
func isSourceInfoMissing(err error) bool {
	switch cause := err.(type) { //nolint:errorlint // Inspect every branch of joined errors.
	case *userSymbolError:
		// An unreadable maps file may still leave a non-PIE symbol.
		return false
	case interface{ Unwrap() []error }:
		causes := cause.Unwrap()
		for _, e := range causes {
			if !isSourceInfoMissing(e) {
				return false
			}
		}
		return len(causes) > 0
	case interface{ Unwrap() error }:
		return isSourceInfoMissing(cause.Unwrap())
	default:
		return errors.Is(err, addr2line.ErrSourceLineNotFound) || errors.Is(err, os.ErrNotExist)
	}
}

// DisplayName returns the symbol name, the outermost source function name,
// or an address, in that order. Stack filters rely on kernel offsets and modules.
// Unnamed user frames show the translated ELF address when available,
// otherwise the original runtime PC. Both include the mapped path when known.
func (f *ResolvedFrame) DisplayName(pc uint64) string {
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
	addressPrefix, address, path := f.addressForDisplay(pc)
	return addressPrefix + "0x" + strconv.FormatUint(address, 16), path
}

// Select the ELF address when known, otherwise use the runtime PC.
// The budget calculation needs only the prefix, before formatting the address.
func (f *ResolvedFrame) addressForDisplay(pc uint64) (addressPrefix string, address uint64, path string) {
	if f == nil { // A user stack without a PID.
		return "PC ", pc, ""
	}

	failure := f.userSymbolFailure()
	if failure == nil {
		return "", pc, ""
	}
	if failure.hasELFPC {
		return "ELF ", failure.elfPC, failure.path
	}
	return "PC ", pc, failure.path
}

// AppendProfileFrames expands one physical PC in leaf-first order. The outer
// frame retains the original symbol, including its kernel offset and module.
func (f *ResolvedFrame) AppendProfileFrames(dst []types.ProfileFrame, pc uint64) []types.ProfileFrame {
	if f == nil || len(f.LineInfo.Frames) == 0 {
		return append(dst, types.ProfileFrame{Name: f.DisplayName(pc)})
	}
	dst = append(dst, f.LineInfo.Frames...)
	dst[len(dst)-1].Name = f.DisplayName(pc)
	return dst
}

// ResolveProfileStack keeps the original PCs for display. A user stack without
// a PID has no symbol results and must never be looked up as a kernel stack.
func (r *Resolver) ResolveProfileStack(pid uint32, kernel bool, pcs []uint64) ([]uint64, []ResolvedFrame, error) {
	if kernel {
		pid = 0
	} else if pid == 0 {
		if err := checkStackDepth(pcs); err != nil {
			return nil, nil, err
		}
		return stackPrefix(pcs), nil, nil
	}
	resolved, err := r.Symbolize(pid, pcs)
	if err != nil {
		return nil, nil, err
	}
	return pcs[:len(resolved)], resolved, nil
}

// BuildProfileFrames converts the leaf-first stack from ResolveProfileStack
// into root-to-leaf profile frames. It expands inline calls when space permits
// and keeps at least one frame per sampled PC.
func BuildProfileFrames(pcs []uint64, resolved []ResolvedFrame, maxFrames, maxSampleTextBytes int) []types.ProfileFrame {
	const labelBytes = 256
	// For a partial result, keep any unresolved PCs before the padding.
	if len(resolved) > 0 && len(resolved) < len(pcs) {
		pcs = stackPrefix(pcs)
	}
	frameAt := func(i int) *ResolvedFrame {
		if i >= len(resolved) {
			return nil
		}
		return &resolved[i]
	}

	// Reserve room for each PC and its prefix so an inline chain cannot
	// crowd out the remaining addresses. Kernel addresses have no prefix.
	const maxPCBytes = len("0xffffffffffffffff")
	reservedBytes := 0
	for i, pc := range pcs {
		addressPrefix, _, _ := frameAt(i).addressForDisplay(pc)
		reservedBytes += maxPCBytes + len(addressPrefix)
	}

	// User and kernel stacks are cached independently, so each gets half
	// the text budget left after reserving space for native and IRQ labels.
	textBytesLeft := (maxSampleTextBytes - labelBytes) / 2
	frames := make([]types.ProfileFrame, 0, len(pcs))
	for i, pc := range pcs {
		frame := frameAt(i)
		start := len(frames)
		frames = frame.AppendProfileFrames(frames, pc)
		chain := frames[start:]
		chainBytes := 0
		for _, f := range chain {
			chainBytes += len(f.Name) + len(f.File)
		}

		remainingPCs := len(pcs) - i - 1
		addressPrefix, _, _ := frame.addressForDisplay(pc)
		reservedBytes -= maxPCBytes + len(addressPrefix)
		availableBytes := textBytesLeft - reservedBytes
		if len(frames)+remainingPCs > maxFrames || chainBytes > availableBytes {
			chain[0] = frame.singleProfileFrame(chain, pc, availableBytes)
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
func (f *ResolvedFrame) singleProfileFrame(chain []types.ProfileFrame, pc uint64, availableBytes int) types.ProfileFrame {
	frame := types.ProfileFrame{Name: chain[len(chain)-1].Name}
	leaf := chain[0]
	hasPosition := !missingPosition(leaf)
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
		names[i] = frame.DisplayName(pcs[i])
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

// FormatStackLines numbers nonempty lines from a multiline stack or individual frames.
func FormatStackLines(w io.Writer, stack ...string) error {
	i := 0
	for _, frame := range stack {
		for line := range strings.SplitSeq(frame, "\n") {
			if line == "" {
				continue
			}
			if _, err := fmt.Fprintf(w, "\t#%-2d  %s\n", i, line); err != nil {
				return err
			}
			i++
		}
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
