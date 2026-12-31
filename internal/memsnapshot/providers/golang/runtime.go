// Copyright 2022-2025 The Parca Authors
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
//
// This file contains work derived from github.com/parca-dev/oomprof.
// It was modified by The HuaTuo Authors for integration with HuaTuo.

package golang

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/symbol"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

var errUnsupportedRuntime = errors.New("Go runtime is unsupported")

var errMBucketsSymbolNotFound = errors.New("runtime.mbuckets symbol not found")

type runtimeInfo struct {
	version        string
	mbucketsHead   uint64
	memProfileRate int64 // Negative means unavailable; zero means disabled.
	loadBias       uint64
	layout         runtimeLayout
	symtab         *symbol.GoSymtab
	pcln           *addr2line.GoPCLN // Reuse stripped runtime lookups for allocation stacks.
}

func (r *runtimeInfo) readMemProfileRate(pid int, address uint64) int64 {
	memory := processMemory{pid: pid}
	var raw [8]byte
	if err := memory.readInto(address, raw[:]); err != nil {
		return -1
	}
	rate := int64(r.layout.byteOrder.Uint64(raw[:]))
	if rate < 0 {
		return -1
	}
	return rate
}

func newRuntimeInfo(ctx context.Context, pid int, elfFile *elf.File, goVersion string) (*runtimeInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	layout, err := newRuntimeLayout(goVersion, elfFile.Class, elfFile.ByteOrder)
	if err != nil {
		return nil, err
	}

	runtimeSymbols, symbolErr := lookupRuntimeSymbols(ctx, elfFile)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var pcln *addr2line.GoPCLN
	var pclnErr error
	if !runtimeSymbols.hasMBuckets || !runtimeSymbols.hasMemProfileRate {
		if elfFile.Machine != elf.EM_X86_64 {
			pclnErr = fmt.Errorf("stripped %s binaries are unsupported", elfFile.Machine)
		} else {
			anchors := append([]string{flushAnchor}, rateAnchors...)
			pcln, pclnErr = symbol.ReadGoPCLN(ctx, elfFile, runtimeSymbols.symtab, anchors...)
		}
	}
	mbucketsSym := runtimeSymbols.mbuckets
	if !runtimeSymbols.hasMBuckets {
		if pclnErr != nil {
			err = fmt.Errorf("%w: %w", errMBucketsSymbolNotFound, pclnErr)
		} else {
			mbucketsSym, err = lookupStrippedMBuckets(elfFile, pcln)
		}
		if err != nil {
			return nil, errors.Join(symbolErr, err)
		}
	}
	rateSym := runtimeSymbols.memProfileRate
	var rateError error
	if !runtimeSymbols.hasMemProfileRate {
		rateError = pclnErr
		if pclnErr == nil {
			rateSym, rateError = lookupStrippedRate(elfFile, pcln)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info := &runtimeInfo{
		version:        goVersion,
		memProfileRate: -1,
		layout:         layout,
		pcln:           pcln,
	}
	if pcln == nil {
		info.symtab = runtimeSymbols.symtab
	}

	loadBias, err := resolveExecutableLoadBias(ctx, pid, elfFile)
	if err != nil {
		return nil, err
	}
	info.loadBias = loadBias
	if rateError == nil && rateSym != 0 && rateSym <= ^uint64(0)-loadBias {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info.memProfileRate = info.readMemProfileRate(pid, rateSym+loadBias)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if info.memProfileRate != 0 {
		if mbucketsSym > ^uint64(0)-loadBias {
			return nil, errors.New("runtime.mbuckets address overflows PIE load bias")
		}
		memory := processMemory{pid: pid}
		var raw [8]byte
		readErr := memory.readInto(mbucketsSym+loadBias, raw[:])
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if readErr != nil {
			return nil, fmt.Errorf("read runtime.mbuckets head: %w", readErr)
		}
		info.mbucketsHead = info.layout.byteOrder.Uint64(raw[:])
	}
	return info, nil
}

type runtimeSymbolAddresses struct {
	symtab            *symbol.GoSymtab
	mbuckets          uint64
	memProfileRate    uint64
	hasMBuckets       bool
	hasMemProfileRate bool
}

func lookupRuntimeSymbols(ctx context.Context, file *elf.File) (runtimeSymbolAddresses, error) {
	var failures []error
	addresses := runtimeSymbolAddresses{}
	collect := func(symbols []elf.Symbol) {
		for i := range symbols {
			sym := &symbols[i]
			switch sym.Name {
			case "runtime.mbuckets":
				if !addresses.hasMBuckets {
					addresses.mbuckets = sym.Value
					addresses.hasMBuckets = true
				}
			case "runtime.MemProfileRate":
				if !addresses.hasMemProfileRate {
					addresses.memProfileRate = sym.Value
					addresses.hasMemProfileRate = true
				}
			}
			if addresses.hasMBuckets && addresses.hasMemProfileRate {
				return
			}
		}
	}
	wanted := func(name string) bool {
		return name == "runtime.mbuckets" || name == "runtime.MemProfileRate"
	}
	for _, typ := range []elf.SectionType{elf.SHT_SYMTAB, elf.SHT_DYNSYM} {
		var symbols []elf.Symbol
		var err error
		if typ == elf.SHT_SYMTAB {
			addresses.symtab = symbol.ReadGoSymtab(ctx, file, wanted)
			symbols, err = addresses.symtab.Symbols, addresses.symtab.Err
		} else {
			symbols, err = symbol.ReadELFSymbols(ctx, file, typ, symbol.MaxGoNameToAddrBytes, wanted)
		}
		if err == nil {
			collect(symbols)
		} else if !errors.Is(err, elf.ErrNoSymbols) {
			if ctx.Err() != nil {
				return addresses, ctx.Err()
			}
			failures = append(failures, fmt.Errorf("read %s runtime symbols: %w", typ, err))
		}
		if addresses.hasMBuckets && addresses.hasMemProfileRate {
			break
		}
	}
	return addresses, errors.Join(failures...)
}
