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

func setTestXfsMounts(t *testing.T, xfsMounts []string) {
	t.Helper()
	originalMounts := mounts
	originalInited := mountsInited

	mounts = append([]string{}, xfsMounts...)
	mountsInited = true

	t.Cleanup(func() {
		mounts = originalMounts
		mountsInited = originalInited
	})
}

// setupHostProcessProcFS keeps symbol tests on the host path while supporting
// callers that inspect the mount namespace independently.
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
	setTestXfsMounts(t, []string{"/"})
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

func TestUsymResolverDisplayName(t *testing.T) {
	if got := demangleSymbolName("_ZN5doris6Thread16supervise_threadEPv", 1024); got != "doris::Thread::supervise_thread(void*)" {
		t.Fatalf("display name: %q", got)
	}
	data := readELFFixture(t, "symbols64.elf")
	file := openELFFixture(t, data)
	names := file.Sections[file.SectionByType(elf.SHT_SYMTAB).Link]
	offset := names.Offset + 1
	copy(data[offset:], "_Z1fv\x00")
	state := newELFSymbolParseState(DefaultELFSymbolLimits())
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
	r := newTestResolver(t, UserLinesOnly)
	pcs := []uint64{testCodeVaddr + 1}

	// A non-PIE executable has fixed link addresses even without maps.
	frames, err := r.Symbolize(testUserPID, pcs)
	if err != nil || len(frames) != 1 || frames[0].PhysicalName(pcs[0]) != "target" ||
		frames[0].SymbolErr != nil || !errors.Is(frames[0].LineErr, os.ErrNotExist) {
		t.Fatalf("executable without maps: %+v, %v", frames, err)
	}

	p.mapCode(t, p.exe, p.exe, testCodeStart)
	pcs[0] = testCodeStart + 17
	frames, err = r.Symbolize(testUserPID, pcs)
	if err != nil || len(frames) != 1 || frames[0].PhysicalName(pcs[0]) != "otherx" || frames[0].Offset != 1 {
		t.Fatalf("retried executable mapping: %+v, %v", frames, err)
	}
}

func TestUsymResolverLoadELFCaches(t *testing.T) {
	t.Run("dynsym-hit-after-symtab-failure", func(t *testing.T) {
		p := setupMappedProcess(t)
		p.mapCode(t, p.exe, p.exe, testCodeStart)
		r := newTestResolver(t, UserLinesOnly)
		// Only the one-symbol dynamic table fits the budget.
		r.user.(*UsymResolver).elfSymbolLimits.MaxSymbolAndCacheCount = 1
		pcs := []uint64{testCodeStart + 1, testCodeStart + 1}
		for attempt := range 2 {
			frames, err := r.Symbolize(testUserPID, pcs)
			if err != nil || len(frames) != len(pcs) {
				t.Fatalf("lookup %d: %+v, %v", attempt, frames, err)
			}

			for i := range frames {
				f := &frames[i]
				if f.PhysicalName(pcs[i]) != "dynamic" || f.Offset != 1 || !errors.Is(f.SymbolErr, errELFSymbolLimit) {
					t.Fatalf("lookup %d frame %d: %+v, want dynamic+1 with symtab limit error", attempt, i, f)
				}
			}
		}
	})
	t.Run("non-xfs-executable-with-other-xfs-mounts", func(t *testing.T) {
		p := setupMappedProcess(t)
		setTestXfsMounts(t, []string{"/media/xfs-data", "/media/xfs-logs"})
		p.mapCode(t, p.exe, p.exe, testCodeVaddr)
		r := newTestResolver(t, UserLinesOnly)
		frames, err := r.Symbolize(testUserPID, []uint64{testCodeVaddr + 1})
		if err != nil || len(frames) != 1 || matchedName(frames[0].Symbol) != "target" {
			t.Fatalf("non-XFS executable: %+v, %v", frames, err)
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
		r := newTestResolver(t, UserLinesOnly)
		var original *symbol
		for _, q := range []struct {
			pid uint32
			pc  uint64
		}{{testUserPID, testCodeVaddr + 1}, {testUserPID, testCodeVaddr + 1}, {1002, testCodeStart + 1}} {
			f, err := r.Symbolize(q.pid, []uint64{q.pc})
			if err != nil || len(f) != 1 || f[0].Symbol == nil {
				t.Fatalf("PID %d: %v, %v", q.pid, f, err)
			}
			if original == nil {
				original = f[0].Symbol
			}
			if f[0].Symbol != original || original.Name != "target" || f[0].Offset != 1 {
				t.Fatalf("different original symbol for PID %d: %+v", q.pid, f[0])
			}
		}
		user := r.user.(*UsymResolver)
		if len(user.files) != 1 || len(user.processes) != 2 {
			t.Fatalf("files=%d processes=%d", len(user.files), len(user.processes))
		}
	})
}

func TestUsymResolverTemporaryELFCloseFailure(t *testing.T) {
	r := newTestResolver(t, UserLinesOnly).user.(*UsymResolver)
	openEntry := func(reader *testLineReader) *elfCache {
		t.Helper()
		file, err := os.Open("testdata/symbols64.elf")
		if err != nil {
			t.Fatal(err)
		}
		return &elfCache{
			file:  file,
			lines: r.lineState.open(file.Name(), func() (LineResolver, error) { return reader, nil }),
		}
	}

	// Two frames at file offset zero should leave one charge after release.
	id := elfIdentity{size: int64(testPageSize)}
	hit := userPC{image: id}
	first := []mappedFrame{
		{
			index:   0,
			queryPC: 0x1007,
		},
		{
			index:   1,
			queryPC: 0x1007,
		},
	}
	resolved := ResolvedFrame{
		Symbol: &symbol{
			Name: "hit",
			Addr: 0x1000,
		},
		Offset:   7,
		LineInfo: addr2line.Result{Frames: []types.ProfileFrame{{File: "hit.go"}}},
	}
	previous := &testLineReader{}
	r.releaseTemporaryELF(openEntry(previous), id, first, first, []ResolvedFrame{resolved, resolved})
	if cached, ok := r.temporaryCache.lookup(hit); !ok || previous.closes != 1 || cached.bytes == 0 || r.lineState.resultBytes != cached.bytes {
		t.Fatalf("first release: hit=%t closes=%d charged=%d want=%d", ok, previous.closes, r.lineState.resultBytes, cached.bytes)
	}
	resolved.LineInfo.Frames[0].File = "caller edit"

	// A miss between the hits must not overwrite either index when partitioning.
	pcs := []uint64{testLoadBase, testLoadBase + 1, testLoadBase, testLoadBase + 2}
	m := &procfs.ProcMap{StartAddr: testLoadBase}
	group := make([]mappedFrame, len(pcs))
	frames := make([]ResolvedFrame, len(pcs))
	for i := range group {
		group[i] = mappedFrame{
			index:   i,
			mapping: m,
		}
	}
	misses := r.uncachedFrames(id, group, pcs, frames, "elf-no-sym")
	if len(misses) != 2 || misses[0].index != 1 || misses[1].index != 3 {
		t.Fatalf("unexpected misses: %+v", misses)
	}

	frames[1].LineInfo.Frames = []types.ProfileFrame{{File: "new.go"}}
	frames[3].LineErr = addr2line.ErrSourceLineNotFound
	closeErr := errors.New("unmap failed")
	reader := &testLineReader{closeErr: closeErr}
	entry := openEntry(reader)
	r.releaseTemporaryELF(entry, id, group, misses, frames)
	for i := range frames {
		if !errors.Is(frames[i].LineErr, closeErr) {
			t.Errorf("frame %d lost the close error: %v", i, frames[i].LineErr)
		}
	}
	if !errors.Is(frames[3].LineErr, addr2line.ErrSourceLineNotFound) || len(frames[1].LineInfo.Frames) != 1 || frames[1].LineInfo.Frames[0].File != "new.go" {
		t.Fatalf("close lost lookup results: %+v", frames)
	}
	for _, i := range []int{0, 2} {
		f := &frames[i]
		if matchedName(f.Symbol) != "hit" || f.Offset != 7 || f.SymbolErr != nil || len(f.LineInfo.Frames) != 1 || f.LineInfo.Frames[0].File != "hit.go" {
			t.Fatalf("cached frame %d: %+v", i, f)
		}
	}
	frames[0].LineInfo.Frames[0].File = "caller edit"
	cached, ok := r.temporaryCache.lookup(hit)
	if !ok || cached.result.Frames[0].File != "hit.go" || frames[2].LineInfo.Frames[0].File != "hit.go" || r.temporaryCache.results.Len() != 1 {
		t.Fatal("close failure changed the cache or duplicate frames shared storage")
	}
	if _, err := entry.file.Stat(); !errors.Is(err, os.ErrClosed) || reader.closes != 1 || r.lineState.targets != 1 {
		t.Fatalf("failed release: stat=%v closes=%d targets=%d", err, reader.closes, r.lineState.targets)
	}

	reader.closeErr = nil
	if err := r.Close(); err != nil || reader.closes != 2 || r.lineState.targets != 0 || r.lineState.resultBytes != 0 {
		t.Fatalf("close retry: err=%v closes=%d targets=%d bytes=%d", err, reader.closes, r.lineState.targets, r.lineState.resultBytes)
	}
}

func TestUsymResolverTemporaryELFTerminalError(t *testing.T) {
	r := newTestResolver(t, UserLinesOnly).user.(*UsymResolver)
	reader := &testLineReader{result: addr2line.Result{Frames: []types.ProfileFrame{{File: "first.go"}}}}
	lines := r.lineState.open("image", func() (LineResolver, error) { return reader, nil })
	first, err := lines.resolve(1)
	if err != nil {
		t.Fatal(err)
	}
	reader.err = addr2line.ErrClosed
	if _, err := lines.resolve(2); !errors.Is(err, reader.err) {
		t.Fatalf("terminal failure: %v", err)
	}

	file, err := os.Open("testdata/symbols64.elf")
	if err != nil {
		t.Fatal(err)
	}
	entry := &elfCache{
		file:  file,
		lines: lines,
	}
	group := []mappedFrame{{index: 0}}
	frames := []ResolvedFrame{{LineInfo: first}}
	r.releaseTemporaryELF(entry, elfIdentity{}, group, group, frames)
	if frames[0].LineErr != nil || r.lineState.resultBytes != 0 || reader.closes != 1 {
		t.Fatalf("terminal reader published a result or failed to close: err=%v bytes=%d closes=%d", frames[0].LineErr, r.lineState.resultBytes, reader.closes)
	}
}

func TestUsymResolverTemporaryCacheLimit(t *testing.T) {
	r := newTestResolver(t, UserLinesOnly).user.(*UsymResolver)
	cache := &r.temporaryCache
	line := cachedLine{result: addr2line.Result{Frames: []types.ProfileFrame{{File: "main.go"}}}}
	for i := range maxFileResultEntries {
		cache.cache(r.lineState, userPC{fileOffset: uint64(i)}, &line)
	}
	charged := r.lineState.resultBytes
	first := userPC{fileOffset: 0}
	cache.cache(r.lineState, first, &line)
	if _, ok := cache.lookup(first); !ok || charged == 0 || r.lineState.resultBytes != charged {
		t.Fatalf("duplicate key charge: before=%d after=%d", charged, r.lineState.resultBytes)
	}

	cache.cache(r.lineState, userPC{fileOffset: maxFileResultEntries}, &line)
	if cache.results.Len() != maxFileResultEntries || cache.results.Contains(userPC{fileOffset: 1}) || !cache.results.Contains(first) || r.lineState.resultBytes != charged {
		t.Fatalf("temporary eviction: entries=%d bytes=%d want=%d", cache.results.Len(), r.lineState.resultBytes, charged)
	}
	if err := r.Close(); err != nil || cache.results != nil || cache.cachedResultBytes != 0 || r.lineState.resultBytes != 0 {
		t.Fatalf("close: err=%v temporary=%d task=%d", err, cache.cachedResultBytes, r.lineState.resultBytes)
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
			r := newTestResolver(t, UserLinesOnly)
			pcs := []uint64{testCodeStart + 1, testCodeStart + 1, testCodeStart + 2, testCodeStart + 17, 0, testCodeStart + 3}
			var frames []ResolvedFrame
			for range 2 {
				var err error
				frames, err = r.Symbolize(testUserPID, pcs)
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
			if len(files) != 1 {
				t.Fatalf("cached %d files, want one", len(files))
			}
			for _, entry := range files {
				if len(entry.symbolsByELFPC) != 3 {
					t.Fatalf("cached %d unique PCs, want three", len(entry.symbolsByELFPC))
				}
			}
			var names []string
			for _, frame := range RootFirstProfileFrames(pcs, frames, 4096, 1<<20) {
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
	first := filepath.Join(p.root, "xfs-data", "lib.so")
	second := filepath.Join(p.root, "xfs-logs", "lib.so")
	writeMappedTestELF(t, first, elf.ET_EXEC)
	mustMkdirAll(t, filepath.Dir(second))
	if err := os.Link(first, second); err != nil {
		t.Fatal(err)
	}
	setTestXfsMounts(t, []string{"/xfs-data", "/xfs-logs"})
	mustWriteFile(t, filepath.Join(p.dir, "maps"), testMapLine(t, first, "/xfs-data/lib.so", testCodeStart, testMapOffset, "r-xp")+
		testMapLine(t, second, "/xfs-logs/lib.so", testCodeStart+testPageSize, testMapOffset, "r-xp"))
	r := newTestResolver(t, UserLinesOnly)
	for range 2 {
		pcs := []uint64{testCodeStart + 1, testCodeStart + testPageSize + 1}
		frames, err := r.Symbolize(testUserPID, pcs)
		if err != nil || len(frames) != 2 || matchedName(frames[0].Symbol) != "target" || matchedName(frames[1].Symbol) != "target" {
			t.Fatalf("two mapped libraries: %+v, %v", frames, err)
		}

		if count := len(r.user.(*UsymResolver).files); count != 2 {
			t.Fatalf("same inode on distinct XFS mount keys has %d cache entries", count)
		}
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
			r := newTestResolver(t, UserLinesOnly)
			f, err := r.Symbolize(testUserPID, []uint64{tc.pc})
			if err != nil || len(f) != 1 || f[0].Symbol != nil || f[0].LineErr == nil {
				t.Fatalf("structured failure: %v, %v", f, err)
			}

			var failure *userSymbolError
			if !errors.As(f[0].SymbolErr, &failure) || failure.reason != tc.label || failure.path != tc.path {
				t.Errorf("failure = %v, want reason %q, path %q", f[0].SymbolErr, tc.label, tc.path)
			}
			if got := f[0].PhysicalName(tc.pc); got != tc.want {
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

	// The last caller is still in maps but outside PT_LOAD. Its runtime
	// fallback keeps the return PC, while the ELF address locates the call.
	pcs := []uint64{testCodeStart, testCodeStart + 0x41, testCodeStart + 0x101}
	want := []types.ProfileFrame{
		{Name: "PC 0x70001101 " + printedPath},
		{Name: "ELF 0x1040 " + printedPath},
		{Name: "target"},
	}
	r := newTestResolver(t, UserLinesOnly)
	for range 2 {
		frames, err := r.SymbolizeStack(testUserPID, pcs)
		if err != nil || len(frames) != len(pcs) {
			t.Fatalf("resolve stack: %+v, %v", frames, err)
		}
		if got := RootFirstProfileFrames(pcs, frames, 3, 1<<20); !slices.Equal(got, want) {
			t.Errorf("root first: %+v, want %+v", got, want)
		}
		if got := frames[1].AppendProfileFrames(nil, pcs[1]); !slices.Equal(got, want[1:2]) {
			t.Errorf("caller: %+v, want %+v", got, want[1])
		}
		if got := RootFirstProfileFrames(pcs[1:2], frames[1:2], 1, 256+2*len("ELF 0x1040")); len(got) != 1 || got[0].Name != "ELF 0x1040" {
			t.Errorf("limited text: %+v", got)
		}
	}
}

func TestTemporaryELFAddressUsesCurrentMapping(t *testing.T) {
	r := newTestResolver(t, UserLinesOnly).user.(*UsymResolver)
	file, err := os.Open("testdata/symbols64.elf")
	if err != nil {
		t.Fatal(err)
	}
	id := elfIdentity{}
	old := &procfs.ProcMap{
		Pathname: "/old/lib.so",
		Offset:   int64(testMapOffset),
	}
	group := []mappedFrame{
		{
			index:      0,
			mapping:    old,
			fileOffset: testMapOffset,
			queryPC:    0,
		},
		{
			index:      1,
			mapping:    old,
			fileOffset: testMapOffset + 0x40,
			queryPC:    0x40,
		},
	}
	frames := make([]ResolvedFrame, len(group))
	for i, q := range group {
		frames[i].SymbolErr = q.missingSymbol("lib-no-sym", nil)
		frames[i].LineInfo.Frames = []types.ProfileFrame{{
			File: "main.c",
			Line: 7,
		}}
	}
	r.releaseTemporaryELF(&elfCache{file: file}, id, group, group, frames)

	// A new process can map the same inode at a different base and path.
	m := &procfs.ProcMap{
		StartAddr: testLoadBase,
		Offset:    int64(testMapOffset),
		Pathname:  "/new/lib.so",
	}
	pcs := []uint64{testLoadBase, testLoadBase + 0x40}
	hits := make([]ResolvedFrame, len(pcs))
	group = []mappedFrame{
		{
			index:   0,
			mapping: m,
		},
		{
			index:   1,
			mapping: m,
		},
	}
	if misses := r.uncachedFrames(id, group, pcs, hits, "lib-no-sym"); len(misses) != 0 {
		t.Fatalf("unexpected misses: %+v", misses)
	}
	for i, name := range []string{"ELF 0x0 [/new/lib.so]", "ELF 0x40 [/new/lib.so]"} {
		want := []types.ProfileFrame{{
			Name: name,
			File: "main.c",
			Line: 7,
		}}
		if got := hits[i].AppendProfileFrames(nil, pcs[i]); !slices.Equal(got, want) {
			t.Fatalf("remapped line: %+v, want %+v", got, want)
		}
	}

	// The path alone fits, but the sampled location takes precedence.
	want := []types.ProfileFrame{{
		Name: "ELF 0x40",
		File: "main.c",
		Line: 7,
	}}
	if got := RootFirstProfileFrames(pcs[1:], hits[1:], 1, 256+2*24); !slices.Equal(got, want) {
		t.Errorf("limited remapped line: %+v, want %+v", got, want)
	}

	hits[0].LineInfo.Frames[0].Name = "source_function"
	if name := hits[0].PhysicalName(testLoadBase); name != "source_function" {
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
			r := newTestResolver(t, UserLinesOnly)
			pcs := []uint64{testCodeStart + 2}
			live, err := r.Symbolize(testUserPID, pcs)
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
			after, err := r.Symbolize(testUserPID, pcs)
			if err != nil || len(after) != 2 || after[0].Symbol != live[0].Symbol || after[0].Offset != 2 ||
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

			next := newTestResolver(t, UserLinesOnly)
			fresh, err := next.Symbolize(testUserPID, pcs)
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

func TestUsymResolverUnknownPID(t *testing.T) {
	setupTempProcRoot(t)
	r := newTestResolver(t, UserLinesOnly)
	frames, err := r.Symbolize(99999998, []uint64{0x400100})
	if err != nil || len(frames) != 1 {
		t.Fatalf("missing PID: %+v, %v", frames, err)
	}

	f := &frames[0]
	if f.PhysicalName(0x400100) != "PC 0x400100" || !errors.Is(f.SymbolErr, os.ErrNotExist) || !errors.Is(f.LineErr, ErrSampleIdentityUnavailable) {
		t.Errorf("missing PID: %+v", f)
	}
}

// Use real process mappings and independent source positions from the Go
// runtime and GNU addr2line. Only the mixed Go/C fixture needs cgo.
func TestSymbolizeMappedExecutables(t *testing.T) {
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
	compile("native-exec", "-DREPORT_PCS", "-gdwarf-4", "-O0", "-fno-pie", "-no-pie")
	compile("native-pie", "-DREPORT_PCS", "-gdwarf-4", "-O0", "-fPIE", "-pie")
	compile("libfixture.so", "-gdwarf-4", "-O0", "-DFIXTURE_LIB", "-shared", "-fPIC")
	compile("libinline.so", "-gdwarf-4", "-O2", "-DFIXTURE_INLINE", "-shared", "-fPIC")
	compile("libnolines.so", "-g0", "-O0", "-DFIXTURE_LIB", "-shared", "-fPIC")

	for _, fixture := range []struct {
		name string
		typ  elf.Type
	}{
		{name: "native-exec", typ: elf.ET_EXEC},
		{name: "native-pie", typ: elf.ET_DYN},
		{name: "libfixture.so", typ: elf.ET_DYN},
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

	for _, name := range []string{"native-exec", "native-pie", "go-normal", "go-stripped"} {
		t.Run(name, func(t *testing.T) {
			if strings.HasPrefix(name, "go-") {
				// The shared library reports its own PC at load time. Link it only
				// for this test so the sampling workload still builds without cgo.
				ldflags := "-linkmode=external -extldflags=-Wl,--no-as-needed,./libfixture.so"
				if name == "go-stripped" {
					ldflags += " -s -w"
				}
				build := exec.CommandContext(t.Context(), "go", "build", "-mod=vendor", "-ldflags="+ldflags,
					"-o", name, filepath.Join(src, "test_profiling_workload.go"))
				build.Dir = work
				build.Env = append(os.Environ(), "CGO_ENABLED=1")
				if out, err := build.CombinedOutput(); err != nil {
					t.Fatalf("build %s: %v: %s", name, err, out)
				}
			}
			if err := runSourceTarget(work, name); err != nil {
				t.Fatal(err)
			}
		})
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
	location := strings.TrimSpace(string(out))
	if location == "??:0" || location == "??:?" {
		return expectedSourceFrame{}, fmt.Errorf("GNU addr2line found no location for %s in %s", pc, path)
	}
	return expectedSourceFrame{pc: entry + offset, offset: offset, name: function, location: location}, nil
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
		rows[i] = filepath.Clean(rows[i])
	}
	return expectedSourceFrame{pc: runtimePC, offset: pc - start, name: "inline_outer", location: rows[1], inlineRows: rows}, nil
}

func verifySourceBatch(pid uint32, mode LineMode, want []expectedSourceFrame) (err error) {
	r := New(mode)
	defer func() { err = errors.Join(err, r.Close()) }()

	pcs := make([]uint64, 0, len(want)+2)
	for i := range want {
		pcs = append(pcs, want[i].pc)
	}
	pcs = append(pcs, 0, 0x1234)
	// A caller reports the return address. Replaying the same instructions
	// as callers must preserve the exact-PC results, including inline frames.
	stack := slices.Clone(pcs)
	for i := 1; i < len(want); i++ {
		stack[i]++
	}
	for query := 0; query < 3; query++ {
		var frames []ResolvedFrame
		if query == 2 {
			frames, err = r.SymbolizeStack(pid, stack)
		} else {
			frames, err = r.Symbolize(pid, pcs)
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
				output := frame.AppendProfileFrames(nil, w.pc)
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
			case mode != LinesWithInline:
				if len(frame.LineInfo.Frames) != 1 || frame.LineInfo.FullChain || frame.LineInfo.Fallback != nil {
					return fmt.Errorf("frame %d expected one native source position, got %+v", i, frame.LineInfo)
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
		frames, err := r.Symbolize(pid, empty)
		if err != nil {
			return fmt.Errorf("resolve empty stack: %w", err)
		}
		if len(frames) != 0 {
			return fmt.Errorf("empty stack returned %d frames", len(frames))
		}
	}
	if _, err := r.Symbolize(pid, make([]uint64, KsymStackMaxDepth+1)); err == nil {
		return errors.New("accepted oversized stack")
	}
	if err := r.Close(); err != nil {
		return err
	}
	if _, err := r.Symbolize(pid, pcs); err == nil {
		return errors.New("closed resolver accepted a stack")
	} else if !errors.Is(err, ErrResolverClosed) {
		return fmt.Errorf("unexpected error from closed resolver: %w", err)
	}
	return nil
}

// The child owns all mappings until stdin closes. Addresses come from its
// function pointers; GNU tools independently obtain link-time source lines.
func runSourceTarget(work, binary string) (err error) {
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
	pid := uint32(child.Process.Pid)
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read fixture address report: %w", err)
	}

	var entryPC, dsoPC uint64
	var want []expectedSourceFrame
	if isGo {
		var name, file string
		var first, second int
		_, err = fmt.Fscan(strings.NewReader(line), &dsoPC, &entryPC, &name, &file, &first, &second)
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
			want = append(want, expectedSourceFrame{pc: entryPC + uint64(offset), offset: uint64(offset), name: physical, location: fmt.Sprintf("%s:%d", file, n), goFunction: name})
		}
	} else {
		var badPC, inlinePC uint64
		if _, err := fmt.Fscan(strings.NewReader(line), &dsoPC, &badPC, &inlinePC, &entryPC); err != nil {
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
		want = append(want, expectedSourceFrame{pc: badPC, name: "fixture_lib"}, inlined)
	}
	shared, err := nativeReference(lib, "fixture_lib", dsoPC, 1)
	if err != nil {
		return err
	}
	want = append(want, shared, expectedSourceFrame{pc: 1}, want[0], shared)
	for _, mode := range []LineMode{UserLinesOnly, LinesOnly, LinesWithInline} {
		if err := verifySourceBatch(pid, mode, want); err != nil {
			return fmt.Errorf("line mode %d: %w", mode, err)
		}
	}

	// All mmap-backed readers for these files belong to the now-closed resolver.
	mappings, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return err
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, path := range append([]string{target}, libraries...) {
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
