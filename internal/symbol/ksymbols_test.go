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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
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
	pcs := []uint64{0xffffffff81001010}
	stack := newTestResolver(t, KernelLinesDisabled).Symbolize(0, pcs).FormatKernelText()
	if stack != "unknown ksym-not-found" {
		t.Fatalf("unavailable symbol table: got %q", stack)
	}

	mustWriteFile(t, path, "ffffffff81001000 T target\nffffffff81002000 T next\n")
	var readers sync.WaitGroup
	for range 16 {
		r := newTestResolver(t, KernelLinesDisabled)
		readers.Add(1)
		go func() {
			defer readers.Done()
			got, err := KsymbolSearchAddr([]string{"target"}, KsymbolLookupDefault)
			if err != nil || got["target"].Start != 0xffffffff81001000 {
				t.Errorf("restored symbol file: got %#v, %v", got, err)
			}
			stack := r.Symbolize(0, pcs).FormatKernelText()
			if stack != "target/+16 [kernel]" {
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
		r := newTestResolver(t, KernelLinesDisabled)
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 64 {
				got := r.Symbolize(0, stack).FormatKernelText()
				if got != "unknown ksym-not-found" {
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
	r := newTestResolver(t, KernelLinesDisabled)
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := r.Symbolize(0, stack).FormatKernelText()
		if got == "target/+16 [kernel]" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stack lookup did not recover: got %q", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFormatKernelText(t *testing.T) {
	resetKernelSymbolFixture(t, []string{
		"1000 T kernel_entry",
		"2000 t caller [driver]",
	})
	r := newTestResolver(t, KernelLinesDisabled)
	stack := r.Symbolize(0, []uint64{0x1010, 0x2021, 0x100, 0, 0x3000})
	if stack.Err != nil {
		t.Fatal(stack.Err)
	}

	const want = "kernel_entry/+16 [kernel]\ncaller/+33 [driver]\n[unknown]/+256 "
	if got := stack.FormatKernelText(); got != want {
		t.Errorf("kernel stack = %q, want %q", got, want)
	}
	profile := stack.FormatBatchFrames()
	if len(profile) != 3 || profile[0].Name != "0x100" || profile[1].Name != "caller/+33 [driver]" || profile[2].Name != "kernel_entry/+16 [kernel]" {
		t.Errorf("root-first profile = %+v", profile)
	}
	if event := stack.FormatFramesByPC(); len(event) != 3 || len(event[1]) != 1 || event[1][0].Name != "caller/+33 [driver]" {
		t.Errorf("event stack = %+v", event)
	}
	if got := r.Symbolize(0, nil).FormatKernelText(); got != "" {
		t.Errorf("empty stack = %q", got)
	}

	// An empty symbol table has no sentinel for addresses below the first symbol.
	empty := symbols{}
	ksymTable.Store(&empty)
	if got := r.Symbolize(0, []uint64{0x1000}).FormatKernelText(); got != "unknown ksym-not-found" {
		t.Errorf("empty symbol table = %q", got)
	}
}

func TestSampledStackByteCount(t *testing.T) {
	resetKernelSymbolFixture(t, []string{"1000 T first", "2000 T second"})
	r := newTestResolver(t, KernelLinesDisabled)
	pcs := []uint64{0x2000, 0x2000, 0x1007}
	for byteCount, wantPCs := range map[int64]int{
		-1:      0,
		0:       0,
		16:      2,
		23:      2,
		1 << 30: len(pcs),
	} {
		got := r.Symbolize(0, pcs, byteCount)
		if got.Err != nil || len(got.Frames) != wantPCs || !slices.Equal(got.PCs, pcs[:wantPCs]) {
			t.Errorf("resolved stack for %d bytes = %+v, want %d PCs", byteCount, got, wantPCs)
		}
	}
}

func TestKernelResolverStack(t *testing.T) {
	resetKernelSymbolFixture(t, []string{
		"1000 T first",
		"2000 T second",
	})
	r := newTestResolver(t, KernelLinesDisabled)

	pcs := []uint64{0x2003, 0x1007, 0x2003, 0xf, 0, 0x1000}
	result := r.Symbolize(0, pcs)
	frames, err := result.Frames, result.Err
	if err != nil || len(frames) != 4 {
		t.Fatalf("Symbolize = %+v, %v; want four frames", frames, err)
	}
	for i, want := range []string{"second/+3 [kernel]", "first/+7 [kernel]", "second/+3 [kernel]", "0xf"} {
		frame := &frames[i]
		if got := frame.formatName(pcs[i]); got != want {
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
	result = r.Symbolize(0, stack)
	sampled, err := result.Frames, result.Err
	if err != nil || len(sampled) != 3 {
		t.Fatalf("Symbolize = %+v, %v", sampled, err)
	}
	for i, want := range []string{"second/+0 [kernel]", "first/+4096 [kernel]", "0xf"} {
		if got := sampled[i].formatName(stack[i]); got != want {
			t.Errorf("sampled frame %d = %q, want %q", i, got, want)
		}
	}
	if !reflect.DeepEqual(stack, []uint64{0x2000, 0x2000, 0xf, 0, 0x1000}) {
		t.Fatalf("changed sampled PCs: %x", stack)
	}

	if got := r.Symbolize(0, []uint64{0, 0x1000}); got.Err != nil || len(got.Frames) != 0 {
		t.Errorf("zero first PC = %+v, %v", got.Frames, got.Err)
	}
	user := r.Symbolize(5, pcs)
	if user.Err != nil || len(user.Frames) != 4 || user.Frames[0].Symbol != nil || !errors.Is(user.Frames[0].LineErr, ErrSampleIdentityUnavailable) {
		t.Errorf("user stack unexpectedly used kernel symbols: %+v, %v", user.Frames, user.Err)
	}
	if got := r.Symbolize(0, make([]uint64, unix.PERF_MAX_STACK_DEPTH+1)); got.Err == nil || got.Frames != nil {
		t.Errorf("oversized stack with leading zero = %+v, %v", got.Frames, got.Err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got := r.Symbolize(0, pcs); !errors.Is(got.Err, ErrResolverClosed) || got.Frames != nil {
		t.Errorf("closed resolver = %+v, %v", got.Frames, got.Err)
	}
}

func TestKernelResolverMissingKallsyms(t *testing.T) {
	resetKernelSymbolFixture(t, nil)
	if err := os.Remove(procfs.Path("kallsyms")); err != nil {
		t.Fatal(err)
	}
	r := newTestResolver(t, KernelLinesDisabled)
	result := r.Symbolize(0, []uint64{0x1000})
	frames, err := result.Frames, result.Err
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
	r := newTestResolver(t, KernelLinesOnly)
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
	result := r.Symbolize(0, []uint64{entry + slide})
	frames, err := result.Frames, result.Err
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

func TestKernelResolverCachesStablePCs(t *testing.T) {
	resetKernelSymbolFixture(t, []string{
		"1000 T kernel_entry",
		"1100 T driver_entry [driver]",
		"1200 T _etext",
	})
	for _, mode := range []KernelLineMode{KernelLinesOnly, KernelLinesWithInline} {
		t.Run(fmt.Sprintf("mode-%d", mode), func(t *testing.T) {
			r := newTestResolver(t, mode)
			k := r.kernel.(*kernelSymbolizer)
			user := r.user.(*UsymResolver)
			budget := k.pcBudget
			if budget.entries != maxCachedPCs/4 || budget.bytes != maxCachedPCBytes/4 ||
				user.pcBudget.entries+budget.entries != maxCachedPCs || user.pcBudget.bytes+budget.bytes != maxCachedPCBytes {
				t.Fatalf("unexpected task budgets: kernel=%+v user=%+v", budget, user.pcBudget)
			}
			user.pcBudget = pcCacheBudget{} // User ELFs have exhausted their share.
			reader := &testLineReader{err: os.ErrPermission}
			k.lineResolver = k.lineState.open("vmlinux", func() (addr2line.LineResolver, error) { return reader, nil })
			k.runtimeText = KsymbolRange{
				Start: 0x1000,
				End:   0x1200,
			}
			k.linkTextStart = 0x4000
			lookup := func(pc uint64) ResolvedFrame {
				t.Helper()
				stack := r.Symbolize(0, []uint64{pc})
				if stack.Err != nil || len(stack.Frames) != 1 {
					t.Fatalf("PC %#x: %+v", pc, stack)
				}
				return stack.Frames[0]
			}

			for _, pc := range []uint64{0x1101, 0x1200} {
				if f := lookup(pc); !errors.Is(f.LineErr, ErrSampleIdentityUnavailable) || reader.queries != 0 {
					t.Fatalf("module or out-of-range PC %#x queried vmlinux: %+v", pc, f)
				}
			}
			const pc = 0x1003
			if f := lookup(pc); !errors.Is(f.LineErr, os.ErrPermission) {
				t.Fatalf("lost failed lookup: %+v", f)
			}
			reader.err = nil
			reader.result.Frames = []types.ProfileFrame{{
				File: "kernel.c",
				Line: 7,
			}}
			if mode == KernelLinesWithInline {
				reader.result.Fallback = os.ErrPermission
				if f := lookup(pc); !errors.Is(f.LineInfo.Fallback, os.ErrPermission) || k.pcBudget != budget {
					t.Fatalf("failed inline expansion: %+v remaining=%+v", f, k.pcBudget)
				}
				reader.result.Fallback = nil
				reader.result.FullChain = true
				reader.result.Frames = append(reader.result.Frames, types.ProfileFrame{
					Name: "kernel_entry",
					File: "caller.c",
					Line: 8,
				})
			}

			want := slices.Clone(reader.result.Frames)
			before := reader.queries
			for range 3 {
				f := lookup(pc)
				if f.LineErr != nil || f.Offset != 3 || f.LineInfo.FullChain != reader.result.FullChain ||
					f.LineInfo.Fallback != nil || !slices.Equal(f.LineInfo.Frames, want) {
					t.Fatalf("unexpected repeated result: %+v", f)
				}
				f.LineInfo.Frames[0].Line = 99
			}
			// The same cached instruction has different sampled offsets as a leaf and a caller.
			stack := r.Symbolize(0, []uint64{pc, pc + 1})
			if stack.Err != nil || len(stack.Frames) != 2 || stack.Frames[0].Offset != 3 || stack.Frames[1].Offset != 4 ||
				!slices.Equal(stack.Frames[1].LineInfo.Frames, want) {
				t.Fatalf("shared kernel lookup PC: %+v", stack)
			}
			if reader.queries != before+1 || k.pcBudget.entries != budget.entries-1 || k.pcBudget.bytes >= budget.bytes {
				t.Fatalf("queries=%d remaining=%+v", reader.queries-before, k.pcBudget)
			}

			// Each exhausted limit prevents admission without suppressing lookups.
			remaining := k.pcBudget
			for _, limit := range []pcCacheBudget{{bytes: remaining.bytes}, {entries: remaining.entries}} {
				k.pcBudget = limit
				before = reader.queries
				for range 2 {
					if f := lookup(pc + 1); f.LineErr != nil || len(f.LineInfo.Frames) == 0 {
						t.Fatalf("uncached lookup at capacity: %+v", f)
					}
				}
				if reader.queries != before+2 || k.pcBudget != limit {
					t.Fatalf("cache exceeded limit %+v: remaining=%+v queries=%d", limit, k.pcBudget, reader.queries-before)
				}
			}
			k.pcBudget = remaining

			// A terminal failure on another PC invalidates earlier hits.
			reader.err = addr2line.ErrClosed
			for _, query := range []uint64{pc + 1, pc} {
				if f := lookup(query); !errors.Is(f.LineErr, addr2line.ErrClosed) || len(f.LineInfo.Frames) != 0 {
					t.Fatalf("PC %#x after reader failure: %+v", query, f)
				}
			}
			reader.closeErr = os.ErrPermission
			if err := r.Close(); !errors.Is(err, reader.closeErr) || k.pcCache.frames != nil || k.pcBudget != budget {
				t.Fatalf("failed close: %v, remaining=%+v", err, k.pcBudget)
			}
			reader.closeErr = nil
			if err := r.Close(); err != nil || k.pcBudget != budget || reader.closes != 2 {
				t.Fatalf("retry close: %v, remaining=%+v closes=%d", err, k.pcBudget, reader.closes)
			}
		})
	}
}

func TestKernelResolverModuleFallback(t *testing.T) {
	resetKernelSymbolFixture(t, []string{"1 t live_function [loaded_now]"})
	// A return PC of 1 must stay at the symbol entry, not become stack padding.
	pcs := []uint64{1, 1, 0x12, 0x22}
	for _, mode := range []KernelLineMode{KernelLinesDisabled, KernelLinesOnly, KernelLinesWithInline} {
		t.Run(fmt.Sprintf("mode-%d", mode), func(t *testing.T) {
			r := newTestResolver(t, mode)
			result := r.Symbolize(0, pcs)
			frames, err := result.Frames, result.Err
			if err != nil || len(frames) != len(pcs) {
				t.Fatalf("Symbolize = %+v, %v, want %d frames", frames, err, len(pcs))
			}

			wantErr := ErrSampleIdentityUnavailable
			if mode == KernelLinesDisabled {
				wantErr = ErrLinesDisabled
			}
			for i, offset := range []uint64{0, 0, 17, 33} {
				f := &frames[i]
				want := fmt.Sprintf("live_function/+%d [loaded_now]", offset)
				if f.formatName(pcs[i]) != want || f.SymbolErr != nil || f.Offset != offset {
					t.Errorf("module PC %#x: %+v, want %q", pcs[i], f, want)
				}
				if len(f.LineInfo.Frames) != 0 || !errors.Is(f.LineErr, wantErr) {
					t.Errorf("module PC %#x: %+v, want no lines and %v", pcs[i], f, wantErr)
				}
			}
		})
	}
}
