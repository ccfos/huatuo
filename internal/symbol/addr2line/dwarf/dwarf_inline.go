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

package dwarf

import (
	"debug/dwarf"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
)

const attrMIPSLinkageName dwarf.Attr = 0x2007

const (
	maxQueryDIEs    = 131072
	maxTreeDepth    = 128
	maxQueryRanges  = 65536
	maxInlineFrames = 64
	maxQueryRefs    = 32
)

// Every candidate CU for the same PC draws from one budget. Cached line
// tables are charged the same path and instruction costs as new ones.
type queryBudget struct {
	dies, ranges, refs, frames int
	pathBytes, instructions    int
}

// One query shares the CU's encoded views and relative offsets across its
// root, line program, lexical walk and name references.
type compileUnit struct {
	reader               *Reader
	offset               uint64
	info, str, abbrev    []byte
	addrSize, offsetSize int
	version              uint8
	codes                map[uint64]*abbreviation
	body                 int
}

type fieldValue struct {
	form uint64
	n    uint64
}

func (f fieldValue) sectionOffset() bool {
	return f.form == formSecOffset || f.form == formData4 || f.form == formData8
}

func (f fieldValue) constant() bool {
	switch f.form {
	case formData2, formData4, formData8, formData1, formSdata, formUdata:
		return f.form != formSdata || int64(f.n) >= 0
	default:
		return false
	}
}

type codeDIE struct {
	code                             *abbreviation
	offset                           uint32
	name, linkage, compDir           []byte
	stmt, entry, low, high, ranges   fieldValue
	origin, spec, callFile, callLine fieldValue
}

func (d *codeDIE) isFunction() bool {
	return d.code != nil && (d.code.tag == dwarf.TagSubprogram || d.code.tag == dwarf.TagInlinedSubroutine)
}

// readDIE advances even over attributes that do not participate in symbolization.
// Strings remain views of the CU until the selected logical frames are copied.
func (u *compileUnit) readDIE(c *inputCursor, b *queryBudget, d *codeDIE) error {
	if b.dies >= maxQueryDIEs {
		return errors.New("DWARF DIE budget exceeded")
	}
	b.dies++
	*d = codeDIE{offset: uint32(len(u.info) - len(c.data))}
	id := c.uleb()
	if id == 0 || c.err != nil {
		return c.err
	}
	d.code = u.codes[id]
	if d.code == nil {
		return fmt.Errorf("unknown DWARF abbreviation %d", id)
	}
	function := d.isFunction()
	for _, f := range d.code.fields {
		form := f.form
		if form == formIndirect {
			form = c.uleb()
		}
		needString := (d.code.tag == dwarf.TagCompileUnit && f.attr == dwarf.AttrCompDir) ||
			(function && (f.attr == dwarf.AttrName || f.attr == dwarf.AttrLinkageName || f.attr == attrMIPSLinkageName))
		if needString && form != formString && form != formStrp {
			return fmt.Errorf("DIE %#x attribute %s is not a string", d.offset, f.attr)
		}
		n, txt := u.readForm(c, form, needString)
		if c.err != nil {
			return fmt.Errorf("DIE %#x attribute %s: %w", d.offset, f.attr, c.err)
		}
		value := fieldValue{form, n}
		switch f.attr {
		case dwarf.AttrName:
			d.name = txt
		case dwarf.AttrLinkageName, attrMIPSLinkageName:
			d.linkage = txt
		case dwarf.AttrCompDir:
			d.compDir = txt
		case dwarf.AttrStmtList:
			d.stmt = value
		case dwarf.AttrEntrypc:
			d.entry = value
		case dwarf.AttrLowpc:
			d.low = value
		case dwarf.AttrHighpc:
			d.high = value
		case dwarf.AttrRanges:
			d.ranges = value
		case dwarf.AttrAbstractOrigin:
			d.origin = value
		case dwarf.AttrSpecification:
			d.spec = value
		case dwarf.AttrCallFile:
			d.callFile = value
		case dwarf.AttrCallLine:
			d.callLine = value
		}
	}
	return nil
}

func (u *compileUnit) covers(d *codeDIE, pc, base uint64, b *queryBudget) (bool, error) {
	addressMax := uint64(math.MaxUint64)
	if u.addrSize == 4 {
		addressMax = math.MaxUint32
	}
	if d.ranges.form == 0 {
		if d.low.form == 0 && d.high.form == 0 {
			return d.code.tag == dwarf.TagLexDwarfBlock, nil
		}
		if d.low.form != formAddr {
			return false, errors.New("invalid or missing DW_AT_low_pc address")
		}
		high := d.high.n
		if d.high.form != formAddr {
			if u.version < 4 || !d.high.constant() || high > addressMax-d.low.n {
				return false, errors.New("invalid DW_AT_high_pc")
			}
			high += d.low.n
		}
		if high < d.low.n {
			return false, errors.New("reversed DWARF address range")
		}
		return d.low.n <= pc && pc < high, nil
	}
	if !d.ranges.sectionOffset() {
		return false, errors.New("invalid DW_AT_ranges section offset")
	}
	ranges, err := u.reader.readSection(".debug_ranges")
	if err != nil {
		return false, err
	}
	if d.ranges.n >= uint64(len(ranges)) {
		return false, errors.New("range list offset outside .debug_ranges")
	}
	c := inputCursor{data: ranges[d.ranges.n:]}
	hit := false
	for {
		if b.ranges >= maxQueryRanges {
			return false, errors.New("DWARF range pair budget exceeded")
		}
		b.ranges++
		low, high := c.fixed(u.addrSize), c.fixed(u.addrSize)
		if c.err != nil {
			return false, fmt.Errorf("unterminated DWARF range list: %w", c.err)
		}
		if low == 0 && high == 0 {
			return hit, nil
		}
		if low == addressMax {
			base = high
			continue
		}
		if high < low || high > addressMax-base {
			return false, errors.New("invalid or overflowing DWARF range list entry")
		}
		if base+low <= pc && pc < base+high {
			hit = true
		}
	}
}

type inlineScope struct {
	active bool
	frames int
}

// walk visits each encoded DIE in tree order. Only active ancestors and the selected
// chain are kept, plus sorted DIE starts for validating later name references.
func (u *compileUnit) walk(c inputCursor, root *codeDIE, pc uint64, b *queryBudget) ([]codeDIE, []uint32, error) {
	base := root.low.n
	if root.entry.form != 0 {
		if root.entry.form != formAddr {
			return nil, nil, errors.New("invalid CU entry PC")
		}
		base = root.entry.n
	}
	if root.low.form != 0 && root.low.form != formAddr {
		return nil, nil, errors.New("invalid CU low PC")
	}
	var scopes []inlineScope
	if root.code.children {
		scopes = append(scopes, inlineScope{active: true})
	}
	starts := []uint32{root.offset}
	var selected []codeDIE
	for len(c.data) > 0 {
		var d codeDIE
		err := u.readDIE(&c, b, &d)
		if err != nil {
			return nil, nil, err
		}
		if d.code == nil {
			if len(scopes) != 0 {
				scopes = scopes[:len(scopes)-1]
			}
			continue
		}
		if len(scopes) == 0 {
			return nil, nil, errors.New("unexpected DIE after CU root")
		}
		starts = append(starts, d.offset)
		scope := scopes[len(scopes)-1]
		isFrame := d.isFunction()
		if scope.active && (isFrame || d.code.tag == dwarf.TagLexDwarfBlock) {
			scope.active, err = u.covers(&d, pc, base, b)
			if err != nil {
				return nil, nil, err
			}
		}
		if scope.active && isFrame {
			switch {
			case d.code.tag == dwarf.TagInlinedSubroutine && scope.frames == 0:
				return nil, nil, errors.New("inlined DIE lacks matching enclosing function")
			case d.code.tag == dwarf.TagSubprogram && scope.frames != 0:
				return nil, nil, errors.New("overlapping nested physical functions")
			case b.frames >= maxInlineFrames:
				return nil, nil, errors.New("inline frame budget exceeded")
			case scope.frames != len(selected):
				// Preorder visits the parent first. Any later match must extend
				// that chain, never branch into another sibling.
				return nil, nil, errors.New("ambiguous overlapping DWARF function paths")
			}
			b.frames++
			selected = append(selected, d)
			scope.frames++
		}
		if d.code.children {
			if len(scopes) >= maxTreeDepth {
				return nil, nil, errors.New("DWARF lexical depth budget exceeded")
			}
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) != 0 {
		return nil, nil, errors.New("unterminated DWARF child list")
	}
	if len(selected) == 0 {
		return nil, nil, addr2line.ErrNoInlineInfo
	}
	return selected, starts, nil
}

func (u *compileUnit) referenceOffset(ref fieldValue) (uint32, error) {
	offset := ref.n
	switch ref.form {
	case formRefAddr: // DW_FORM_ref_addr is relative to .debug_info.
		if offset < u.offset || offset-u.offset >= uint64(len(u.info)) {
			return 0, errors.New("cross-CU DWARF name reference")
		}
		return uint32(offset - u.offset), nil
	case formRef1, formRef2, formRef4, formRef8, formRefUdata: // CU-relative reference
		if offset >= uint64(len(u.info)) {
			return 0, errors.New("DWARF name reference outside CU")
		}
		return uint32(offset), nil
	default:
		return 0, errors.New("invalid DWARF name reference form")
	}
}

func (u *compileUnit) name(d *codeDIE, starts, path []uint32, b *queryBudget) (string, error) {
	if len(d.name) != 0 {
		return string(d.name), nil
	}
	if len(d.linkage) != 0 {
		return string(d.linkage), nil
	}
	for _, ref := range [...]fieldValue{d.origin, d.spec} {
		if ref.form == 0 {
			continue
		}
		if b.refs >= maxQueryRefs {
			return "", errors.New("DWARF name reference budget exceeded")
		}
		b.refs++
		offset, err := u.referenceOffset(ref)
		if err != nil {
			return "", err
		}
		if _, ok := slices.BinarySearch(starts, offset); !ok {
			return "", errors.New("DWARF name reference does not identify a DIE")
		}
		if offset == d.offset || slices.Contains(path, offset) {
			return "", errors.New("cyclic DWARF name reference")
		}
		c := inputCursor{data: u.info[offset:]}
		var target codeDIE
		if err := u.readDIE(&c, b, &target); err != nil {
			return "", err
		}
		if !target.isFunction() {
			return "", errors.New("DWARF name reference targets a non-function")
		}
		value, err := u.name(&target, starts, append(path, d.offset), b)
		if err != nil || value != "" {
			return value, err
		}
	}
	return "", nil
}

func (u *compileUnit) inlineFrames(c inputCursor, root *codeDIE, pc uint64, location types.ProfileFrame, files *lineFiles, b *queryBudget) ([]types.ProfileFrame, error) {
	chain, starts, err := u.walk(c, root, pc, b)
	if err != nil {
		return nil, err
	}
	var path [maxQueryRefs]uint32
	frames := make([]types.ProfileFrame, len(chain))
	frames[0] = location
	for i := range frames {
		d := &chain[len(chain)-1-i]
		frames[i].Name, err = u.name(d, starts, path[:0], b)
		if err != nil {
			return nil, err
		}
		if i+1 == len(frames) {
			break
		}
		caller := &frames[i+1]
		if d.callFile.form != 0 && d.callFile.n != 0 {
			if !d.callFile.constant() {
				return nil, errors.New("invalid DW_AT_call_file")
			}
			if files != nil {
				caller.File = files.name(d.callFile.n)
				if caller.File == "" {
					return nil, errors.New("DW_AT_call_file outside line file table")
				}
			}
		}
		if d.callLine.form != 0 && (!d.callLine.constant() || d.callLine.n > math.MaxInt64) {
			return nil, errors.New("invalid DW_AT_call_line")
		}
		caller.Line = int64(d.callLine.n)
	}
	return frames, nil
}
