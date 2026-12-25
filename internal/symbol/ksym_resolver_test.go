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
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
)

func resetKernelSymbolFixture(t *testing.T, lines []string) {
	t.Helper()
	tmpRoot := setupTempProcRoot(t)
	procDir := filepath.Join(tmpRoot, "proc")
	mustMkdirAll(t, procDir)
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	mustWriteFile(t, filepath.Join(procDir, "kallsyms"), content)

	ksymTable.Store(nil)
	ksymLastFailure.Store(nil)
	t.Cleanup(func() {
		ksymTable.Store(nil)
		ksymLastFailure.Store(nil)
	})
}

func TestDumpKernelBackTraceStrsSmoke(t *testing.T) {
	resetKernelSymbolFixture(t, []string{"ffffffff81000000 T kernel_entry"})
	stack := []uint64{0xffffffff81000010}
	got := KsymStackStrs(stack, 1)
	want := []string{"kernel_entry/+16 [kernel]"}
	if len(got) != len(want) {
		t.Fatalf("KsymStackStrs: got %d frames, want %d", len(got), len(want))
	}
	if got[0] != want[0] {
		t.Errorf("KsymStackStrs: got %q, want %q", got[0], want[0])
	}
}

func TestDumpKernelBackTraceBytesSmoke(t *testing.T) {
	resetKernelSymbolFixture(t, []string{"ffffffff81000000 T kernel_entry"})
	stack := []uint64{0xffffffff81000010}
	got := KsymStackBytes(stack, 1)
	if len(got) != 1 {
		t.Fatalf("KsymStackBytes: got %d frames, want 1", len(got))
	}
	if string(got[0]) != "kernel_entry/+16 [kernel]" {
		t.Errorf("KsymStackBytes: got %q, want %q", string(got[0]), "kernel_entry/+16 [kernel]")
	}
}

// Ordinary lookups retain the existing path; data lookups do not expand it.
func TestKsymbolSearchAddr(t *testing.T) {
	resetKernelSymbolFixture(t, []string{
		"ffffffff81001000 T core_function",
		"ffffffff81002000 T next_function",
		"ffffffff82001000 b tfms_inited",
		"ffffffff82002000 B blkcg_root",
		"ffffffff82003000 d blk_errors",
		"ffffffff82004000 D initialized_data",
		"ffffffff82005000 r local_readonly",
		"ffffffff82006000 b tfms_inited",
		"0000000000000000 b hidden_data",
		"not-hex T invalid",
		"ffffffffc0001000 t sd_open [sd_mod]",
	})
	want := map[string]KsymbolRange{
		"core_function": {Start: 0xffffffff81001000},
		"sd_open":       {Start: 0xffffffffc0001000},
	}
	names := []string{
		"core_function", "tfms_inited", "blkcg_root", "blk_errors", "initialized_data",
		"local_readonly", "hidden_data", "sd_open", "missing", "invalid",
	}
	got, err := KsymbolSearchAddr(names, KsymbolLookupDefault)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("addresses = %#v, %v; want %#v", got, err, want)
	}

	wantData := map[string]KsymbolRange{
		"core_function":    {Start: 0xffffffff81001000},
		"tfms_inited":      {Start: 0xffffffff82001000},
		"blkcg_root":       {Start: 0xffffffff82002000},
		"blk_errors":       {Start: 0xffffffff82003000},
		"initialized_data": {Start: 0xffffffff82004000},
		"local_readonly":   {Start: 0xffffffff82005000},
		"hidden_data":      {},
		"sd_open":          {Start: 0xffffffffc0001000},
	}
	got, err = KsymbolSearchAddr(names, KsymbolLookupData)
	if err != nil || !reflect.DeepEqual(got, wantData) {
		t.Fatalf("data addresses = %#v, %v; want %#v", got, err, wantData)
	}
	got, err = KsymbolSearchAddr(names, KsymbolLookupDefault)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ordinary addresses after data lookup = %#v, %v; want %#v", got, err, want)
	}

	mustWriteFile(t, procfs.Path("kallsyms"), "ffffffffc0002000 t sd_open [sd_mod]\n")
	got, err = KsymbolSearchAddr([]string{"sd_open"}, KsymbolLookupData)
	if err != nil || got["sd_open"].Start != 0xffffffffc0002000 {
		t.Fatalf("current data address = %#v, %v", got, err)
	}
	got, err = KsymbolSearchAddr([]string{"sd_open"}, KsymbolLookupDefault)
	if err != nil || got["sd_open"].Start != 0xffffffffc0001000 {
		t.Fatalf("existing module address = %#v, %v", got, err)
	}
}

func TestKsymbolSearchAddrTextRanges(t *testing.T) {
	resetKernelSymbolFixture(t, []string{
		"ffffffff81001000 T blk_throtl_bio",
		"ffffffff81001000 t blk_throtl_bio_alias",
		"ffffffff81001080 R blk_throtl_rodata",
		"ffffffff81001200 w weak_after",
		"ffffffff81001400 W weak_target",
		"ffffffff81001600 t tg_dispatch_one_bio",
		"ffffffff81001800 T throtl_add_bio_tg",
		"ffffffff81001a00 t throtl_pop_queued",
		"ffffffff81001c00 T del_gendisk",
	})

	got, err := KsymbolSearchAddr(
		[]string{
			"blk_throtl_bio",
			"blk_throtl_bio_alias",
			"weak_target",
			"tg_dispatch_one_bio",
			"missing_range",
		},
		KsymbolLookupRange,
	)
	if err != nil {
		t.Fatalf("KsymbolSearchAddr: %v", err)
	}
	want := map[string]KsymbolRange{
		"blk_throtl_bio": {
			Start: 0xffffffff81001000,
			End:   0xffffffff81001080,
		},
		"blk_throtl_bio_alias": {
			Start: 0xffffffff81001000,
			End:   0xffffffff81001080,
		},
		"weak_target": {
			Start: 0xffffffff81001400,
			End:   0xffffffff81001600,
		},
		"tg_dispatch_one_bio": {
			Start: 0xffffffff81001600,
			End:   0xffffffff81001800,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("KsymbolSearchAddr: got %#v, want %#v", got, want)
	}
}

func TestKsymbolSearchAddrTextRangesAllowsMissingTargets(t *testing.T) {
	resetKernelSymbolFixture(t, []string{
		"ffffffff81001000 R non_text",
		"ffffffff81002000 T attach_only",
		"ffffffff81003000 t open_range",
		"ffffffffc0004000 t module_only [vendor_probe]",
	})

	got, err := KsymbolSearchAddr(
		[]string{"attach_only", "module_only", "non_text", "open_range", "missing_range"},
		KsymbolLookupRange,
	)
	if err != nil {
		t.Fatalf("KsymbolSearchAddr: %v", err)
	}
	want := map[string]KsymbolRange{
		"non_text":    {Start: 0xffffffff81001000, End: 0xffffffff81002000},
		"attach_only": {Start: 0xffffffff81002000, End: 0xffffffff81003000},
		"open_range":  {Start: 0xffffffff81003000},
		"module_only": {Start: 0xffffffffc0004000},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("KsymbolSearchAddr: got %#v, want %#v", got, want)
	}
}

func TestKsymbolSearchAddrDirectReadFailure(t *testing.T) {
	resetKernelSymbolFixture(t, nil)
	path := procfs.Path("kallsyms")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []KsymbolLookupMode{KsymbolLookupData, KsymbolLookupRange} {
		got, err := KsymbolSearchAddr([]string{"target"}, mode)
		if !errors.Is(err, os.ErrNotExist) || got != nil {
			t.Fatalf("mode %d missing file: got %#v, %v", mode, got, err)
		}
	}
	mustWriteFile(t, path, "ffffffff81001000 T target\nffffffff81002000 T next\n")
	for _, mode := range []KsymbolLookupMode{KsymbolLookupData, KsymbolLookupRange} {
		got, err := KsymbolSearchAddr([]string{"target"}, mode)
		if err != nil || got["target"].Start != 0xffffffff81001000 {
			t.Fatalf("mode %d restored file: got %#v, %v", mode, got, err)
		}
	}
}

func TestKsymbolCacheRecoversAfterLoadFailure(t *testing.T) {
	resetKernelSymbolFixture(t, nil)
	path := procfs.Path("kallsyms")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	got, err := KsymbolSearchAddr([]string{"target"}, KsymbolLookupDefault)
	if !errors.Is(err, os.ErrNotExist) || got != nil {
		t.Errorf("missing symbol file: got %#v, %v", got, err)
	}
	stack := KsymStackStrs([]uint64{0xffffffff81001010}, 1)
	if len(stack) != 1 || stack[0] != "unknown ksym-not-found" {
		t.Fatalf("unavailable symbol table: got %q", stack)
	}

	mustWriteFile(t, path, "ffffffff81001000 T target\nffffffff81002000 T next\n")
	var readers sync.WaitGroup
	for range 16 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			got, err := KsymbolSearchAddr([]string{"target"}, KsymbolLookupDefault)
			if err != nil || got["target"].Start != 0xffffffff81001000 {
				t.Errorf("restored symbol file: got %#v, %v", got, err)
			}
			stack := KsymStackStrs([]uint64{0xffffffff81001010}, 1)
			if len(stack) != 1 || stack[0] != "target/+16 [kernel]" {
				t.Errorf("restored symbol table: got %q", stack)
			}
		}()
	}
	readers.Wait()
}

func TestKsymbolStackLoadBackoff(t *testing.T) {
	resetKernelSymbolFixture(t, nil)
	path := procfs.Path("kallsyms")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stdout) })

	stack := []uint64{0xffffffff81001010}
	started := time.Now()
	var readers sync.WaitGroup
	for range 16 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 64 {
				got := KsymStackStrs(stack, 1)
				if len(got) != 1 || got[0] != "unknown ksym-not-found" {
					t.Errorf("unavailable symbol table: got %q", got)
					return
				}
			}
		}()
	}
	readers.Wait()
	warnings := strings.Count(output.String(), "failed to load kallsyms")
	limit := 1 + int(time.Since(started)/time.Second)
	if warnings == 0 || warnings > limit {
		t.Fatalf("stack load failure warnings = %d, want between 1 and %d", warnings, limit)
	}

	mustWriteFile(t, path, "ffffffff81001000 T target\nffffffff81002000 T next\n")
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := KsymStackStrs(stack, 1)
		if len(got) == 1 && got[0] == "target/+16 [kernel]" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stack lookup did not recover: got %q", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDumpKernelBackTrace(t *testing.T) {
	tests := []struct {
		name     string
		stack    []uint64
		maxDepth int
		want     []string
	}{
		{
			name:     "full-stack-reverse-order",
			stack:    []uint64{0xffffffff81000010, 0xffffffff81100020, 0xffffffff81200030},
			maxDepth: 3,
			want: []string{
				"do_sys_open/+48 [kernel]",
				"kernel_sched_tick/+32 [kernel]",
				"kernel_entry/+16 [kernel]",
			},
		},
		{
			name:     "stop-at-first-zero",
			stack:    []uint64{0xffffffff81000010, 0x0, 0xffffffff81200030},
			maxDepth: 3,
			want:     []string{"kernel_entry/+16 [kernel]"},
		},
		{
			name:     "max-depth-limits-output",
			stack:    []uint64{0xffffffff81000010, 0xffffffff81100020, 0xffffffff81200030},
			maxDepth: 2,
			want: []string{
				"kernel_sched_tick/+32 [kernel]",
				"kernel_entry/+16 [kernel]",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetKernelSymbolFixture(t, []string{
				"ffffffff81000000 T kernel_entry",
				"ffffffff81100000 T kernel_sched_tick",
				"ffffffff81200000 t do_sys_open",
			})
			got := dumpKernelBackTrace(tt.stack, tt.maxDepth, outTypeString, true).strings
			if len(got) != len(tt.want) {
				t.Fatalf("dumpKernelBackTrace(%s): got %d frames, want %d", tt.name, len(got), len(tt.want))
			}
			for index := range tt.want {
				if got[index] != tt.want[index] {
					t.Errorf("dumpKernelBackTrace(%s)[%d]: got %q, want %q", tt.name, index, got[index], tt.want[index])
				}
			}
		})
	}
}

func TestDumpKernelBackTraceUnknownAddr(t *testing.T) {
	resetKernelSymbolFixture(t, []string{"ffffffff81000000 T kernel_entry"})
	got := dumpKernelBackTrace([]uint64{0x1000}, 1, outTypeString, true).strings
	if len(got) != 1 {
		t.Fatalf("dumpKernelBackTrace unknown: got %d frames, want 1", len(got))
	}
	if !strings.Contains(got[0], "[unknown]/+4096") {
		t.Errorf("dumpKernelBackTrace unknown: got %q, want contains [unknown]/+4096", got[0])
	}
}

func TestDumpKernelBackTraceKsymNotFound(t *testing.T) {
	// Force ksymTable to be empty (no ksymUnknown) so floorSym returns nil,
	// triggering the ksym-not-found failFrame path.
	empty := symbols{}
	ksymTable.Store(&empty)
	t.Cleanup(func() {
		ksymTable.Store(nil)
	})

	const addr = uint64(0xffffffff81000000)
	got := dumpKernelBackTrace([]uint64{addr}, KsymStackMaxDepth, outTypeString, true).strings
	if len(got) != 1 {
		t.Fatalf("dumpKernelBackTrace ksym-not-found: got %d frames, want 1", len(got))
	}
	want := "unknown ksym-not-found"
	if got[0] != want {
		t.Errorf("dumpKernelBackTrace ksym-not-found: got %q, want %q", got[0], want)
	}
}

func TestKernelResolverStack(t *testing.T) {
	resetKernelSymbolFixture(t, []string{
		"1000 T first",
		"2000 T second",
	})
	r := newTestResolver(t, UserLinesOnly)

	pcs := []uint64{0x2003, 0x1007, 0x2003, 0xf, 0, 0x1000}
	frames, err := r.Symbolize(0, pcs).Frames()
	if err != nil || len(frames) != 4 {
		t.Fatalf("Symbolize = %+v, %v; want four frames", frames, err)
	}
	for i, want := range []string{"second/+3 [kernel]", "first/+6 [kernel]", "second/+2 [kernel]", "0xf"} {
		frame := &frames[i]
		if got := frame.DisplayName(pcs[i]); got != want {
			t.Errorf("frame %d = %q, want %q", i, got, want)
		}
		if !errors.Is(frame.LineErr, ErrLinesDisabled) || len(frame.LineInfo.Frames) != 0 {
			t.Errorf("frame %d source = %+v, %v", i, frame.LineInfo, frame.LineErr)
		}
	}
	for i := range frames[:3] {
		if frames[i].SymbolErr != nil {
			t.Errorf("frame %d symbol error = %v", i, frames[i].SymbolErr)
		}
	}
	if frames[3].Symbol != nil || !errors.Is(frames[3].SymbolErr, errKernelSymbolNotFound) {
		t.Errorf("unknown PC returned %+v", frames[3])
	}

	// Only the caller at the next function's entry belongs to the preceding
	// function. Unresolved callers must still display their unmodified PCs.
	stack := []uint64{0x2000, 0x2000, 0xf, 0, 0x1000}
	sampled, err := r.Symbolize(0, stack).Frames()
	if err != nil || len(sampled) != 3 {
		t.Fatalf("Symbolize = %+v, %v", sampled, err)
	}
	for i, want := range []string{"second/+0 [kernel]", "first/+4095 [kernel]", "0xf"} {
		if got := sampled[i].DisplayName(stack[i]); got != want {
			t.Errorf("sampled frame %d = %q, want %q", i, got, want)
		}
	}
	if !reflect.DeepEqual(stack, []uint64{0x2000, 0x2000, 0xf, 0, 0x1000}) {
		t.Fatalf("changed sampled PCs: %x", stack)
	}

	if got, err := r.Symbolize(0, []uint64{0, 0x1000}).Frames(); err != nil || len(got) != 0 {
		t.Errorf("zero first PC = %+v, %v", got, err)
	}
	if got, err := r.Symbolize(5, pcs).Frames(); err != nil || len(got) != 4 || got[0].Symbol != nil || !errors.Is(got[0].LineErr, ErrSampleIdentityUnavailable) {
		t.Errorf("user stack unexpectedly used kernel symbols: %+v, %v", got, err)
	}
	if got, err := r.Symbolize(0, make([]uint64, KsymStackMaxDepth+1)).Frames(); err == nil || got != nil {
		t.Errorf("oversized stack with leading zero = %+v, %v", got, err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Symbolize(0, pcs).Frames(); !errors.Is(err, ErrResolverClosed) || got != nil {
		t.Errorf("closed resolver = %+v, %v", got, err)
	}
}

func TestKernelResolverMissingKallsyms(t *testing.T) {
	resetKernelSymbolFixture(t, nil)
	if err := os.Remove(procfs.Path("kallsyms")); err != nil {
		t.Fatal(err)
	}
	r := newTestResolver(t, UserLinesOnly)
	frames, err := r.Symbolize(0, []uint64{0x1000}).Frames()
	if err != nil || len(frames) != 1 {
		t.Fatalf("Symbolize = %+v, %v; want one frame", frames, err)
	}
	if frames[0].Symbol != nil || !errors.Is(frames[0].SymbolErr, os.ErrNotExist) ||
		!errors.Is(frames[0].LineErr, ErrLinesDisabled) {
		t.Errorf("missing kallsyms frame = %+v", frames[0])
	}
}

func TestKernelResolverDebugCandidates(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("native DWARF requires x86-64")
	}
	for _, tool := range []string{"cc", "objcopy", "nm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("vmlinux fixture requires %s: %v", tool, err)
		}
	}

	dir := t.TempDir()
	good := filepath.Join(dir, "vmlinux")
	source := "../../integration/testdata/test_profiler_callchain.user.c"
	id := []byte{0x12, 0x34, 0x56, 0x78}
	build := exec.CommandContext(t.Context(), "cc", "-DFIXTURE_LIB", "-fPIC", "-shared", "-gdwarf-4", "-O0",
		fmt.Sprintf("-Wl,--build-id=0x%x", id), source, "-o", good)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile vmlinux fixture: %v: %s", err, out)
	}

	var incomplete []string
	for _, fixture := range []struct {
		name    string
		options []string
	}{
		{"stripped", []string{"--strip-debug"}},
		{"no-text", []string{"--rename-section=.text=.other"}},
		{"no-abbrev", []string{"--remove-section=.debug_abbrev"}},
		{"no-line", []string{"--remove-section=.debug_line"}},
		{"nobits-info", []string{"--remove-section=.debug_info", "--rename-section=.bss=.debug_info"}},
	} {
		path := filepath.Join(dir, fixture.name)
		args := fixture.options
		args = append(args, good, path)
		if out, err := exec.CommandContext(t.Context(), "objcopy", args...).CombinedOutput(); err != nil {
			t.Fatalf("objcopy %v: %v: %s", args, err, out)
		}
		incomplete = append(incomplete, path)
	}

	image, err := elf.Open(good)
	if err != nil {
		t.Fatal(err)
	}
	text := image.Section(".text")
	if err := image.Close(); err != nil {
		t.Fatal(err)
	}
	entry, err := linkAddress(good, "fixture_lib")
	if err != nil {
		t.Fatal(err)
	}

	const slide = 0x100000
	resetKernelSymbolFixture(t, []string{
		fmt.Sprintf("%x T _text", text.Addr+slide),
		fmt.Sprintf("%x T _stext", text.Addr+slide),
		fmt.Sprintf("%x T fixture_lib", entry+slide),
		fmt.Sprintf("%x T _etext", text.Addr+text.Size+slide),
	})
	table, err := ensureKsymsLoaded(false)
	if err != nil {
		t.Fatal(err)
	}
	r := newTestResolver(t, LinesOnly)
	k := r.kernel.(*kernelSymbolizer)
	reader, err := k.openMatchingVmlinux(table, id, incomplete)
	if reader != nil || err == nil {
		t.Fatalf("accepted incomplete vmlinux, got hasReader=%t err=%v", reader != nil, err)
	}
	for _, path := range incomplete {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("missing vmlinux candidate %q in error: %v", path, err)
		}
	}

	k.lineResolver = k.lineState.open("vmlinux", func() (addr2line.LineResolver, error) {
		return k.openMatchingVmlinux(table, id, append(incomplete, good))
	})
	frames, err := r.Symbolize(0, []uint64{entry + slide}).Frames()
	if err != nil || len(frames) != 1 || frames[0].LineErr != nil || len(frames[0].LineInfo.Frames) != 1 {
		t.Fatalf("resolve relocated kernel PC with last candidate: %+v, %v", frames, err)
	}
	if line := frames[0].LineInfo.Frames[0]; filepath.Base(line.File) != filepath.Base(source) || line.Line == 0 {
		t.Fatalf("unexpected vmlinux source position: %+v", line)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	mappings, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(mappings, []byte(dir+"/")) {
		t.Fatalf("retained a vmlinux mapping under %s", dir)
	}
}

func TestKernelResolverModuleFallback(t *testing.T) {
	resetKernelSymbolFixture(t, []string{"1 t live_function [loaded_now]"})
	// A return PC of 1 must stay at the symbol entry, not become stack padding.
	pcs := []uint64{1, 1, 0x12, 0x22}
	for _, mode := range []LineMode{UserLinesOnly, LinesOnly, LinesWithInline} {
		t.Run(fmt.Sprintf("mode-%d", mode), func(t *testing.T) {
			r := newTestResolver(t, mode)
			frames, err := r.Symbolize(0, pcs).Frames()
			if err != nil || len(frames) != len(pcs) {
				t.Fatalf("Symbolize = %+v, %v, want %d frames", frames, err, len(pcs))
			}

			wantErr := ErrSampleIdentityUnavailable
			if mode == UserLinesOnly {
				wantErr = ErrLinesDisabled
			}
			for i, offset := range []uint64{0, 0, 16, 32} {
				f := &frames[i]
				want := fmt.Sprintf("live_function/+%d [loaded_now]", offset)
				if f.DisplayName(pcs[i]) != want || f.SymbolErr != nil || f.Offset != offset {
					t.Errorf("module PC %#x: %+v, want %q", pcs[i], f, want)
				}
				if len(f.LineInfo.Frames) != 0 || !errors.Is(f.LineErr, wantErr) {
					t.Errorf("module PC %#x: %+v, want no lines and %v", pcs[i], f, wantErr)
				}
			}
		})
	}
}
