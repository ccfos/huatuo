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

package addr2line

import (
	"cmp"
	"debug/dwarf"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"slices"

	"github.com/go-delve/delve/pkg/dwarf/godwarf"
	"github.com/go-delve/delve/pkg/dwarf/reader"

	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxLineRows          = 1 << 20
	maxCompileUnits      = 1 << 18
	maxTreeEntries       = 1 << 17
	maxRangePairs        = 1 << 16
	maxTreeDepth         = 128
	maxInlineChainFrames = 64 // Includes the enclosing function.
	maxNameReferences    = 32
)

// Resolve keeps a verified line if only inline expansion fails.
func (r *DWARFReader) Resolve(pc uint64) (_ SourceLines, err error) {
	if r.data == nil {
		return SourceLines{}, ErrClosed
	}
	if r.copied == 0 {
		defer r.mapping.RecoverReadFault(debug.SetPanicOnFault(true), &err)
	}
	// Keep partial lines local so a mapping fault returns no source frames.
	var result SourceLines
	entries := r.data.Reader()
	cu, err := entries.SeekPC(pc)
	if errors.Is(err, dwarf.ErrUnknownPC) {
		return r.lineWithoutRange(pc)
	}
	if err != nil {
		return result, err
	}
	lines, err := r.data.LineReader(cu)
	if err != nil {
		return result, err
	}
	var pos types.ProfileFrame
	var files []*dwarf.LineFile
	if lines != nil {
		pos, err = sourcePosition(lines, pc)
		if err != nil {
			return result, err
		}
		files = lines.Files()
		if pos.File != "" {
			result.Frames = []types.ProfileFrame{pos}
		}
	}
	if r.expandInline && !cu.Children {
		result.Fallback = ErrNoInlineInfo
	}
	if r.expandInline && cu.Children {
		frames, err := r.inlineFrames(entries, pc, pos, files)
		if err == nil {
			return SourceLines{
				Frames:    frames,
				FullChain: true,
			}, nil
		}
		if len(result.Frames) == 0 && !errors.Is(err, ErrNoInlineInfo) {
			return result, err
		}
		result.Fallback = err
	}
	if len(result.Frames) == 0 {
		return SourceLines{}, fmt.Errorf("addr2line: pc %#x: %w", pc, ErrSourceLineNotFound)
	}
	return result, nil
}

// Line sequences may overlap. Only keep a position if all matches agree.
func sourcePosition(lines *dwarf.LineReader, pc uint64) (types.ProfileFrame, error) {
	var pos types.ProfileFrame
	var prev, next dwarf.LineEntry
	for i := 0; i < maxLineRows; i++ {
		if err := lines.Next(&next); err != nil {
			if err != io.EOF { //nolint:errorlint // A wrapped EOF may indicate a decoding failure.
				return pos, err
			}
			if i > 0 && !prev.EndSequence {
				return pos, io.ErrUnexpectedEOF
			}
			return pos, nil
		}
		if i > 0 && !prev.EndSequence {
			if next.Address < prev.Address {
				return pos, errors.New("decreasing DWARF line address")
			}
			if prev.Address <= pc && pc < next.Address && prev.File != nil && prev.File.Name != "" && prev.Line > 0 {
				frame := types.ProfileFrame{
					File: prev.File.Name,
					Line: int64(prev.Line),
				}
				if pos.File != "" && pos != frame {
					return pos, fmt.Errorf("conflicting lines for PC %#x", pc)
				}
				pos = frame
			}
		}
		prev = next
	}
	return pos, errors.New("DWARF line row limit exceeded")
}

const attrMIPSLinkageName dwarf.Attr = 0x2007

func (r *DWARFReader) inlineFrames(entries *dwarf.Reader, pc uint64, pos types.ProfileFrame, files []*dwarf.LineFile) ([]types.ProfileFrame, error) {
	tree, err := r.functionTree(entries, pc)
	if err != nil {
		return nil, err
	}
	chain := append(reader.InlineStack(tree, pc), tree)
	if len(chain) > maxInlineChainFrames {
		return nil, errors.New("inline frame budget exceeded")
	}
	frames := make([]types.ProfileFrame, 0, len(chain))
	refs := r.data.Reader()
	for i, node := range chain {
		// InlineStack can return two siblings covering the same PC.
		if i > 0 && !slices.Contains(node.Children, chain[i-1]) {
			return nil, errors.New("ambiguous overlapping DWARF function paths")
		}
		if err := inheritFunctionAttrs(refs, node.Entry.(*dwarf.Entry)); err != nil {
			return nil, err
		}
		for _, attr := range []dwarf.Attr{dwarf.AttrName, dwarf.AttrLinkageName, attrMIPSLinkageName} {
			if name, _ := node.Val(attr).(string); name != "" {
				pos.Name = name
				break
			}
		}
		if pos.Name == "" {
			return nil, errors.New("DWARF function has no name")
		}
		frames = append(frames, pos)
		if node == tree {
			break
		}
		pos = types.ProfileFrame{}
		if file, ok := node.Val(dwarf.AttrCallFile).(int64); ok && files != nil {
			if file < 0 || file >= int64(len(files)) {
				return nil, errors.New("invalid DWARF call file")
			}
			if files[file] != nil {
				pos.File = files[file].Name
			}
		}
		pos.Line, _ = node.Val(dwarf.AttrCallLine).(int64)
		if pos.Line < 0 {
			return nil, errors.New("invalid DWARF call line")
		}
	}
	return frames, nil
}

// Some units describe their code only in the line table. An independent
// line is still useful, but cannot identify an unambiguous inline tree.
func (r *DWARFReader) lineWithoutRange(pc uint64) (SourceLines, error) {
	var pos types.ProfileFrame
	entries := r.data.Reader()
	for i := 0; r.hasLines; i++ {
		if i >= maxCompileUnits {
			return SourceLines{}, errors.New("DWARF compilation unit limit exceeded")
		}
		e, err := entries.Next()
		if err != nil {
			return SourceLines{}, err
		}
		if e == nil {
			break
		}
		entries.SkipChildren()
		if e.Tag != dwarf.TagCompileUnit || e.Val(dwarf.AttrRanges) != nil || e.Val(dwarf.AttrHighpc) != nil {
			continue
		}
		lines, err := r.data.LineReader(e)
		if err != nil {
			return SourceLines{}, err
		}
		if lines == nil {
			continue
		}
		hit, err := sourcePosition(lines, pc)
		if err != nil {
			return SourceLines{}, err
		}
		if hit.File == "" {
			continue
		}
		if pos.File != "" && pos != hit {
			return SourceLines{}, fmt.Errorf("conflicting lines for PC %#x", pc)
		}
		pos = hit
	}
	if pos.File == "" {
		return SourceLines{}, fmt.Errorf("addr2line: pc %#x: %w", pc, ErrSourceLineNotFound)
	}
	result := SourceLines{Frames: []types.ProfileFrame{pos}}
	if r.expandInline {
		result.Fallback = errors.New("missing compile unit address range")
	}
	return result, nil
}

// Build only the function and inline nodes that Delve needs. LoadTree would
// decode this subtree again and widen parent ranges to include their children.
func (r *DWARFReader) functionTree(entries *dwarf.Reader, pc uint64) (*godwarf.Tree, error) {
	type scope struct {
		active bool
		parent *godwarf.Tree
	}
	scopes := []scope{{active: true}}
	var root *godwarf.Tree
	remainingRanges := maxRangePairs
	for remaining := maxTreeEntries; remaining > 0; remaining-- {
		e, err := entries.Next()
		if err != nil {
			return nil, err
		}
		if e == nil || e.Tag == dwarf.TagCompileUnit {
			return nil, io.ErrUnexpectedEOF
		}
		if e.Tag == 0 {
			scopes = scopes[:len(scopes)-1]
			if len(scopes) > 0 {
				continue
			}
			if root == nil {
				return nil, ErrNoInlineInfo
			}
			return root, nil
		}
		current := scopes[len(scopes)-1]
		if current.active {
			switch e.Tag {
			case dwarf.TagClassType, dwarf.TagStructType, dwarf.TagUnionType, dwarf.TagNamespace, dwarf.TagModule:
				// A concrete method can be nested inside a type.
			case dwarf.TagSubprogram, dwarf.TagInlinedSubroutine, dwarf.TagLexDwarfBlock:
				ranges, err := r.data.Ranges(e)
				if err != nil {
					return nil, err
				}
				remainingRanges -= len(ranges)
				if remainingRanges < 0 {
					return nil, errors.New("DWARF range pair budget exceeded")
				}
				if e.Tag == dwarf.TagInlinedSubroutine {
					if current.parent == nil {
						return nil, errors.New("DWARF inline frame outside function")
					}
					// Delve stops at the first range starting after the PC.
					if len(ranges) > 1 {
						slices.SortFunc(ranges, func(a, b [2]uint64) int { return cmp.Compare(a[0], b[0]) })
					}
					node := &godwarf.Tree{
						Entry:  e,
						Offset: e.Offset,
						Tag:    e.Tag,
						Ranges: ranges,
					}
					current.parent.Children = append(current.parent.Children, node)
					current.parent = node
					current.active = !e.Children || node.ContainsPC(pc)
					break
				}
				current.active = e.Tag == dwarf.TagLexDwarfBlock && len(ranges) == 0 && e.Val(dwarf.AttrRanges) == nil
				for _, span := range ranges {
					if span[0] <= pc && pc < span[1] {
						current.active = true
						break
					}
				}
				if current.active && e.Tag == dwarf.TagSubprogram {
					if root != nil {
						return nil, errors.New("ambiguous overlapping DWARF function paths")
					}
					root = &godwarf.Tree{
						Entry:  e,
						Offset: e.Offset,
						Tag:    e.Tag,
					}
					current.parent = root
				}
			default:
				current.active = false
			}
		}
		if !e.Children {
			continue
		}
		if sibling, ok := e.Val(dwarf.AttrSibling).(dwarf.Offset); !current.active && ok && sibling > e.Offset {
			entries.Seek(sibling)
			continue
		}
		if len(scopes) > maxTreeDepth {
			return nil, errors.New("DWARF tree depth exceeded")
		}
		scopes = append(scopes, current)
	}
	return nil, errors.New("DWARF entry limit exceeded")
}

// Only the selected entries need inherited fields. Earlier fields take
// precedence in Entry.Val. Bound reference chains even if an origin cycles.
func inheritFunctionAttrs(refs *dwarf.Reader, entry *dwarf.Entry) error {
	e := entry
	for hops := 0; ; hops++ {
		ref := e.Val(dwarf.AttrAbstractOrigin)
		if ref == nil {
			ref = e.Val(dwarf.AttrSpecification)
		}
		if ref == nil {
			return nil
		}
		off, ok := ref.(dwarf.Offset)
		if !ok {
			return errors.New("invalid DWARF name reference form")
		}
		if hops >= maxNameReferences {
			return errors.New("DWARF name reference budget exceeded")
		}
		refs.Seek(off)
		target, err := refs.Next()
		if err != nil {
			return err
		}
		if target == nil || target.Tag != dwarf.TagSubprogram && target.Tag != dwarf.TagInlinedSubroutine {
			return errors.New("DWARF name reference targets a non-function")
		}
		for _, field := range target.Field {
			switch field.Attr {
			case dwarf.AttrName, dwarf.AttrLinkageName, attrMIPSLinkageName, dwarf.AttrCallFile, dwarf.AttrCallLine:
				if entry.AttrField(field.Attr) == nil {
					entry.Field = append(entry.Field, field)
				}
			}
		}
		e = target
	}
}
