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

	"github.com/ccfos/huatuo/internal/symbol/addr2line/dwarf"
)

type kernelSymbolizer struct {
	session       *lineSession
	lines         *cachedLineResolver
	runtimeText   KsymbolRange
	linkTextStart uint64
}

var errKernelSymbolNotFound = errors.New("kernel symbol not found")

func (k *kernelSymbolizer) Symbolize(pid uint32, pcs []uint64) ([]ResolvedFrame, error) {
	if pid != 0 {
		return nil, errors.New("symbol: a kernel stack requires PID marker zero")
	}
	pcs, err := stackPrefix(pcs)
	if err != nil || len(pcs) == 0 {
		return nil, err
	}
	table, loadErr := ensureKsymsLoaded(true)
	lines := k.lines
	frames := make([]ResolvedFrame, len(pcs))
	for i, pc := range pcs {
		f := &frames[i]
		target := "kernel"
		if loadErr != nil {
			f.SymbolErr = loadErr
		} else if sym := table.floorSym(pc); sym != nil && sym.Addr != 0 {
			f.Symbol = sym
			f.Offset = pc - sym.Addr
			target = sym.Module
		} else {
			f.SymbolErr = errKernelSymbolNotFound
		}

		if !k.session.mode.KernelLinesEnabled() {
			f.LineErr = ErrLinesDisabled
			continue
		}
		// A cached kallsyms name cannot establish which module owned this PC at sampling time.
		f.LineErr = ErrSampleIdentityUnavailable
		if f.Symbol != nil && f.Symbol.Module == "[kernel]" {
			target = "vmlinux"
			if lines == nil {
				lines = k.openKernelLines(table)
				if !lines.retryOpen() {
					k.lines = lines
				}
			}
			if lines.initErr != nil {
				f.LineErr = lines.initErr
			} else if pc >= k.runtimeText.Start && pc < k.runtimeText.End {
				queryPC := k.linkTextStart + (pc - k.runtimeText.Start)
				f.LineInfo, f.LineErr = lines.resolve(queryPC)
			}
		}
		k.session.report(0, target, pc, f, nil)
	}
	return frames, nil
}

// The x86-64 kernel linker script places _text and _stext at the start of
// .text. Require the runtime span to match before using the section address.
func (k *kernelSymbolizer) initKernelTextMapping(r *dwarf.Reader, table symbols) error {
	linkTextStart, size, err := r.KernelText()
	if err != nil {
		return err
	}
	// Both start symbols precede _etext in the address-sorted table.
	var text, start, end *symbol
	for _, sym := range table {
		if sym.Module != "[kernel]" {
			continue
		}
		if sym.Name == "_etext" {
			end = sym
			break
		}
		if text == nil && sym.Name == "_text" {
			text = sym
		}
		if start == nil && sym.Name == "_stext" {
			start = sym
		}
	}
	if text == nil || start == nil || end == nil {
		return errors.New("runtime main kernel requires _text, _stext and _etext in kallsyms")
	}
	if text.Addr == 0 || text.Addr != start.Addr || end.Addr <= start.Addr || end.Addr-start.Addr != size {
		return fmt.Errorf("runtime _text %#x, _stext %#x and _etext %#x incompatible with vmlinux .text size %#x",
			text.Addr, start.Addr, end.Addr, size)
	}
	k.runtimeText = KsymbolRange{Start: start.Addr, End: end.Addr}
	k.linkTextStart = linkTextStart
	return nil
}

// Publish a queryable reader only after the verified file and its runtime
// layout have both been prepared. Retain the reader if releasing it failed.
func (k *kernelSymbolizer) openKernelLines(table symbols) *cachedLineResolver {
	return k.session.open("vmlinux", func() (LineResolver, error) {
		fd, err := openKernelDebugFile()
		if err != nil {
			return nil, err
		}
		reader, openErr := dwarf.Open(fd, &k.session.mappings, k.session.mode == LinesWithInline)
		err = errors.Join(openErr, fd.Close())
		if reader == nil {
			return nil, err
		}
		if openErr != nil {
			return reader, err
		}
		if err == nil {
			err = k.initKernelTextMapping(reader, table)
		}
		if err == nil {
			return reader, nil
		}
		if closeErr := reader.Close(); closeErr != nil {
			return reader, errors.Join(err, closeErr)
		}
		return nil, err
	})
}

func (k *kernelSymbolizer) Close() error {
	return k.lines.close()
}
