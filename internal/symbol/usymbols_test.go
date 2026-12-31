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
	"bufio"
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/symbol/addr2line"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	testUserPID   = 1001
	testLibrary   = "/usr/lib/libhuatuo.so"
	testLoadBase  = 0x70000000
	testCodeVaddr = 0x1000
	testCodeStart = testLoadBase + testCodeVaddr
)

var (
	testPageSize  = uint64(os.Getpagesize())
	testMapOffset = 2 * testPageSize
	testHeapMap   = fmt.Sprintf("80000000-%x rw-p 00000000 00:00 0 [heap]\n", 0x80000000+testPageSize)
)

// The checked-in symbol table has target at 0x1000 and otherx at 0x1010.
// Keep the file offset distinct from the link address so treating one as
// the other cannot resolve either function.
func writeMappedTestELF(t *testing.T, path string, typ elf.Type) {
	t.Helper()
	data := readELFFixture(t, "symbols64.elf")
	var hdr elf.Header64
	if _, err := binary.Decode(data, binary.LittleEndian, &hdr); err != nil {
		t.Fatal(err)
	}
	// On pages larger than 4 KiB, target starts inside the mapped page.
	codeOffset := testMapOffset + testCodeVaddr%testPageSize
	loads := []elf.Prog64{
		{
			Type:   uint32(elf.PT_LOAD),
			Flags:  uint32(elf.PF_R),
			Filesz: testCodeVaddr,
			Memsz:  testCodeVaddr,
			Align:  testPageSize,
		},
		{
			Type:   uint32(elf.PT_LOAD),
			Flags:  uint32(elf.PF_R | elf.PF_X),
			Off:    codeOffset,
			Vaddr:  testCodeVaddr,
			Filesz: 0x100,
			Memsz:  0x100,
			Align:  testPageSize,
		},
	}
	hdr.Type = uint16(typ)
	hdr.Phoff = uint64(len(data))
	hdr.Phnum = uint16(len(loads))
	hdr.Phentsize = uint16(binary.Size(elf.Prog64{}))
	image := make([]byte, codeOffset+0x100)
	copy(image, data)
	if _, err := binary.Encode(image, binary.LittleEndian, hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := binary.Encode(image[hdr.Phoff:], binary.LittleEndian, loads); err != nil {
		t.Fatal(err)
	}
	mustMkdirAll(t, filepath.Dir(path))
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink(%q -> %q): %v", link, target, err)
	}
}

func setupHostProcessProcFS(t *testing.T, tmpRoot string, pid uint32) {
	t.Helper()
	const sharedMountNS = "mnt:[4026531840]"

	hostNSDir := filepath.Join(tmpRoot, "proc", "1", "ns")
	pidDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(pid)))
	pidNSDir := filepath.Join(pidDir, "ns")
	mustMkdirAll(t, hostNSDir)
	mustMkdirAll(t, pidNSDir)
	mustSymlink(t, sharedMountNS, filepath.Join(hostNSDir, "mnt"))
	mustSymlink(t, sharedMountNS, filepath.Join(pidNSDir, "mnt"))
	mustWriteFile(t, filepath.Join(pidDir, "cgroup"), "0::/user.slice/user-1000.slice\n")
}

type mappedTestProcess struct {
	dir, root, exe string
}

func setupMappedProcess(t *testing.T) mappedTestProcess {
	t.Helper()
	tmp := setupTempProcRoot(t)

	p := mappedTestProcess{
		dir:  filepath.Join(tmp, "proc", strconv.Itoa(testUserPID)),
		root: filepath.Join(tmp, "rootfs"),
		exe:  filepath.Join(tmp, "app"),
	}
	setupHostProcessProcFS(t, tmp, testUserPID)
	mustMkdirAll(t, p.root)
	writeMappedTestELF(t, p.exe, elf.ET_EXEC)
	mustSymlink(t, p.exe, filepath.Join(p.dir, "exe"))
	mustSymlink(t, p.root, filepath.Join(p.dir, "root"))
	return p
}

func testMapLine(t *testing.T, backing, pathname string, addr, offset uint64, perms string) string {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(backing, &st); err != nil {
		t.Fatal(err)
	}
	start := addr - addr%testPageSize
	return fmt.Sprintf("%x-%x %s %08x %x:%x %d %s\n", start, start+testPageSize, perms, offset, unix.Major(st.Dev), unix.Minor(st.Dev), st.Ino, pathname)
}

func (p mappedTestProcess) mapCode(t *testing.T, backing, pathname string, addr uint64) {
	t.Helper()
	mustWriteFile(t, filepath.Join(p.dir, "maps"), testMapLine(t, backing, pathname, addr, testMapOffset, "r-xp"))
}

func (p mappedTestProcess) writeStat(t *testing.T, startTime uint64) {
	t.Helper()
	// Field 22 is the start tick. Zero is valid for a process started at boot.
	stat := fmt.Sprintf("%d (app) R %s%d%s\n", testUserPID, strings.Repeat("0 ", 18), startTime, strings.Repeat(" 0", 30))
	mustWriteFile(t, filepath.Join(p.dir, "stat"), stat)
}

func TestUsymResolverDisplayName(t *testing.T) {
	if got := demangleSymbolName("_ZN5doris6Thread16supervise_threadEPv", 1024); got != "doris::Thread::supervise_thread(void*)" {
		t.Fatalf("display name: %q", got)
	}
	data := readELFFixture(t, "symbols64.elf")
	file := openELFFixture(t, data)
	names := file.Sections[file.SectionByType(elf.SHT_SYMTAB).Link]
	offset := names.Offset + 1
	copy(data[offset:], "_Z1fv\x00")
	state := newELFSymbolParseState(defaultELFAddrToNameLimits())
	first, err := elfSymbolsForPCsWithState(file, []uint64{0x1001}, state)
	if err != nil || first[0x1001] == nil || first[0x1001].Name != "f()" {
		t.Fatalf("first display name: %v, %v", first, err)
	}
	// A second PC in the same function uses the decoded name at its original
	// string table offset, even if subsequent reads would return other bytes.
	copy(data[offset:], "other\x00")
	second, err := elfSymbolsForPCsWithState(file, []uint64{0x1002}, state)
	if err != nil || second[0x1002] == nil || second[0x1002].Name != "f()" {
		t.Fatalf("cached display name: %v, %v", second, err)
	}
}

func TestUsymResolverRetriesMissingMaps(t *testing.T) {
	p := setupMappedProcess(t)
	r := newTestResolver(t, KernelLinesDisabled)
	pcs := []uint64{testCodeVaddr + 1}

	// A non-PIE executable has fixed link addresses even without maps.
	result := r.Symbolize(testUserPID, pcs)
	frames, err := result.Frames, result.Err
	if err != nil || len(frames) != 1 || frames[0].formatName(pcs[0]) != "target" ||
		frames[0].SymbolErr != nil || !errors.Is(frames[0].LineErr, os.ErrNotExist) {
		t.Fatalf("executable without maps: %+v, %v", frames, err)
	}

	p.mapCode(t, p.exe, p.exe, testCodeStart)
	pcs[0] = testCodeStart + 17
	result = r.Symbolize(testUserPID, pcs)
	frames, err = result.Frames, result.Err
	if err != nil || len(frames) != 1 || frames[0].formatName(pcs[0]) != "otherx" || frames[0].Offset != 1 {
		t.Fatalf("retried executable mapping: %+v, %v", frames, err)
	}
}

func TestUsymResolverLoadELFCaches(t *testing.T) {
	t.Run("dynsym-hit-after-symtab-failure", func(t *testing.T) {
		p := setupMappedProcess(t)
		p.mapCode(t, p.exe, p.exe, testCodeStart)
		r := newTestResolver(t, KernelLinesDisabled)
		// Only the one-symbol dynamic table fits the budget.
		r.user.(*UsymResolver).addrToNameLimits.maxTableEntries = 1
		pcs := []uint64{testCodeStart + 1, testCodeStart + 1}
		for attempt := range 2 {
			frames, err := r.user.symbolize(testUserPID, pcs, pcs)
			if err != nil || len(frames) != len(pcs) {
				t.Fatalf("lookup %d: %+v, %v", attempt, frames, err)
			}

			for i := range frames {
				f := &frames[i]
				if f.formatName(pcs[i]) != "dynamic" || f.Offset != 1 || !errors.Is(f.SymbolErr, errELFSymbolLimit) {
					t.Fatalf("lookup %d frame %d: %+v, want dynamic+1 with symtab limit error", attempt, i, f)
				}
			}
		}
		stack := r.Symbolize(testUserPID, []uint64{testCodeStart, testCodeStart + 0x41})
		if stack.Err != nil || len(stack.Frames) != 2 || !errors.Is(stack.Frames[1].SymbolErr, errELFSymbolLimit) ||
			stack.Frames[1].IsCacheable() || stack.Frames[1].formatName(stack.PCs[1]) != "ELF 0x1041 ["+p.exe+"]" {
			t.Fatalf("lost symbol limit or sampled caller address: %+v", stack)
		}
	})
	t.Run("repeated-load-and-shared-backing-across-pids", func(t *testing.T) {
		p := setupMappedProcess(t)
		p.mapCode(t, p.exe, p.exe, testCodeVaddr)
		second := filepath.Join(filepath.Dir(p.dir), "1002")
		mustMkdirAll(t, second)
		mustSymlink(t, p.exe, filepath.Join(second, "exe"))
		// Different process roots and load addresses, one open-file identity.
		otherRoot := t.TempDir()
		mustSymlink(t, otherRoot, filepath.Join(second, "root"))
		mustWriteFile(t, filepath.Join(second, "maps"), testMapLine(t, p.exe, p.exe, testCodeStart, testMapOffset, "r-xp"))
		r := newTestResolver(t, KernelLinesDisabled)
		var original *symbol
		for _, q := range []struct {
			pid uint32
			pc  uint64
		}{{testUserPID, testCodeVaddr + 1}, {testUserPID, testCodeVaddr + 1}, {1002, testCodeStart + 1}} {
			result := r.Symbolize(q.pid, []uint64{q.pc})
			f, err := result.Frames, result.Err
			if err != nil || len(f) != 1 || f[0].Symbol == nil {
				t.Fatalf("PID %d: %v, %v", q.pid, f, err)
			}
			if original == nil {
				original = f[0].Symbol
			}
			if *f[0].Symbol != *original || original.Name != "target" || f[0].Offset != 1 {
				t.Fatalf("different original symbol for PID %d: %+v", q.pid, f[0])
			}
		}
		user := r.user.(*UsymResolver)
		if user.files.Len() != 1 || len(user.processes) != 2 {
			t.Fatalf("files=%d processes=%d", user.files.Len(), len(user.processes))
		}
	})
}

func TestUserELFEviction(t *testing.T) {
	p := setupMappedProcess(t)
	var maps strings.Builder
	pc := func(i int) uint64 { return testCodeStart + uint64(i)*testPageSize }
	for i := 0; i <= maxOpenUserELFs; i++ {
		path := fmt.Sprintf("/lib%d.so", i)
		backing := filepath.Join(p.root, path)
		writeMappedTestELF(t, backing, elf.ET_DYN)
		maps.WriteString(testMapLine(t, backing, path, pc(i), testMapOffset, "r-xp"))
	}
	mustWriteFile(t, filepath.Join(p.dir, "maps"), maps.String())
	r := newTestResolver(t, KernelLinesDisabled)
	user := r.user.(*UsymResolver)
	resolve := func(i int) *elfCache {
		t.Helper()
		result := r.Symbolize(testUserPID, []uint64{pc(i)})
		frames, err := result.Frames, result.Err
		if err != nil || len(frames) != 1 || matchedName(frames[0].Symbol) != "target" {
			t.Fatalf("library %d: %+v, %v", i, frames, err)
		}
		process := user.processes[testUserPID]
		id := process.files[process.mappings.find(pc(i))]
		entry, ok := user.files.Peek(id)
		if !ok {
			t.Fatalf("library %d not retained", i)
		}
		return entry.(*elfCache)
	}

	openReader := func(i int) *elfCache {
		t.Helper()
		entry := resolve(i)
		lines := user.lineState.open(entry.file.Name(), func() (addr2line.LineResolver, error) {
			return &testLineReader{}, nil
		})
		if err := user.cacheOrCloseUserLines(entry, lines); err != nil {
			t.Fatal(err)
		}
		return entry
	}

	first, second := openReader(0), openReader(1)
	for i := 2; i < maxUserLineReaders; i++ {
		openReader(i)
	}
	// Refresh the first ELF before opening one more reader than fits.
	resolve(0)
	newest := openReader(maxUserLineReaders)
	if first.lineResolver == nil || second.lineResolver != nil || newest.lineResolver == nil || user.lineState.readerSlots != maxUserLineReaders {
		t.Fatal("reader eviction did not retain the recently used ELF")
	}
	if _, err := second.file.Stat(); err != nil {
		t.Fatalf("reader eviction closed its ELF: %v", err)
	}
	for i := maxUserLineReaders + 1; i < maxOpenUserELFs; i++ {
		resolve(i)
	}
	resolve(0)
	resolve(maxOpenUserELFs)
	if _, err := second.file.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("evicted descriptor: %v", err)
	}
	if resolve(0) != first || resolve(1) == second || user.files.Len() != maxOpenUserELFs {
		t.Fatal("expected a hot hit, a reopened file and a bounded cache")
	}
}

func TestUserELFEvictionRetriesUnmap(t *testing.T) {
	user := newTestResolver(t, KernelLinesDisabled).user.(*UsymResolver)
	file, err := os.Open("testdata/symbols64.elf")
	if err != nil {
		t.Fatal(err)
	}
	reader := &testLineReader{closeErr: syscall.EBUSY}
	entry := &elfCache{
		file:         file,
		lineResolver: user.lineState.open(file.Name(), func() (addr2line.LineResolver, error) { return reader, nil }),
	}
	user.evictELF(nil, entry)
	if reader.closes != 1 || user.lineState.readerSlots != 1 {
		t.Fatal("failed unmap lost its budget reservation")
	}
	reader.closeErr = nil
	if err := user.Close(); err != nil || reader.closes != 2 || user.lineState.readerSlots != 0 {
		t.Fatalf("retry: %v, closes=%d reader slots=%d", err, reader.closes, user.lineState.readerSlots)
	}
}

func TestUsymResolverLoadProcMaps(t *testing.T) {
	p := setupMappedProcess(t)
	if _, err := parseMaps(testUserPID); err == nil {
		t.Fatal("missing maps returned nil error")
	}
	mustWriteFile(t, filepath.Join(p.dir, "maps"), testMapLine(t, p.exe, p.exe, testCodeStart, testMapOffset, "r-xp")+testHeapMap)
	for range 2 {
		maps, err := parseMaps(testUserPID)
		if err != nil || len(maps) != 2 {
			t.Fatalf("maps: %v, %v", maps, err)
		}
		if m := maps.find(testCodeStart); m == nil || m.Pathname != p.exe || m.Offset != int64(testMapOffset) || m.Inode == 0 || !m.Perms.Execute {
			t.Fatalf("executable mapping: %+v", m)
		}
		if m := maps.find(0x80000000); m == nil || m.Pathname != "[heap]" {
			t.Fatalf("heap mapping: %+v", m)
		}
	}
}

func TestUsymResolverBatchesAndRelocatesPIEAddresses(t *testing.T) {
	for _, main := range []bool{true, false} {
		name := "library"
		if main {
			name = "executable"
		}
		t.Run(name, func(t *testing.T) {
			p := setupMappedProcess(t)
			backing, pathname := filepath.Join(p.root, testLibrary), testLibrary
			if main {
				backing, pathname = p.exe, p.exe
			}
			writeMappedTestELF(t, backing, elf.ET_DYN)
			// A separate mapping of the file header must not supply the load bias.
			mustWriteFile(t, filepath.Join(p.dir, "maps"),
				testMapLine(t, backing, pathname, testLoadBase-testPageSize, 0, "r--p")+
					testMapLine(t, backing, pathname, testCodeStart, testMapOffset, "r-xp"))
			r := newTestResolver(t, KernelLinesDisabled)
			// The first return PC points just past the sampled instruction.
			pcs := []uint64{testCodeStart + 1, testCodeStart + 2, testCodeStart + 3, testCodeStart + 18, 0, testCodeStart + 3}
			var result ResolvedStack
			for range 2 {
				result = r.Symbolize(testUserPID, pcs)
				frames, err := result.Frames, result.Err
				if err != nil || len(frames) != 4 {
					t.Fatalf("symbolize: %v, %v", frames, err)
				}
				for i, off := range []uint64{1, 1, 2, 1} {
					wantName, wantStart := "target", uint64(testCodeVaddr)
					if i == 3 {
						wantName = "otherx"
						wantStart += 16
					}
					if frames[i].Symbol == nil || frames[i].Symbol.Name != wantName || frames[i].Symbol.Addr != wantStart || frames[i].Symbol.Size != 16 || frames[i].Offset != off || frames[i].SymbolErr != nil {
						t.Fatalf("frame %d: %+v", i, frames[i])
					}
				}
				if frames[0].Symbol != frames[1].Symbol {
					t.Fatal("duplicate PC did not reuse its original symbol")
				}
			}
			files := r.user.(*UsymResolver).files
			if files.Len() != 1 {
				t.Fatalf("cached %d files, want one", files.Len())
			}
			var names []string
			for _, frame := range result.FormatBatchFrames() {
				names = append(names, frame.Name)
			}
			if !slices.Equal(names, []string{"otherx", "target", "target", "target"}) {
				t.Fatalf("reversed stack: %v", names)
			}
		})
	}
}

func TestUsymResolverLoadLibCache(t *testing.T) {
	p := setupMappedProcess(t)
	first := filepath.Join(p.root, "lib-a", "lib.so")
	second := filepath.Join(p.root, "lib-b", "lib.so")
	writeMappedTestELF(t, first, elf.ET_EXEC)
	mustMkdirAll(t, filepath.Dir(second))
	if err := os.Link(first, second); err != nil {
		t.Fatal(err)
	}

	mustWriteFile(t, filepath.Join(p.dir, "maps"), testMapLine(t, first, "/lib-a/lib.so", testCodeStart, testMapOffset, "r-xp")+
		testMapLine(t, second, "/lib-b/lib.so", testCodeStart+testPageSize, testMapOffset, "r-xp"))
	r := newTestResolver(t, KernelLinesDisabled)
	for range 2 {
		pcs := []uint64{testCodeStart + 1, testCodeStart + testPageSize + 1}
		result := r.Symbolize(testUserPID, pcs)
		frames, err := result.Frames, result.Err
		if err != nil || len(frames) != 2 || matchedName(frames[0].Symbol) != "target" || matchedName(frames[1].Symbol) != "target" {
			t.Fatalf("two mapped libraries: %+v, %v", frames, err)
		}

		if count := r.user.(*UsymResolver).files.Len(); count != 1 {
			t.Fatalf("hard-linked library has %d cache entries", count)
		}
	}

	// A source-only PC must keep the path of the current mapping on cache hits.
	user := r.user.(*UsymResolver)
	id, value, _ := user.files.GetOldest()
	entry := value.(*elfCache)
	reader := &testLineReader{err: syscall.EIO}
	entry.lineResolver = user.lineState.open(first, func() (addr2line.LineResolver, error) { return reader, nil })
	const pc = testCodeStart + 0x40
	if got := r.Symbolize(testUserPID, []uint64{pc}); len(got.Frames) != 1 || !errors.Is(got.Frames[0].LineErr, syscall.EIO) {
		t.Fatalf("transient lookup failure: %+v", got)
	}
	reader.err = nil
	reader.result.Frames = []types.ProfileFrame{{
		File: "work.c",
		Line: 7,
	}}
	for _, lookup := range []struct {
		addr uint64
		path string
	}{{pc, "/lib-a/lib.so"}, {pc + testPageSize, "/lib-b/lib.so"}, {pc, "/lib-a/lib.so"}} {
		// The leaf and caller share one lookup PC, including on a cache hit through an alias.
		got := r.Symbolize(testUserPID, []uint64{lookup.addr, lookup.addr + 1})
		want := []types.ProfileFrame{
			{
				Name: "ELF 0x1041 [" + lookup.path + "]",
				File: "work.c",
				Line: 7,
			},
			{
				Name: "ELF 0x1040 [" + lookup.path + "]",
				File: "work.c",
				Line: 7,
			},
		}
		if frames := got.FormatBatchFrames(); !slices.Equal(frames, want) {
			t.Fatalf("alias %s: got %+v, want %+v", lookup.path, frames, want)
		}
		got.Frames[0].LineInfo.Frames[0].Line = 99
	}
	if reader.queries != 2 || user.pcBudget.entries != maxCachedPCs-1 || user.pcBudget.bytes >= maxCachedPCBytes {
		t.Fatalf("queries=%d remaining=%+v", reader.queries, user.pcBudget)
	}

	// A temporary DWARF reader can fault while the resident reader is
	// healthy. Supply its per-PC error alongside two successful lookups.
	process := user.processes[testUserPID]
	m := process.mappings.find(pc)
	pcs := []uint64{pc + 1, pc + 2, pc + 3}
	group := make([]mappedPC, len(pcs))
	for i := range pcs {
		group[i].index = i
		group[i].mapping = m
	}
	frames := make([]ResolvedFrame, len(group))
	frames[1].LineErr = errors.Join(syscall.EIO, fmt.Errorf("DWARF: %w", addr2line.ErrMappingFault))
	user.resolveMappedFile(process, group, pcs, pcs, frames)
	if len(frames[0].LineInfo.Frames) != 1 || len(frames[2].LineInfo.Frames) != 1 ||
		!errors.Is(frames[1].LineErr, addr2line.ErrMappingFault) || user.pcBudget.entries != maxCachedPCs || user.pcBudget.bytes != maxCachedPCBytes {
		t.Fatalf("faulted group: %+v, remaining budget %+v", frames, user.pcBudget)
	}

	reader.result.Frames[0].Line = 9
	next := r.Symbolize(testUserPID, []uint64{pc, pc + 2, pc + 4})
	if next.Err != nil || len(next.Frames) != 3 {
		t.Fatalf("retry after mapping fault: %+v", next)
	}
	for i := range next.Frames {
		if got := next.Frames[i].LineInfo.Frames; len(got) != 1 || got[0].Line != 9 {
			t.Fatalf("PC %#x reused stale position: %+v", next.PCs[i], got)
		}
	}

	user.files.Remove(id)
	if user.pcBudget.entries != maxCachedPCs || user.pcBudget.bytes != maxCachedPCBytes {
		t.Fatal("eviction did not refund the PC cache budget")
	}
}

func TestUsymResolveAddrFailFrames(t *testing.T) {
	const missingLib = "/usr/lib/libhuatuo-missing.so"
	for _, tc := range []struct {
		label, path, want string
		pc                uint64
	}{
		{
			label: "elf-no-sym",
			pc:    testCodeVaddr + 0x40,
		},
		{
			label: "procmap-fail",
			want:  "PC 0x90000000",
			pc:    0x90000000,
		},
		{
			label: "proc-unmapped",
			want:  "PC 0x90000000",
			pc:    0x90000000,
		},
		{
			label: "non-lib",
			want:  "PC 0x80000000",
			path:  "[heap]",
			pc:    0x80000000,
		},
		{
			label: "lib-load-fail",
			want:  "PC 0x70001000 [" + missingLib + "]",
			path:  missingLib,
			pc:    testCodeStart,
		},
		{
			label: "lib-no-sym",
			want:  "ELF 0x1040 [" + testLibrary + "]",
			path:  testLibrary,
			pc:    testCodeStart + 0x40,
		},
	} {
		t.Run(tc.label, func(t *testing.T) {
			p := setupMappedProcess(t)
			switch tc.label {
			case "elf-no-sym":
				tc.path, tc.want = p.exe, "ELF 0x1040 ["+p.exe+"]"
				fallthrough
			case "proc-unmapped":
				p.mapCode(t, p.exe, p.exe, testCodeVaddr)
			case "procmap-fail": // Leave the executable present and maps absent.
			case "non-lib":
				mustWriteFile(t, filepath.Join(p.dir, "maps"), testHeapMap)
			case "lib-load-fail":
				p.mapCode(t, p.exe, missingLib, testCodeStart)
			case "lib-no-sym":
				backing := filepath.Join(p.root, testLibrary)
				writeMappedTestELF(t, backing, elf.ET_DYN)
				p.mapCode(t, backing, testLibrary, testCodeStart)
			}
			r := newTestResolver(t, KernelLinesDisabled)
			result := r.Symbolize(testUserPID, []uint64{tc.pc})
			f, err := result.Frames, result.Err
			if err != nil || len(f) != 1 || f[0].Symbol != nil || f[0].LineErr == nil {
				t.Fatalf("structured failure: %v, %v", f, err)
			}

			var failure *userSymbolError
			if !errors.As(f[0].SymbolErr, &failure) || failure.reason != tc.label || failure.path != tc.path {
				t.Errorf("failure = %v, want reason %q, path %q", f[0].SymbolErr, tc.label, tc.path)
			}
			if got := f[0].formatName(tc.pc); got != tc.want {
				t.Errorf("fallback = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUserStackAddressFallback(t *testing.T) {
	p := setupMappedProcess(t)
	const path = "/usr/lib/插件  a\tb;\\x3b\x01\xff\xfe.so \r"
	const printedPath = `[/usr/lib/插件  a\tb\x3b\\x3b\x01\xff\xfe.so \r]`
	backing := filepath.Join(p.root, path)
	writeMappedTestELF(t, backing, elf.ET_DYN)
	p.mapCode(t, backing, path, testCodeStart)

	// At +0x100 only the call site is inside PT_LOAD. At +0x101 neither
	// address is covered. Both callers must display the sampled runtime PC.
	pcs := []uint64{testCodeStart, testCodeStart + 0x41, testCodeStart + 0x100, testCodeStart + 0x101}
	want := []types.ProfileFrame{
		{Name: "PC 0x70001101 " + printedPath},
		{Name: "PC 0x70001100 " + printedPath},
		{Name: "ELF 0x1041 " + printedPath},
		{Name: "target"},
	}
	r := newTestResolver(t, KernelLinesDisabled)
	for range 2 {
		result := r.Symbolize(testUserPID, pcs)
		frames, err := result.Frames, result.Err
		if err != nil || len(frames) != len(pcs) {
			t.Fatalf("resolve stack: %+v, %v", frames, err)
		}
		if got := result.FormatBatchFrames(); !slices.Equal(got, want) {
			t.Errorf("root first: %+v, want %+v", got, want)
		}
		if got := result.FormatAllFrames(); !slices.Equal(got, want) {
			t.Errorf("expanded: %+v, want %+v", got, want)
		}
		if !frames[2].IsCacheable() || frames[3].IsCacheable() {
			t.Errorf("display fallback changed lookup eligibility: %+v", frames[2:])
		}
		for i, name := range []string{"ELF 0x1041", "PC 0x70001100", "PC 0x70001101"} {
			got := formatFrames(pcs[i+1:i+2], frames[i+1:i+2], 1, 256+2*len(name))
			if len(got) != 1 || got[0].Name != name {
				t.Errorf("limited text: %+v, want %s", got, name)
			}
		}
	}
	// An adjacent segment in the file can have a noncontiguous virtual address.
	_, value, _ := r.user.(*UsymResolver).files.GetOldest()
	entry := value.(*elfCache)
	entry.loadSegments = append(entry.loadSegments, elf.ProgHeader{
		Off:    testMapOffset + testCodeVaddr%testPageSize + 0x100,
		Vaddr:  testCodeVaddr + testPageSize + 0x100,
		Filesz: 1,
	})
	event := r.Symbolize(testUserPID, pcs[:3]).FormatFramesByPC()
	if len(event) != 3 || len(event[2]) != 1 || event[2][0] != want[1] {
		t.Errorf("caller across ELF address gap: %+v, want %+v", event, want[1])
	}
}

func TestMissingSymbolDisplaysMappedAddress(t *testing.T) {
	pcs := []uint64{testLoadBase, testLoadBase + 0x40}
	hits := make([]ResolvedFrame, len(pcs))
	for i, pc := range pcs {
		mapped := mappedPC{
			mapping: &procfs.ProcMap{Pathname: "/new/lib.so"},
			elfPC:   pc - testLoadBase,
		}
		hits[i].SymbolErr = mapped.symbolLookupError("lib-no-sym", nil)
		hits[i].LineInfo.Frames = []types.ProfileFrame{{
			File: "main.c",
			Line: 7,
		}}
	}
	for i, name := range []string{"ELF 0x0 [/new/lib.so]", "ELF 0x40 [/new/lib.so]"} {
		want := []types.ProfileFrame{{
			Name: name,
			File: "main.c",
			Line: 7,
		}}
		if got := hits[i].appendFrames(nil, pcs[i]); !slices.Equal(got, want) {
			t.Fatalf("remapped line: %+v, want %+v", got, want)
		}
	}

	// The path alone fits, but the sampled location takes precedence.
	want := []types.ProfileFrame{{
		Name: "ELF 0x40",
		File: "main.c",
		Line: 7,
	}}
	if got := formatFrames(pcs[1:], hits[1:], 1, 256+2*24); !slices.Equal(got, want) {
		t.Errorf("limited remapped line: %+v, want %+v", got, want)
	}

	hits[0].LineInfo.Frames[0].Name = "source_function"
	if name := hits[0].formatName(testLoadBase); name != "source_function" {
		t.Fatalf("lost source name: %q", name)
	}
}

func TestUsymResolverCachesMappingsForOneTask(t *testing.T) {
	for _, change := range []string{"exit", "exec", "replaced-library", "remapped"} {
		t.Run(change, func(t *testing.T) {
			p := setupMappedProcess(t)
			lib := filepath.Join(p.root, testLibrary)
			writeMappedTestELF(t, lib, elf.ET_DYN)
			p.mapCode(t, lib, testLibrary, testCodeStart)
			r := newTestResolver(t, KernelLinesDisabled)
			pcs := []uint64{testCodeStart + 2}
			result := r.Symbolize(testUserPID, pcs)
			live, err := result.Frames, result.Err
			if err != nil || len(live) != 1 || live[0].Symbol == nil || live[0].Symbol.Name != "target" || live[0].Offset != 2 {
				t.Fatalf("live: %v, %v", live, err)
			}
			switch change {
			case "exit":
				if err := os.RemoveAll(p.dir); err != nil {
					t.Fatal(err)
				}
			case "exec":
				// Replace the proc exe link and remove the previous library from maps.
				if err := os.Remove(filepath.Join(p.dir, "exe")); err != nil {
					t.Fatal(err)
				}
				next := p.exe + ".next"
				writeMappedTestELF(t, next, elf.ET_EXEC)
				mustSymlink(t, next, filepath.Join(p.dir, "exe"))
				p.mapCode(t, next, next, testCodeVaddr)
			case "replaced-library":
				// The same pathname now opens a different inode from the mapped one.
				writeMappedTestELF(t, lib+".next", elf.ET_DYN)
				if err := os.Rename(lib+".next", lib); err != nil {
					t.Fatal(err)
				}
			case "remapped":
				p.mapCode(t, lib, testLibrary, testCodeStart+testPageSize)
			}
			// A second PC exercises the retained file as well as the PC cache.
			pcs = append(pcs, testCodeStart+17)
			after, err := r.user.symbolize(testUserPID, pcs, pcs)
			if err != nil || len(after) != 2 || after[0].Symbol == nil || *after[0].Symbol != *live[0].Symbol || after[0].Offset != 2 ||
				matchedName(after[1].Symbol) != "otherx" || after[1].Offset != 1 {
				t.Fatalf("cached snapshot: %+v, %v", after, err)
			}
			for i := range after {
				if after[i].SymbolErr != nil || after[i].LineErr == nil || len(after[i].LineInfo.Frames) != 0 {
					t.Errorf("cached frame %d: %+v", i, after[i])
				}
			}

			if err := r.Close(); err != nil {
				t.Fatal(err)
			}

			next := newTestResolver(t, KernelLinesDisabled)
			fresh, err := next.user.symbolize(testUserPID, pcs, pcs)
			if err != nil || len(fresh) != len(pcs) {
				t.Fatalf("new task: %+v, %v", fresh, err)
			}
			for i := range fresh {
				if fresh[i].Symbol != nil || fresh[i].SymbolErr == nil || len(fresh[i].LineInfo.Frames) != 0 || fresh[i].LineErr == nil {
					t.Errorf("new task reused old frame %d: %+v", i, fresh[i])
				}
			}
		})
	}
}

func TestUsymResolverDiscoversNewMappings(t *testing.T) {
	p := setupMappedProcess(t)
	p.writeStat(t, 0)
	lib := filepath.Join(p.root, testLibrary)
	writeMappedTestELF(t, lib, elf.ET_DYN)
	library := func(pc uint64) string {
		return testMapLine(t, lib, testLibrary, pc, testMapOffset, "r-xp")
	}
	const mainPC = uint64(testCodeStart + 1)
	low, high := mainPC-testPageSize, mainPC+testPageSize
	const anonymous = uint64(0x80000000)
	maps := filepath.Join(p.dir, "maps")
	mainMap := testMapLine(t, p.exe, p.exe, mainPC, testMapOffset, "r-xp")
	mustWriteFile(t, maps, mainMap+fmt.Sprintf("%x-%x rw-p 00000000 00:00 0\n", anonymous, anonymous+testPageSize))
	r := newTestResolver(t, KernelLinesDisabled)
	user := r.user.(*UsymResolver)
	query := func(pcs ...uint64) []ResolvedFrame {
		t.Helper()
		frames, err := user.symbolize(testUserPID, pcs, pcs)
		if err != nil || len(frames) != len(pcs) {
			t.Fatalf("resolve %x: %+v, %v", pcs, frames, err)
		}
		return frames
	}
	if got := query(mainPC); matchedName(got[0].Symbol) != "target" {
		t.Fatalf("initial executable: %+v", got)
	}
	process := user.processes[testUserPID]
	original := process.mappings.find(mainPC)
	if err := os.Remove(maps); err != nil {
		t.Fatal(err)
	}
	missing := query(low, high, mainPC, anonymous)
	if matchedName(missing[2].Symbol) != "target" || missing[3].SymbolErr == nil || errors.Is(missing[3].SymbolErr, os.ErrNotExist) {
		t.Fatalf("maps failure affected known ranges: %+v", missing)
	}
	for i, pc := range []uint64{low, high} {
		f := &missing[i]
		if !errors.Is(f.SymbolErr, os.ErrNotExist) || !errors.Is(f.LineErr, os.ErrNotExist) || f.IsCacheable() || f.formatName(pc) != fmt.Sprintf("PC %#x", pc) {
			t.Fatalf("missing PC %#x: %+v", pc, f)
		}
	}

	// The PC is in a gap, but the new range extends into an old anonymous page.
	overlapPC := anonymous - testPageSize + testCodeVaddr%testPageSize
	overlap := strings.Replace(library(overlapPC), fmt.Sprintf("-%x ", anonymous), fmt.Sprintf("-%x ", anonymous+testPageSize), 1)
	unused, extra := low-testPageSize, high+testPageSize
	mustWriteFile(t, maps, library(unused)+library(low)+mainMap+library(high)+library(extra)+overlap)
	user.mappingCount = maxCachedMappings - 2
	got := query(overlapPC, high, mainPC, low, extra)
	if got[0].SymbolErr == nil || got[4].SymbolErr == nil || user.mappingCount != maxCachedMappings ||
		len(process.mappings) != 4 || process.mappings.find(mainPC) != original || process.mappings.find(unused) != nil {
		t.Fatalf("unexpected mapping admission: %+v, count %d", got, user.mappingCount)
	}
	for i := 1; i <= 3; i++ {
		if matchedName(got[i].Symbol) != "target" || got[i].Offset != 1 {
			t.Fatalf("retried frame %d: %+v", i, got[i])
		}
	}
}

func TestUsymResolverRequiresSameProcessForNewMappings(t *testing.T) {
	for _, tc := range []struct{ change, missing string }{
		{"missing-initial-stat", ""},
		{"pid-reuse", ""},
		{"pid-reuse", "exe"},
		{"exec", ""},
		{"exec", "stat"},
		{"unchanged", "stat"},
		{"unchanged", "exe"},
	} {
		name := tc.change
		if tc.missing != "" {
			name += "-without-" + tc.missing
		}
		t.Run(name, func(t *testing.T) {
			p := setupMappedProcess(t)
			if tc.change != "missing-initial-stat" {
				p.writeStat(t, 0)
			}
			p.mapCode(t, p.exe, p.exe, testCodeStart)
			r := newTestResolver(t, KernelLinesDisabled)
			first := r.Symbolize(testUserPID, []uint64{testCodeStart})
			if first.Err != nil || len(first.Frames) != 1 || matchedName(first.Frames[0].Symbol) != "target" {
				t.Fatalf("initial executable: %+v", first)
			}
			switch tc.change {
			case "missing-initial-stat":
				p.writeStat(t, 0)
			case "pid-reuse":
				p.writeStat(t, 1)
			case "exec":
				writeMappedTestELF(t, p.exe+".next", elf.ET_EXEC)
				if err := os.Rename(p.exe+".next", p.exe); err != nil {
					t.Fatal(err)
				}
			}
			if tc.missing != "" {
				if err := os.Remove(filepath.Join(p.dir, tc.missing)); err != nil {
					t.Fatal(err)
				}
			}
			late := testCodeStart + testPageSize
			p.mapCode(t, p.exe, p.exe, late)
			user := r.user.(*UsymResolver)
			if tc.change == "missing-initial-stat" || tc.change == "unchanged" {
				next := r.Symbolize(testUserPID, []uint64{late, testCodeStart + 1})
				if next.Err != nil || len(next.Frames) != 2 || next.Frames[0].SymbolErr == nil || next.Frames[0].IsCacheable() ||
					matchedName(next.Frames[1].Symbol) != "target" || user.mappingCount != 1 {
					t.Fatalf("unexpected snapshot change: %+v", next)
				}
				if tc.missing != "" && !errors.Is(next.Frames[0].SymbolErr, os.ErrNotExist) {
					t.Fatalf("lost identity read error: %v", next.Frames[0].SymbolErr)
				}
				return
			}
			for _, pcs := range [][]uint64{{late, testCodeStart + 1}, {testCodeStart, late + 1}} {
				next := r.Symbolize(testUserPID, pcs)
				if next.Err != nil || len(next.Frames) != len(pcs) || user.mappingCount != 1 || user.firstGroup[0].mapping != nil {
					t.Fatalf("unexpected state after identity change: %+v", next)
				}
				for i, pc := range pcs {
					f := &next.Frames[i]
					if !errors.Is(f.SymbolErr, ErrSampleIdentityUnavailable) || !errors.Is(f.LineErr, ErrSampleIdentityUnavailable) ||
						f.IsCacheable() || f.formatName(next.PCs[i]) != fmt.Sprintf("PC %#x", pc) {
						t.Fatalf("expected raw PC %#x and identity error, got %+v", pc, f)
					}
					if tc.missing != "" && !errors.Is(f.SymbolErr, os.ErrNotExist) {
						t.Fatalf("lost %s read error: %v", tc.missing, f.SymbolErr)
					}
				}
			}
			cached := r.Symbolize(testUserPID, []uint64{testCodeStart})
			if cached.Err != nil || len(cached.Frames) != 1 || matchedName(cached.Frames[0].Symbol) != "target" {
				t.Fatalf("lost original snapshot: %+v", cached)
			}
		})
	}
}

func TestUsymResolverUnknownPID(t *testing.T) {
	setupTempProcRoot(t)
	r := newTestResolver(t, KernelLinesDisabled)
	result := r.Symbolize(99999998, []uint64{0x400100})
	frames, err := result.Frames, result.Err
	if err != nil || len(frames) != 1 {
		t.Fatalf("missing PID: %+v, %v", frames, err)
	}

	f := &frames[0]
	if f.formatName(0x400100) != "PC 0x400100" || !errors.Is(f.SymbolErr, os.ErrNotExist) || !errors.Is(f.LineErr, ErrSampleIdentityUnavailable) {
		t.Errorf("missing PID: %+v", f)
	}
}

// Use real process mappings and independent source positions from the Go
// runtime and GNU addr2line. Only the mixed Go/C fixture needs cgo.
func TestSymbolizeMappedExecutables(t *testing.T) {
	t.Setenv("LC_ALL", "C") // GNU addr2line translates the discriminator annotation.
	work := t.TempDir()
	src, err := filepath.Abs("../../integration/testdata")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"cc", "nm", "addr2line"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("source comparison requires %s: %v", tool, err)
		}
	}
	compile := func(name string, flags ...string) {
		t.Helper()
		flags = append(flags, filepath.Join(src, "test_profiler_callchain.user.c"), "-ldl", "-o", filepath.Join(work, name))
		if out, err := exec.CommandContext(t.Context(), "cc", flags...).CombinedOutput(); err != nil {
			t.Fatalf("compile %s: %v: %s", name, err, out)
		}
	}
	compile("native-exec", "-DREPORT_PCS", "-gdwarf-4", "-gz=none", "-O0", "-fno-pie", "-no-pie")
	compile("native-pie", "-DREPORT_PCS", "-gdwarf-4", "-O0", "-fPIE", "-pie")
	compile("libfixture.so", "-gdwarf-4", "-O0", "-DFIXTURE_LIB", "-shared", "-fPIC")
	compile("libinline.so", "-gdwarf-4", "-O2", "-DFIXTURE_INLINE", "-shared", "-fPIC")
	compile("inline.o", "-gdwarf-4", "-O2", "-DFIXTURE_INLINE", "-c", "-fPIC")
	compile("libnolines.so", "-g0", "-O0", "-DFIXTURE_LIB", "-shared", "-fPIC")

	for _, fixture := range []struct {
		name string
		typ  elf.Type
	}{
		{
			name: "native-exec",
			typ:  elf.ET_EXEC,
		},
		{
			name: "native-pie",
			typ:  elf.ET_DYN,
		},
		{
			name: "libfixture.so",
			typ:  elf.ET_DYN,
		},
	} {
		image, err := elf.Open(filepath.Join(work, fixture.name))
		if err != nil {
			t.Fatal(err)
		}
		if err := image.Close(); err != nil {
			t.Fatal(err)
		}
		if image.Type != fixture.typ {
			t.Fatalf("%s type = %v, want %v", fixture.name, image.Type, fixture.typ)
		}
	}

	for _, name := range []string{"native-exec", "native-pie", "go-normal", "go-no-debug", "go-stripped"} {
		t.Run(name, func(t *testing.T) {
			if strings.HasPrefix(name, "go-") {
				// The shared library reports its own PC at load time. Link it only
				// for this test so the sampling workload still builds without cgo.
				ldflags := "-linkmode=external -extldflags=-Wl,--no-as-needed,./libfixture.so"
				if name == "go-stripped" {
					ldflags += " -s -w"
				} else {
					// Include native code in the Go executable itself, in addition to the DSO.
					ldflags += ",./inline.o"
					if name == "go-no-debug" {
						ldflags += ",--strip-debug"
					}
				}
				build := exec.CommandContext(t.Context(), "go", "build", "-ldflags="+ldflags,
					"-o", name, filepath.Join(src, "test_profiling_workload.go"))
				build.Dir = work
				build.Env = append(os.Environ(), "CGO_ENABLED=1")
				if out, err := build.CombinedOutput(); err != nil {
					t.Fatalf("build %s: %v: %s", name, err, out)
				}
			}
			if err := runSourceFixture(work, name); err != nil {
				t.Fatal(err)
			}
			switch {
			case name == "native-exec" && runtime.GOARCH == "amd64":
				checkMappedFileChanges(t, filepath.Join(work, name), "f3")
			case name == "go-normal":
				checkMappedFileChanges(t, filepath.Join(work, name), "main.hotLoop")
			}
		})
	}
}

func checkMappedFileChanges(t *testing.T, path, function string) {
	t.Helper()
	pc, err := linkAddress(path, function)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := openELFFixture(t, data).Section(".text")
	if text == nil || pc < text.Addr || pc-text.Addr >= text.Size {
		t.Fatalf("%s at %#x outside .text", function, pc)
	}
	// Only mutate a private copy. Keep a link to the mapped inode after replacement.
	p := setupMappedProcess(t)
	if err := os.WriteFile(p.exe, data, 0o600); err != nil {
		t.Fatal(err)
	}
	original := p.exe + ".original"
	if err := os.Link(p.exe, original); err != nil {
		t.Fatal(err)
	}
	offset := text.Offset + (pc - text.Addr)
	mustWriteFile(t, filepath.Join(p.dir, "maps"), testMapLine(t, p.exe, p.exe, pc, offset-offset%testPageSize, "r-xp"))
	r := newTestResolver(t, KernelLinesDisabled)
	user := r.user.(*UsymResolver)
	budget := user.pcBudget
	lookup := func(addr uint64) ResolvedFrame {
		t.Helper()
		stack := r.Symbolize(testUserPID, []uint64{addr})
		if stack.Err != nil || len(stack.Frames) != 1 || stack.NewMappingFault {
			t.Fatalf("resolve %#x: %+v", addr, stack)
		}
		return stack.Frames[0]
	}

	if f := lookup(pc); f.LineErr != nil || len(f.LineInfo.Frames) == 0 {
		t.Fatalf("initial lookup: %+v", f)
	}
	mustWriteFile(t, p.exe+".next", "")
	if err := os.Rename(p.exe+".next", p.exe); err != nil {
		t.Fatal(err)
	}
	if f := lookup(pc + 1); f.LineErr != nil || len(f.LineInfo.Frames) == 0 || user.lineState.readerSlots != 1 || user.pcBudget.entries != budget.entries-2 {
		t.Fatalf("lookup after replacement: %+v, remaining budget %+v", f, user.pcBudget)
	}
	if err := os.Truncate(original, 0); err != nil {
		t.Fatal(err)
	}

	// Only the first fault invalidates other stacks. A bad leaf must
	// not hide the fault in a later caller.
	fault := r.Symbolize(testUserPID, []uint64{1, pc + 3})
	if !fault.NewMappingFault || len(fault.Frames) != 2 || !errors.Is(fault.Frames[1].LineErr, addr2line.ErrMappingFault) {
		t.Fatalf("first fault after truncation: %+v", fault)
	}

	// Replay the saved failure and revisit a previously cached PC.
	for _, addr := range []uint64{pc + 2, pc + 2, pc} {
		f := lookup(addr)
		if !errors.Is(f.LineErr, addr2line.ErrMappingFault) || len(f.LineInfo.Frames) != 0 ||
			f.IsCacheable() || user.lineState.readerSlots != 0 || user.pcBudget != budget {
			t.Fatalf("PC %#x after truncation: %+v, reader slots %d, budget %+v", addr, f, user.lineState.readerSlots, user.pcBudget)
		}
		if name := f.formatName(addr); name != function && name != fmt.Sprintf("ELF %#x [%s]", addr, p.exe) {
			t.Fatalf("PC %#x after truncation displayed as %q", addr, name)
		}
	}
}

type expectedSourceFrame struct {
	pc, offset uint64
	name       string // physical ELF symbol, empty for an unknown or stripped PC
	location   string // innermost source position, empty when unavailable
	goFunction string
	inlineRows []string
}

func linkAddress(path, function string) (uint64, error) {
	out, err := exec.Command("nm", "-n", path).Output()
	if err != nil {
		return 0, err
	}
	for _, row := range strings.Split(string(out), "\n") {
		f := strings.Fields(row)
		if len(f) == 3 && f[2] == function {
			return strconv.ParseUint(f[0], 16, 64)
		}
	}
	return 0, fmt.Errorf("GNU nm found no %s in %s", function, path)
}

// GNU addr2line can distinguish instructions on the same source line.
// ProfileFrame records the file and line, so ignore only this trailing annotation.
var discriminatorSuffix = regexp.MustCompile(` \(discriminator \d+\)$`)

func addr2lineLocation(row string) (string, bool) {
	location := discriminatorSuffix.ReplaceAllString(row, "")
	return location, location != "" && location != "??:0" && location != "??:?"
}

func nativeReference(path, function string, entry, offset uint64) (expectedSourceFrame, error) {
	start, err := linkAddress(path, function)
	if err != nil {
		return expectedSourceFrame{}, err
	}
	pc := fmt.Sprintf("%#x", start+offset)
	out, err := exec.Command("addr2line", "-e", path, pc).Output()
	if err != nil {
		return expectedSourceFrame{}, err
	}
	location, ok := addr2lineLocation(strings.TrimSpace(string(out)))
	if !ok {
		return expectedSourceFrame{}, fmt.Errorf("GNU addr2line found no location for %s in %s", pc, path)
	}
	return expectedSourceFrame{
		pc:       entry + offset,
		offset:   offset,
		name:     function,
		location: location,
	}, nil
}

func inlineReference(path string, runtimePC uint64) (expectedSourceFrame, error) {
	pc, err := linkAddress(path, "inline_fixture_pc")
	if err != nil {
		return expectedSourceFrame{}, err
	}
	start, err := linkAddress(path, "inline_outer")
	if err != nil {
		return expectedSourceFrame{}, err
	}
	out, err := exec.Command("addr2line", "-f", "-i", "-e", path, fmt.Sprintf("%#x", pc)).Output()
	if err != nil {
		return expectedSourceFrame{}, err
	}
	rows := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(rows) != 6 || rows[0] != "inline_leaf" || rows[2] != "inline_middle" || rows[4] != "inline_outer" || pc < start {
		return expectedSourceFrame{}, fmt.Errorf("expected three nested inline frames from GNU addr2line, got %q", out)
	}
	for i := 1; i < len(rows); i += 2 {
		location, ok := addr2lineLocation(rows[i])
		if !ok {
			return expectedSourceFrame{}, fmt.Errorf("GNU addr2line found no location for %s at %#x in %s", rows[i-1], pc, path)
		}
		rows[i] = filepath.Clean(location)
	}
	return expectedSourceFrame{
		pc:         runtimePC,
		offset:     pc - start,
		name:       "inline_outer",
		location:   rows[1],
		inlineRows: rows,
	}, nil
}

func verifySourceBatch(r *Resolver, pid uint32, want []expectedSourceFrame) error {
	pcs := make([]uint64, len(want))
	for i := range want {
		pcs[i] = want[i].pc
	}
	// A caller reports the return address. Replaying the same instructions
	// as callers must preserve the exact-PC results, including inline frames.
	stack := make([]uint64, len(pcs)+2)
	copy(stack, pcs)
	stack[len(pcs)+1] = 0x1234
	for i := 1; i < len(want); i++ {
		stack[i]++
	}
	for query := 0; query < 3; query++ {
		var frames []ResolvedFrame
		var err error
		if query == 2 {
			result := r.Symbolize(pid, stack)
			frames, err = result.Frames, result.Err
		} else {
			frames, err = r.user.symbolize(pid, pcs, pcs)
		}
		if err != nil {
			return fmt.Errorf("resolve source batch: %w", err)
		}
		if len(frames) != len(want) {
			return fmt.Errorf("expected %d frames, got %d", len(want), len(frames))
		}
		for i := range want {
			w, frame := &want[i], &frames[i]
			if w.name == "" {
				if frame.Symbol != nil || frame.SymbolErr == nil {
					return fmt.Errorf("frame %d unexpectedly resolved a physical symbol", i)
				}
			} else if frame.SymbolErr != nil {
				return fmt.Errorf("frame %d at PC %#x resolving %q: %w", i, w.pc, w.name, frame.SymbolErr)
			} else if frame.Symbol == nil || frame.Symbol.Name != w.name || frame.Offset != w.offset {
				return fmt.Errorf("frame %d at PC %#x got symbol %v offset %d, want %q offset %d", i, w.pc, frame.Symbol, frame.Offset, w.name, w.offset)
			}
			// Native DWARF requires x86-64. Go pclntab remains independent.
			if w.location == "" || (runtime.GOARCH != "amd64" && w.goFunction == "") {
				if frame.LineErr == nil || len(frame.LineInfo.Frames) != 0 {
					return fmt.Errorf("frame %d unexpectedly resolved a source location", i)
				}
				name := w.name
				if name == "" {
					name = fmt.Sprintf("PC %#x", w.pc)
				}
				output := frame.appendFrames(nil, w.pc)
				if len(output) != 1 || output[0].Name != name || output[0].File != "" || output[0].Line != 0 {
					return fmt.Errorf("frame %d fallback = %+v, want only %q", i, output, name)
				}
				continue
			}
			if frame.LineErr != nil {
				return fmt.Errorf("frame %d at PC %#x resolving source location: %w", i, w.pc, frame.LineErr)
			}
			if len(frame.LineInfo.Frames) == 0 {
				return fmt.Errorf("frame %d at PC %#x missing source location", i, w.pc)
			}
			switch {
			case w.goFunction != "":
				if len(frame.LineInfo.Frames) != 1 || frame.LineInfo.FullChain || !errors.Is(frame.LineInfo.Fallback, addr2line.ErrNoInlineInfo) {
					return fmt.Errorf("frame %d expected one Go source position, got %+v", i, frame.LineInfo)
				}
			case w.inlineRows != nil:
				var rows []string
				for _, logical := range frame.LineInfo.Frames {
					rows = append(rows, logical.Name, fmt.Sprintf("%s:%d", filepath.Clean(logical.File), logical.Line))
				}
				if !frame.LineInfo.FullChain || frame.LineInfo.Fallback != nil || !slices.Equal(rows, w.inlineRows) {
					return fmt.Errorf("frame %d got inline chain %q, want %q", i, rows, w.inlineRows)
				}
			}
			line := frame.LineInfo.Frames[0]
			got := fmt.Sprintf("%s:%d", filepath.Clean(line.File), line.Line)
			if got != filepath.Clean(w.location) || (w.goFunction != "" && line.Name != w.goFunction) {
				return fmt.Errorf("frame %d got %q %q, want %q %q", i, line.Name, got, w.goFunction, w.location)
			}
		}
	}
	for _, empty := range [][]uint64{nil, {0, 123}} {
		result := r.Symbolize(pid, empty)
		frames, err := result.Frames, result.Err
		if err != nil {
			return fmt.Errorf("resolve empty stack: %w", err)
		}
		if len(frames) != 0 {
			return fmt.Errorf("empty stack returned %d frames", len(frames))
		}
	}
	if err := r.Symbolize(pid, make([]uint64, unix.PERF_MAX_STACK_DEPTH+1)).Err; err == nil {
		return errors.New("accepted oversized stack")
	}
	return nil
}

// The child owns all mappings until stdin closes. Addresses come from its
// function pointers; GNU tools independently obtain link-time source lines.
func runSourceFixture(work, binary string) (err error) {
	isGo := strings.HasPrefix(binary, "go-")
	lib := filepath.Join(work, "libfixture.so")
	libraries := []string{lib}
	target := filepath.Join(work, binary)
	var child *exec.Cmd
	if isGo {
		child = exec.Command(target, "-report-pc")
		child.Dir = work
	} else {
		libraries = append(libraries, filepath.Join(work, "libnolines.so"), filepath.Join(work, "libinline.so"))
		child = exec.Command(target, libraries...)
	}
	child.Stderr = os.Stderr
	input, err := child.StdinPipe()
	if err != nil {
		return err
	}
	output, err := child.StdoutPipe()
	if err != nil {
		return err
	}
	if err := child.Start(); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, input.Close(), child.Wait())
	}()
	defer func() { err = errors.Join(err, checkFixtureResources(append([]string{target}, libraries...))) }()
	pid := uint32(child.Process.Pid)
	reports := bufio.NewReader(output)
	line, err := reports.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read fixture address report: %w", err)
	}

	var entryPC, dsoPC uint64
	var want []expectedSourceFrame
	var beforeLoad *Resolver
	if isGo {
		var name, file string
		var first, second int
		_, err = fmt.Sscanf(line, "%v %v %s %q %d %d", &dsoPC, &entryPC, &name, &file, &first, &second)
		if err != nil {
			return err
		}
		if name != "main.hotLoop" || filepath.Base(file) != "test_profiling_workload.go" || first <= 0 || second <= 0 {
			return fmt.Errorf("invalid Go reference %q", line)
		}
		physical := name
		if binary == "go-stripped" {
			physical = ""
		}
		for offset, n := range []int{first, second} {
			want = append(want, expectedSourceFrame{
				pc:         entryPC + uint64(offset),
				offset:     uint64(offset),
				name:       physical,
				location:   fmt.Sprintf("%s:%d", file, n),
				goFunction: name,
			})
		}
		if binary != "go-stripped" {
			// Use the input object as an independent reference. GNU addr2line
			// cannot always read the combined Go and C debug sections.
			pc, err := linkAddress(target, "inline_fixture_pc")
			if err != nil {
				return err
			}
			goPC, err := linkAddress(target, name)
			if err != nil {
				return err
			}
			object := filepath.Join(work, "inline.o")
			inlined, err := inlineReference(object, pc+(entryPC-goPC))
			if err != nil {
				return err
			}
			next, err := nativeReference(object, "inline_outer", inlined.pc-inlined.offset, inlined.offset+1)
			if err != nil {
				return err
			}
			if binary == "go-no-debug" {
				inlined.location = ""
				inlined.inlineRows = nil
				next.location = ""
			}
			want = append(want, inlined, next, inlined)
		}
	} else {
		if _, err := fmt.Fscan(strings.NewReader(line), &entryPC); err != nil {
			return err
		}
		beforeLoad = NewResolver(KernelLinesDisabled)
		defer func() { err = errors.Join(err, beforeLoad.Close()) }()
		first := beforeLoad.Symbolize(pid, []uint64{entryPC})
		if first.Err != nil || len(first.Frames) != 1 || matchedName(first.Frames[0].Symbol) != "f3" {
			return fmt.Errorf("resolve f3 before dlopen: %+v", first)
		}
		if _, err := input.Write([]byte{'\n'}); err != nil {
			return err
		}
		line, err = reports.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read library address report: %w", err)
		}
		var badPC, inlinePC uint64
		if _, err := fmt.Fscan(strings.NewReader(line), &dsoPC, &badPC, &inlinePC); err != nil {
			return err
		}
		for _, offset := range []uint64{0, 1} {
			frame, err := nativeReference(target, "f3", entryPC, offset)
			if err != nil {
				return err
			}
			want = append(want, frame)
		}
		inlined, err := inlineReference(libraries[2], inlinePC)
		if err != nil {
			return err
		}
		want = append(want, expectedSourceFrame{
			pc:   badPC,
			name: "fixture_lib",
		}, inlined)
	}
	shared, err := nativeReference(lib, "fixture_lib", dsoPC, 1)
	if err != nil {
		return err
	}
	want = append(want, shared, expectedSourceFrame{pc: 1}, want[0], shared)
	if beforeLoad != nil {
		if err := verifySourceBatch(beforeLoad, pid, want); err != nil {
			return fmt.Errorf("after dlopen: %w", err)
		}
	}
	for _, mode := range []KernelLineMode{KernelLinesDisabled, KernelLinesOnly, KernelLinesWithInline} {
		r := NewResolver(mode)
		batchErr := verifySourceBatch(r, pid, want)
		if err := errors.Join(batchErr, r.Close()); err != nil {
			return fmt.Errorf("line mode %d: %w", mode, err)
		}
		if err := r.Symbolize(pid, []uint64{entryPC}).Err; err == nil {
			return errors.New("closed resolver accepted a stack")
		} else if !errors.Is(err, ErrResolverClosed) {
			return fmt.Errorf("unexpected error from closed resolver: %w", err)
		}
	}
	return nil
}

// All mmap-backed readers for these files belong to the now-closed resolvers.
func checkFixtureResources(paths []string) error {
	mappings, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return err
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, path := range paths {
		if bytes.Contains(mappings, []byte(path+"\n")) {
			return fmt.Errorf("retained mapping of %s", path)
		}
		for _, fd := range fds {
			target, err := os.Readlink("/proc/self/fd/" + fd.Name())
			if err == nil && target == path {
				return fmt.Errorf("retained descriptor for %s", path)
			}
		}
	}
	return nil
}
