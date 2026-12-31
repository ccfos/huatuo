// Copyright 2025, 2026 The HuaTuo Authors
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
	"bufio"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
)

const ksymMax = 300000

const ksymStackRetryInterval = time.Second

type ksymLoadFailure struct {
	err     error
	retryAt time.Time
}

var (
	ksymLoadMu      sync.Mutex
	ksymTable       atomic.Pointer[symbols]
	ksymLastFailure atomic.Pointer[ksymLoadFailure]
	ksymUnknown     = &symbol{Name: "[unknown]"}
)

// KsymbolRange contains an address and the available kernel symbol range end.
type KsymbolRange struct {
	Start uint64
	End   uint64
}

// KsymbolLookupMode selects the requested kernel symbol information.
type KsymbolLookupMode uint8

const (
	// KsymbolLookupDefault preserves ordinary address lookup behavior.
	KsymbolLookupDefault KsymbolLookupMode = iota
	// KsymbolLookupData reads only the requested data symbol addresses.
	KsymbolLookupData
	// KsymbolLookupRange additionally resolves kernel symbol range ends.
	KsymbolLookupRange
)

// KsymbolSearchAddr returns addresses for the requested symbols.
// The default mode retains ordinary lookups. Data and range lookups read the
// requested symbols without adding them to the stack symbol table.
// Missing names are omitted; an unavailable range end remains zero.
func KsymbolSearchAddr(names []string, mode KsymbolLookupMode) (map[string]KsymbolRange, error) {
	result := make(map[string]KsymbolRange, len(names))
	switch mode {
	default:
		table, err := ensureKsymsLoaded(false)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			for _, s := range table {
				if s.Name == name {
					result[name] = KsymbolRange{Start: s.Addr}
					break
				}
			}
		}
	case KsymbolLookupData:
		path := procfs.Path("kallsyms")
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open %q: %w", path, err)
		}
		defer file.Close()

		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			words := strings.Fields(scanner.Text())
			name := words[2]
			if !slices.Contains(names, name) {
				continue
			}
			if _, exists := result[name]; exists {
				continue
			}
			addr, err := strconv.ParseUint(words[0], 16, 64)
			if err != nil {
				continue
			}
			result[name] = KsymbolRange{Start: addr}
		}
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("scan %q: %w", path, err)
		}
	case KsymbolLookupRange:
		path := procfs.Path("kallsyms")
		file, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open %q: %w", path, err)
		}
		defer file.Close()

		// Complete one range before scanning for the next requested name.
		for _, name := range names {
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return nil, fmt.Errorf("rewind %q: %w", path, err)
			}
			var value KsymbolRange
			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				// Kernel records have three fields, plus [module] for modules.
				words := strings.Fields(scanner.Text())
				if value.Start == 0 && words[2] != name {
					continue
				}
				addr, err := strconv.ParseUint(words[0], 16, 64)
				if err != nil {
					continue
				}
				if value.Start == 0 {
					value.Start = addr
					result[name] = value
					if len(words) > 3 {
						break
					}
				} else if len(words) == 3 && addr > value.Start {
					// Match kallsyms: the next distinct address bounds a symbol.
					value.End = addr
					result[name] = value
					break
				}
			}
			if err := scanner.Err(); err != nil {
				return nil, fmt.Errorf("scan %q: %w", path, err)
			}
		}
	}
	return result, nil
}

// Publish only a complete immutable table. Failed loads remain retryable;
// successful readers need no lock and never observe a partially sorted table.
func ensureKsymsLoaded(isBestEffort bool) (symbols, error) {
	if table := ksymTable.Load(); table != nil {
		return *table, nil
	}
	// Stack events reuse a recent failure without locking or scanning again.
	// Explicit address queries must remain immediately retryable.
	if isBestEffort {
		if failure := ksymLastFailure.Load(); failure != nil && time.Now().Before(failure.retryAt) {
			return nil, failure.err
		}
	}
	ksymLoadMu.Lock()
	defer ksymLoadMu.Unlock()
	if table := ksymTable.Load(); table != nil {
		return *table, nil
	}
	// Another loader may have failed while this stack reader waited.
	if isBestEffort {
		if failure := ksymLastFailure.Load(); failure != nil && time.Now().Before(failure.retryAt) {
			return nil, failure.err
		}
	}
	table, err := scanKallsyms(procfs.Path("kallsyms"), ksymMax)
	if err != nil {
		ksymLastFailure.Store(&ksymLoadFailure{
			err:     err,
			retryAt: time.Now().Add(ksymStackRetryInterval),
		})
		log.Warnf("symbol: failed to load kallsyms: %v", err)
		return nil, err
	}
	table = append(symbols{ksymUnknown}, table...)
	table[1:].sort()
	ksymTable.Store(&table)
	return table, nil
}

// scanKallsyms preserves file order until the caller sorts the table.
func scanKallsyms(path string, capacity int) (symbols, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", path, err)
	}
	defer f.Close()

	syms := make(symbols, 0, capacity)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if sym, ok := parseKernelSymbol(scanner.Text()); ok {
			syms = append(syms, sym)
		}
	}
	return syms, scanner.Err()
}

// parseKernelSymbol accepts T, t and R records from /proc/kallsyms.
func parseKernelSymbol(record string) (*symbol, bool) {
	words := strings.Fields(record)
	if len(words) != 3 && len(words) != 4 {
		return &symbol{}, false
	}
	if words[1] != "T" && words[1] != "t" && words[1] != "R" {
		return &symbol{}, false
	}

	addr, err := strconv.ParseUint(words[0], 16, 64)
	if err != nil {
		return &symbol{}, false
	}
	module := "[kernel]"
	if len(words) == 4 {
		module = words[3]
	}
	return &symbol{
		Addr:   addr,
		Name:   words[2],
		Module: module,
	}, true
}
