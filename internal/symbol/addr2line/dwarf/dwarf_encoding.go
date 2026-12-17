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
	"bytes"
	"debug/dwarf"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	delvedwarf "github.com/go-delve/delve/pkg/dwarf"
)

// The standard reader converts strings and expands the abbreviation table eagerly.
// Inspect the encoded counts and lengths before passing a CU to debug/dwarf.
type inputCursor struct {
	data []byte
	err  error
}

func (c *inputCursor) take(n uint64) []byte {
	if c.err != nil {
		return nil
	}
	if n > uint64(len(c.data)) {
		c.err = errors.New("truncated DWARF field")
		return nil
	}
	b := c.data[:n]
	c.data = c.data[n:]
	return b
}

func (c *inputCursor) fixed(width int) uint64 {
	b := c.take(uint64(width))
	if c.err != nil {
		return 0
	}
	switch width {
	case 1:
		return uint64(b[0])
	case 2:
		return uint64(binary.LittleEndian.Uint16(b))
	case 4:
		return uint64(binary.LittleEndian.Uint32(b))
	case 8:
		return binary.LittleEndian.Uint64(b)
	default:
		c.err = fmt.Errorf("invalid DWARF integer width %d", width)
		return 0
	}
}

func (c *inputCursor) uleb() uint64 {
	if c.err != nil {
		return 0
	}
	// Most abbreviation codes and line operands occupy one byte.
	if len(c.data) != 0 && c.data[0] < 0x80 {
		v := c.data[0]
		c.data = c.data[1:]
		return uint64(v)
	}
	v, n := binary.Uvarint(c.data)
	if n <= 0 {
		c.err = errors.New("invalid DWARF ULEB128")
		return 0
	}
	c.data = c.data[n:]
	return v
}

// Signed DWARF integers use sign extension, unlike Go's zig-zag Varint.
func (c *inputCursor) sleb() int64 {
	var bits uint64
	for shift := uint(0); shift < 64 && c.err == nil; shift += 7 {
		if len(c.data) == 0 {
			c.err = errors.New("truncated DWARF field")
			return 0
		}
		octet := uint64(c.data[0])
		c.data = c.data[1:]
		if shift == 63 && octet != 0 && octet != 0x7f {
			c.err = errors.New("DWARF SLEB128 overflow")
			return 0
		}
		bits |= (octet & 0x7f) << shift
		if octet&0x80 == 0 {
			if octet&0x40 != 0 && shift+7 < 64 {
				bits |= math.MaxUint64 << (shift + 7)
			}
			return int64(bits)
		}
	}
	return 0
}

func (c *inputCursor) cstring() []byte {
	if c.err != nil {
		return nil
	}
	i := bytes.IndexByte(c.data[:min(len(c.data), maxSourcePathSize+1)], 0)
	if i < 0 {
		c.err = fmt.Errorf("DWARF string exceeds %d bytes or lacks terminator", maxSourcePathSize)
		return nil
	}
	return c.take(uint64(i + 1))[:i]
}

// DWARF attribute encodings (DWARF 4, section 7.5.4).
const (
	formAddr          = 0x01
	formBlock2        = 0x03
	formBlock4        = 0x04
	formData2         = 0x05
	formData4         = 0x06
	formData8         = 0x07
	formString        = 0x08
	formBlock         = 0x09
	formBlock1        = 0x0a
	formData1         = 0x0b
	formFlag          = 0x0c
	formSdata         = 0x0d
	formStrp          = 0x0e
	formUdata         = 0x0f
	formRefAddr       = 0x10
	formRef1          = 0x11
	formRef2          = 0x12
	formRef4          = 0x13
	formRef8          = 0x14
	formRefUdata      = 0x15
	formIndirect      = 0x16
	formSecOffset     = 0x17
	formExprloc       = 0x18
	formFlagPresent   = 0x19
	formRefSig8       = 0x20
	formImplicitConst = 0x21
)

type encodedField struct {
	attr dwarf.Attr
	form uint64
}

// DWARF 2–4 compilation units, line tables and address-range sets all start
// with an initial length and a version. Both views borrow bytes from the mapping.
type dwarfUnit struct {
	data       []byte
	fields     inputCursor // immediately after the version
	offsetSize int
	version    uint8
}

func dwarfUnitAt(section []byte, offset, limit uint64) (dwarfUnit, error) {
	if offset >= uint64(len(section)) {
		return dwarfUnit{}, fmt.Errorf("DWARF unit offset %#x exceeds section size %#x", offset, len(section))
	}
	data := section[offset:]
	length, wide, version, order := delvedwarf.ReadDwarfLengthVersion(data)
	if order != binary.LittleEndian || version < 2 || version > 4 {
		return dwarfUnit{}, fmt.Errorf("invalid or unsupported DWARF unit header at %#x (version %d)", offset, version)
	}
	prefix, width := 4, 4
	if wide {
		prefix, width = 12, 8
	}
	// Delve only returns a valid version after reading the entire prefix.
	if length < 2 || length > uint64(len(data)-prefix) {
		return dwarfUnit{}, fmt.Errorf("invalid DWARF unit length %#x at %#x (remaining section size %#x)", length, offset, len(data))
	}
	end := prefix + int(length)
	if uint64(end) > limit {
		return dwarfUnit{}, fmt.Errorf("DWARF unit size %#x at %#x exceeds limit %#x", end, offset, limit)
	}
	data = data[:end:end]
	return dwarfUnit{data: data, fields: inputCursor{data: data[prefix+2:]}, offsetSize: width, version: version}, nil
}

// The raw forms distinguish section-absolute references from CU-relative ones.
type abbreviation struct {
	tag      dwarf.Tag
	children bool
	fields   []encodedField
}

func readAbbreviations(table []byte) (map[uint64]*abbreviation, error) {
	const maxCodes = 4096
	const maxFields = 32768
	const maxFieldsPerCode = 128
	c := inputCursor{data: table}
	codes := make(map[uint64]*abbreviation)
	// Group the small attribute lists in shared storage. Cap each view
	// at its last field so no abbreviation can overwrite the next one.
	fields := make([]encodedField, 0, min(len(table)/2, 256))
	for c.err == nil {
		id := c.uleb()
		if id == 0 {
			break
		}
		if id > math.MaxUint32 || codes[id] != nil || len(codes) >= maxCodes {
			return nil, fmt.Errorf("invalid, duplicate or excessive DWARF abbreviation code %d", id)
		}
		tag, children := c.uleb(), c.fixed(1)
		if tag == 0 || tag > math.MaxUint32 || children > 1 {
			return nil, fmt.Errorf("invalid tag/children on DWARF abbreviation %d", id)
		}
		start := len(fields)
		for c.err == nil {
			attr, form := c.uleb(), c.uleb()
			if attr == 0 && form == 0 {
				break
			}
			if attr == 0 || attr > math.MaxUint32 || form == 0 || len(fields)-start >= maxFieldsPerCode || len(fields) >= maxFields {
				return nil, fmt.Errorf("invalid or excessive fields in DWARF abbreviation %d", id)
			}
			if form == formImplicitConst {
				return nil, errors.New("DW_FORM_implicit_const in DWARF 2–4 abbreviation table")
			}
			fields = append(fields, encodedField{dwarf.Attr(attr), form})
		}
		codes[id] = &abbreviation{tag: dwarf.Tag(tag), children: children != 0, fields: fields[start:len(fields):len(fields)]}
	}
	return codes, c.err
}

// readForm consumes one DWARF 2–4 encoded attribute. Indirection is shallow
// in the specification; rejecting nested indirection bounds malformed input.
func (u *compileUnit) readForm(c *inputCursor, form uint64, needString bool) (number uint64, text []byte) {
	switch form {
	case formAddr:
		number = c.fixed(u.addrSize)
	case formData1, formFlag, formRef1:
		number = c.fixed(1)
	case formData2, formRef2:
		number = c.fixed(2)
	case formData4, formRef4:
		number = c.fixed(4)
	case formData8, formRef8, formRefSig8:
		number = c.fixed(8)
	case formUdata, formRefUdata:
		number = c.uleb()
	case formSdata:
		number = uint64(c.sleb())
	case formBlock1:
		c.take(c.fixed(1))
	case formBlock2:
		c.take(c.fixed(2))
	case formBlock4:
		c.take(c.fixed(4))
	case formBlock, formExprloc:
		c.take(c.uleb())
	case formString:
		text = c.cstring()
	case formStrp:
		number = c.fixed(u.offsetSize)
		if number >= uint64(len(u.str)) {
			c.err = fmt.Errorf("DWARF string offset %#x exceeds section", number)
		} else if needString {
			value := inputCursor{data: u.str[number:]}
			text = value.cstring()
			if value.err != nil {
				c.err = value.err
			}
		}
	case formRefAddr, formSecOffset:
		width := u.offsetSize
		if form == formRefAddr && u.version == 2 {
			width = u.addrSize
		}
		number = c.fixed(width)
	case formFlagPresent:
		number = 1
	default:
		c.err = fmt.Errorf("unsupported DWARF attribute form %#x", form)
	}
	return number, text
}
