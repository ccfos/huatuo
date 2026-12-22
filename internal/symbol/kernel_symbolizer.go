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
	"debug/elf"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/internal/symbol/addr2line/dwarf"
)

type kernelSymbolizer struct {
	lineState     *lineResolverState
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

		if !k.lineState.mode.KernelLinesEnabled() {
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
		k.lineState.report(0, target, pc, f, nil)
	}
	return frames, nil
}

// The x86-64 kernel linker script places _text and _stext at the start of .text.
func kernelTextRange(table symbols) (KsymbolRange, error) {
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
		return KsymbolRange{}, errors.New("runtime main kernel requires _text, _stext and _etext in kallsyms")
	}
	if text.Addr == 0 || text.Addr != start.Addr || end.Addr <= start.Addr {
		return KsymbolRange{}, fmt.Errorf("invalid runtime _text %#x, _stext %#x and _etext %#x", text.Addr, start.Addr, end.Addr)
	}

	return KsymbolRange{
		Start: start.Addr,
		End:   end.Addr,
	}, nil
}

func (k *kernelSymbolizer) openKernelLines(table symbols) *cachedLineResolver {
	return k.lineState.open("vmlinux", func() (LineResolver, error) {
		id, paths, err := addr2line.KernelDebugCandidates()
		if err != nil {
			return nil, err
		}

		return k.selectKernelLines(table, id, paths)
	})
}

func (k *kernelSymbolizer) initKernelTextMapping(reader *dwarf.Reader, runtimeText KsymbolRange) error {
	start, size, err := reader.KernelText()
	if err != nil {
		return err
	}
	if size != runtimeText.End-runtimeText.Start {
		return fmt.Errorf("vmlinux .text size %#x differs from runtime span %#x", size, runtimeText.End-runtimeText.Start)
	}

	k.runtimeText = runtimeText
	k.linkTextStart = start
	return nil
}

// A stripped image can share the running build ID with a usable vmlinux.
// Try the next candidate only after releasing the previous reader.
func (k *kernelSymbolizer) selectKernelLines(table symbols, id []byte, paths []string) (LineResolver, error) {
	runtimeText, err := kernelTextRange(table)
	if err != nil {
		return nil, err
	}

	var failures []error
	for _, path := range paths {
		fd, err := addr2line.OpenMatchingDebugFile(path, id, elf.ET_NONE)
		if err != nil {
			failures = append(failures, err)
			continue
		}

		reader, openErr := dwarf.Open(fd, &k.lineState.mappings, k.lineState.mode == LinesWithInline)
		closeErr := fd.Close()
		err = errors.Join(openErr, closeErr)
		if err == nil {
			err = k.initKernelTextMapping(reader, runtimeText)
		}
		if err == nil {
			return reader, nil
		}

		failures = append(failures, fmt.Errorf("prepare vmlinux %q: %w", path, err))
		if reader != nil {
			// Open returns a reader with an error only when cleanup is pending.
			if openErr != nil {
				return reader, errors.Join(failures...)
			}
			if err := reader.Close(); err != nil {
				failures = append(failures, fmt.Errorf("close vmlinux %q: %w", path, err))
				return reader, errors.Join(failures...)
			}
		}
		if closeErr != nil {
			break
		}
	}

	return nil, fmt.Errorf("find usable vmlinux with running build ID %x: %w", id, errors.Join(failures...))
}

func (k *kernelSymbolizer) Close() error {
	return k.lines.close()
}
