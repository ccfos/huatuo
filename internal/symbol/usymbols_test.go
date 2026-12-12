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
	"debug/elf"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/ccfos/huatuo/internal/procfs"
)

func copyCurrentExecutable(t *testing.T, destinationPath string) {
	t.Helper()
	sourcePath, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	sourceFile, err := os.Open(sourcePath)
	if err != nil {
		t.Fatalf("Open(%q): %v", sourcePath, err)
	}
	defer sourceFile.Close()

	destinationFile, err := os.Create(destinationPath)
	if err != nil {
		t.Fatalf("Create(%q): %v", destinationPath, err)
	}
	defer destinationFile.Close()

	if _, err = io.Copy(destinationFile, sourceFile); err != nil {
		t.Fatalf("Copy(%q -> %q): %v", sourcePath, destinationPath, err)
	}
}

func firstFunctionSymbol(t *testing.T, elfPath string) (string, uint64) {
	t.Helper()
	elfFile, err := elf.Open(elfPath)
	if err != nil {
		t.Fatalf("elf.Open(%q): %v", elfPath, err)
	}
	defer elfFile.Close()

	for _, fetch := range []func() ([]elf.Symbol, error){elfFile.DynamicSymbols, elfFile.Symbols} {
		elfSymbols, fetchErr := fetch()
		if fetchErr != nil {
			continue
		}
		for _, entry := range elfSymbols {
			if elf.ST_TYPE(entry.Info) == elf.STT_FUNC && entry.Name != "" {
				return entry.Name, entry.Value
			}
		}
	}
	t.Fatalf("no STT_FUNC symbol in %q", elfPath)
	return "", 0
}

func setupMainElfResolverFixture(t *testing.T) (*UsymResolver, uint32, string, uint64) {
	t.Helper()
	setTestXfsMounts(t, []string{"/"})
	tmpRoot := setupTempProcRoot(t)
	processID := uint32(1001)
	procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))
	rootTarget := filepath.Join(tmpRoot, "container-root")

	mustMkdirAll(t, procDir)
	mustMkdirAll(t, filepath.Join(rootTarget, "usr", "bin"))
	mustSymlink(t, rootTarget, filepath.Join(procDir, "root"))

	executablePath := filepath.Join(rootTarget, "usr", "bin", "huatuo-dev")
	copyCurrentExecutable(t, executablePath)
	mustSymlink(t, executablePath, filepath.Join(procDir, "exe"))

	functionName, functionAddr := firstFunctionSymbol(t, executablePath)
	return NewUsymResolver(), processID, functionName, functionAddr
}

func setupLibraryResolverFixture(t *testing.T) (*UsymResolver, uint32, string, uint64) {
	t.Helper()
	setTestXfsMounts(t, []string{"/"})
	tmpRoot := setupTempProcRoot(t)
	processID := uint32(1001)
	procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))
	rootTarget := filepath.Join(tmpRoot, "container-root")

	mustMkdirAll(t, procDir)
	mustMkdirAll(t, filepath.Join(rootTarget, "usr", "bin"))
	mustMkdirAll(t, filepath.Join(rootTarget, "usr", "lib"))
	mustSymlink(t, rootTarget, filepath.Join(procDir, "root"))

	executablePath := filepath.Join(rootTarget, "usr", "bin", "huatuo-dev")
	copyCurrentExecutable(t, executablePath)
	mustSymlink(t, executablePath, filepath.Join(procDir, "exe"))

	libraryPath := filepath.Join(rootTarget, "usr", "lib", "libhuatuo.so")
	copyCurrentExecutable(t, libraryPath)
	functionName, functionAddr := firstFunctionSymbol(t, libraryPath)

	mapStart := uint64(0x70000000)
	mapsContent := "70000000-71000000 r-xp 00000000 fd:01 1001 /usr/lib/libhuatuo.so\n"
	mustWriteFile(t, filepath.Join(procDir, "maps"), mapsContent)

	return NewUsymResolver(), processID, functionName, mapStart + functionAddr
}

func TestNewUsymResolver(t *testing.T) {
	resolver := NewUsymResolver()
	if resolver == nil {
		t.Fatalf("NewUsymResolver(): got nil resolver")
	}
	if resolver.exeCache == nil || resolver.libCaches == nil || resolver.procmaps == nil || resolver.names == nil {
		t.Errorf("NewUsymResolver(): caches not initialized")
	}
	if resolver.elfSymbolLimits != DefaultELFSymbolLimits() {
		t.Errorf("NewUsymResolver(): got limits %+v, want defaults %+v", resolver.elfSymbolLimits, DefaultELFSymbolLimits())
	}

	customLimits := ELFSymbolLimits{MaxMetadataBytes: 1024, MaxSymbolAndCacheCount: 32, MaxNameBytes: 512}
	configured := NewUsymResolver(WithELFSymbolLimits(customLimits))
	if configured.elfSymbolLimits != customLimits {
		t.Errorf("NewUsymResolver(WithELFSymbolLimits): got %+v, want %+v", configured.elfSymbolLimits, customLimits)
	}
}

func TestUsymResolverDisplayName(t *testing.T) {
	resolver := NewUsymResolver()
	name := "_ZN5doris6Thread16supervise_threadEPv"

	if got, want := resolver.displayName(name), "doris::Thread::supervise_thread(void*)"; got != want {
		t.Errorf("displayName(%q): got %q, want %q", name, got, want)
	}

	// Poison the entry: only a cache read can return the sentinel.
	resolver.names[name] = "cached-sentinel"
	if got, want := resolver.displayName(name), "cached-sentinel"; got != want {
		t.Errorf("displayName(%q) cached: got %q, want %q", name, got, want)
	}
}

func TestUsymResolverExePath(t *testing.T) {
	tests := []struct {
		name     string
		build    func(t *testing.T) (*UsymResolver, uint32, string)
		wantErr  bool
		wantPath string
	}{
		{
			name: "pid-not-found",
			build: func(t *testing.T) (*UsymResolver, uint32, string) {
				setupTempProcRoot(t)
				return NewUsymResolver(), uint32(1001), ""
			},
			wantErr: true,
		},
		{
			name: "resolve-executable-under-root",
			build: func(t *testing.T) (*UsymResolver, uint32, string) {
				tmpRoot := setupTempProcRoot(t)
				processID := uint32(1001)
				procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))

				mustMkdirAll(t, procDir)
				mustSymlink(t, "/usr/bin/huatuo-dev", filepath.Join(procDir, "exe"))
				return NewUsymResolver(), processID, filepath.Join(procDir, "exe")
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver, processID, expectedPath := tt.build(t)
			gotPath, err := resolver.exePath(processID)
			if tt.wantErr {
				if err == nil {
					t.Errorf("exePath(%d): got nil error, want non-nil", processID)
				}
				return
			}
			if err != nil {
				t.Fatalf("exePath(%d): %v", processID, err)
			}
			if gotPath != expectedPath {
				t.Errorf("exePath(%d): got %q, want %q", processID, gotPath, expectedPath)
			}
		})
	}
}

func TestUsymResolverLoadElfCaches(t *testing.T) {
	t.Run("non-xfs-executable-with-other-xfs-mounts", func(t *testing.T) {
		resolver, processID, functionName, functionAddr := setupMainElfResolverFixture(t)
		setTestXfsMounts(t, []string{"/media/xfs-data", "/media/xfs-logs"})
		mustWriteFile(t, procfs.Path(strconv.Itoa(int(processID)), "cgroup"), "0::/user.slice\n")

		got := resolver.UsymStackStrs(processID, []uint64{functionAddr}, 1)
		if !slices.Equal(got, []string{functionName}) {
			t.Errorf("UsymStackStrs(non-XFS executable): got %v, want %q", got, functionName)
		}
	})

	t.Run("repeated-load-shares-cache-entry", func(t *testing.T) {
		resolver, processID, _, _ := setupMainElfResolverFixture(t)

		firstCache, err := resolver.loadElfCaches(processID)
		if err != nil {
			t.Fatalf("loadElfCaches first: %v", err)
		}
		if firstCache == nil {
			t.Fatalf("loadElfCaches first: got nil cache")
		}

		secondCache, err := resolver.loadElfCaches(processID)
		if err != nil {
			t.Fatalf("loadElfCaches second: %v", err)
		}
		if secondCache == nil {
			t.Fatalf("loadElfCaches second: got nil cache")
		}
		if firstCache != secondCache {
			t.Errorf("loadElfCaches: expected same cache pointer for repeated loads")
		}
		if len(resolver.exeCache) != 1 {
			t.Errorf("loadElfCaches: got %d cached executables, want 1", len(resolver.exeCache))
		}
	})

	// Two pids whose overlay exe paths (/proc/<pid>/root/...) ultimately
	// resolve to the same backing file on the same xfs mount. The cacheKey
	// must be identical so the ELF is parsed only once and shared across pids.
	t.Run("shared-backing-file-across-containers-loaded-once", func(t *testing.T) {
		tmpRoot := setupTempProcRoot(t)
		setTestXfsMounts(t, []string{"/"})

		backingBin := filepath.Join(tmpRoot, "backing", "huatuo-dev")
		mustMkdirAll(t, filepath.Dir(backingBin))
		copyCurrentExecutable(t, backingBin)

		pidFirst := uint32(1001)
		pidSecond := uint32(1002)
		for _, processID := range []uint32{pidFirst, pidSecond} {
			procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))
			rootTarget := filepath.Join(tmpRoot, "overlay-root-"+strconv.Itoa(int(processID)))
			mustMkdirAll(t, procDir)
			mustMkdirAll(t, filepath.Join(rootTarget, "usr", "bin"))
			// The overlay exe path is a symlink to the same backing file, so
			// syscall.Stat returns an identical (dev, inode) for both pids.
			mustSymlink(t, backingBin, filepath.Join(rootTarget, "usr", "bin", "huatuo-dev"))
			mustSymlink(t, rootTarget, filepath.Join(procDir, "root"))
			mustSymlink(t, backingBin, filepath.Join(procDir, "exe"))
		}

		resolver := NewUsymResolver()
		cacheFirst, err := resolver.loadElfCaches(pidFirst)
		if err != nil {
			t.Fatalf("loadElfCaches(pidFirst): %v", err)
		}
		cacheSecond, err := resolver.loadElfCaches(pidSecond)
		if err != nil {
			t.Fatalf("loadElfCaches(pidSecond): %v", err)
		}
		if cacheFirst != cacheSecond {
			t.Errorf("loadElfCaches: expected same cache pointer across pids sharing backing file")
		}
		if len(resolver.exeCache) != 1 {
			t.Errorf("loadElfCaches: got %d cache entries, want 1 (shared backing file on same xfs)", len(resolver.exeCache))
		}
		if len(resolver.processes) != 2 {
			t.Errorf("loadElfCaches: cached %d per-pid paths, want 2", len(resolver.processes))
		}
	})
}

func TestUsymResolverLoadProcMaps(t *testing.T) {
	setTestXfsMounts(t, []string{"/"})
	tmpRoot := setupTempProcRoot(t)
	processID := uint32(1001)
	procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))
	mustMkdirAll(t, procDir)
	mapsContent := "70000000-71000000 r-xp 00000000 fd:01 1001 /usr/lib/libhuatuo.so\n" +
		"72000000-72100000 r--p 00000000 fd:01 1002 [heap]\n"
	mustWriteFile(t, filepath.Join(procDir, "maps"), mapsContent)

	resolver := NewUsymResolver()
	if err := resolver.loadProcMaps(processID, false); err != nil {
		t.Fatalf("loadProcMaps first: %v", err)
	}
	if err := resolver.loadProcMaps(processID, false); err != nil {
		t.Fatalf("loadProcMaps second: %v", err)
	}

	if len(resolver.procmaps[processID]) != 2 {
		t.Errorf("loadProcMaps: got %d maps, want 2", len(resolver.procmaps[processID]))
	}
}

func TestUsymResolverLoadProcMapsNotFound(t *testing.T) {
	setTestXfsMounts(t, []string{"/"})
	setupTempProcRoot(t)
	resolver := NewUsymResolver()
	if err := resolver.loadProcMaps(uint32(1001), false); err == nil {
		t.Errorf("loadProcMaps not-found: got nil error, want non-nil")
	}
}

func TestUsymResolverLoadLibCache(t *testing.T) {
	t.Run("repeated-load-shares-cache-entry", func(t *testing.T) {
		setTestXfsMounts(t, []string{"/"})
		tmpRoot := setupTempProcRoot(t)
		libraryDir := filepath.Join(tmpRoot, "libs")
		mustMkdirAll(t, libraryDir)
		libraryPath := filepath.Join(libraryDir, "libhuatuo.so")
		copyCurrentExecutable(t, libraryPath)

		resolver := NewUsymResolver()
		firstCache, err := resolver.loadLibCache(uint32(1001), libraryPath)
		if err != nil {
			t.Fatalf("loadLibCache first: %v", err)
		}
		secondCache, err := resolver.loadLibCache(uint32(1001), libraryPath)
		if err != nil {
			t.Fatalf("loadLibCache second: %v", err)
		}
		if firstCache != secondCache {
			t.Errorf("loadLibCache: expected same cache pointer for repeated loads")
		}
		if len(resolver.libCaches) != 1 {
			t.Errorf("loadLibCache: got %d caches, want 1", len(resolver.libCaches))
		}
	})

	t.Run("missing-library-returns-error", func(t *testing.T) {
		setTestXfsMounts(t, []string{"/"})
		setupTempProcRoot(t)
		resolver := NewUsymResolver()
		if _, err := resolver.loadLibCache(uint32(1001), "/proc/1001/root/lib-not-found.so"); err == nil {
			t.Errorf("loadLibCache not-found: got nil error, want non-nil")
		}
	})

	// Host process whose two library paths share the same inode (via hardlink)
	// but live on different xfs mounts. The mountKey must distinguish them so
	// both libraries are cached separately instead of colliding.
	t.Run("same-inode-different-xfs-mounts-both-loaded", func(t *testing.T) {
		tmpRoot := setupTempProcRoot(t)
		processID := uint32(1001)
		setupHostProcessProcFS(t, tmpRoot, processID)

		mountPathData := filepath.Join(tmpRoot, "xfs-data")
		mountPathLogs := filepath.Join(tmpRoot, "xfs-logs")
		mustMkdirAll(t, mountPathData)
		mustMkdirAll(t, mountPathLogs)
		setTestXfsMounts(t, []string{mountPathData, mountPathLogs})

		libPathData := filepath.Join(mountPathData, "libhuatuo.so")
		libPathLogs := filepath.Join(mountPathLogs, "libhuatuo.so")
		copyCurrentExecutable(t, libPathData)
		// Hardlink: both paths resolve to the same inode on the same real fs,
		// simulating two xfs mounts that happen to expose the same inode
		// number for unrelated files.
		if err := os.Link(libPathData, libPathLogs); err != nil {
			t.Fatalf("Link(%q -> %q): %v", libPathData, libPathLogs, err)
		}

		resolver := NewUsymResolver()
		if _, err := resolver.loadLibCache(processID, libPathData); err != nil {
			t.Fatalf("loadLibCache(libPathData): %v", err)
		}
		if _, err := resolver.loadLibCache(processID, libPathLogs); err != nil {
			t.Fatalf("loadLibCache(libPathLogs): %v", err)
		}
		if len(resolver.libCaches) != 2 {
			t.Errorf("loadLibCache: got %d caches, want 2 (same inode, different xfs mounts)", len(resolver.libCaches))
		}
	})
}

func TestUsymStackMainElf(t *testing.T) {
	resolver, processID, functionName, functionAddr := setupMainElfResolverFixture(t)

	stack := []uint64{functionAddr, functionAddr}
	got := resolver.UsymStackStrs(processID, stack, 1)
	want := []string{functionName}
	if !slices.Equal(got, want) {
		t.Errorf("UsymStackStrs main ELF: got %v, want %v", got, want)
	}

	byteFrames := resolver.UsymStackBytes(processID, []uint64{functionAddr}, 1)
	if !slices.Equal(bytesFramesToStrings(byteFrames), []string{functionName}) {
		t.Errorf("UsymStackBytes main ELF: got %v, want [%s]", bytesFramesToStrings(byteFrames), functionName)
	}
}

func TestUsymResolverBatchesAndRelocatesPIEAddresses(t *testing.T) {
	const (
		pid      = uint32(1001)
		baseAddr = uint64(0x70000000)
		module   = "/usr/bin/huatuo-pie"
	)
	key := cacheKey{inode: 1}
	cache := &executableCache{
		symbols: elfSymbolCache{namesByELFPC: map[uint64]string{0x1001: "pie_func"}},
		typ:     elf.ET_DYN,
	}
	resolver := NewUsymResolver()
	resolver.processes[pid] = processELF{cacheKey: key, path: module}
	resolver.exeCache[key] = cache
	resolver.procmaps[pid] = sections{&procfs.ProcMap{
		StartAddr: uintptr(baseAddr),
		EndAddr:   uintptr(baseAddr + 0x2000),
		Pathname:  module,
	}}

	got := resolver.resolveAddrs(pid, []uint64{baseAddr + 0x1001, baseAddr + 0x1001})
	if !slices.Equal(got, []string{"pie_func", "pie_func"}) {
		t.Fatalf("resolveAddrs(PIE): got %v, want duplicate pie_func frames", got)
	}
	if len(cache.symbols.namesByELFPC) != 1 {
		t.Fatalf("resolveAddrs(PIE): cached %d PCs, want one deduplicated PC", len(cache.symbols.namesByELFPC))
	}
}

func TestUsymStackStrsLibraryFallback(t *testing.T) {
	t.Run("non-pie-single-rxp-segment", func(t *testing.T) {
		resolver, processID, functionName, stackAddr := setupLibraryResolverFixture(t)
		got := resolver.UsymStackStrs(processID, []uint64{stackAddr}, 1)
		want := []string{functionName}
		if !slices.Equal(got, want) {
			t.Errorf("UsymStackStrs: got %v, want %v", got, want)
		}
	})

	t.Run("missing-exe-link-retains-library-resolution", func(t *testing.T) {
		resolver, pid, functionName, addr := setupLibraryResolverFixture(t)
		cache, err := resolver.loadElfCaches(pid)
		if err != nil {
			t.Fatal(err)
		}
		// The copied Go test binary need not be PIE. Exercise the PIE branch
		// while retaining real ELF lookup and maps parsing for the library.
		cache.typ = elf.ET_DYN
		if err := os.Remove(resolver.processes[pid].path); err != nil {
			t.Fatal(err)
		}
		if got := resolver.UsymStackStrs(pid, []uint64{addr}, 1); !slices.Equal(got, []string{functionName}) {
			t.Fatalf("library fallback = %v, want %q", got, functionName)
		}
		if resolver.processes[pid].module != "" {
			t.Fatal("missing exe link established executable identity")
		}
	})

	t.Run("pie-library-base-from-first-segment", func(t *testing.T) {
		// PIE layout: r--p (offset=0) comes before r-xp (offset=0x1000).
		// The base address must use the first segment, not the r-xp segment.
		setTestXfsMounts(t, []string{"/"})
		tmpRoot := setupTempProcRoot(t)
		processID := uint32(1001)
		procDir := filepath.Join(tmpRoot, "proc", strconv.Itoa(int(processID)))
		rootTarget := filepath.Join(tmpRoot, "container-root")

		mustMkdirAll(t, procDir)
		mustMkdirAll(t, filepath.Join(rootTarget, "usr", "bin"))
		mustMkdirAll(t, filepath.Join(rootTarget, "usr", "lib"))
		mustSymlink(t, rootTarget, filepath.Join(procDir, "root"))

		executablePath := filepath.Join(rootTarget, "usr", "bin", "huatuo-dev")
		copyCurrentExecutable(t, executablePath)
		mustSymlink(t, executablePath, filepath.Join(procDir, "exe"))

		libraryPath := filepath.Join(rootTarget, "usr", "lib", "libhuatuo-pie.so")
		copyCurrentExecutable(t, libraryPath)
		functionName, functionAddr := firstFunctionSymbol(t, libraryPath)

		// r--p (offset=0) before r-xp (offset=0x1000): PIE layout
		// r-xp range must be large enough to cover Go test binary symbol addresses
		pieBase := uint64(0x70000000)
		mapsContent := "" +
			"70000000-70001000 r--p 00000000 fd:01 2001 /usr/lib/libhuatuo-pie.so\n" +
			"70001000-80000000 r-xp 00001000 fd:01 2001 /usr/lib/libhuatuo-pie.so\n"
		mustWriteFile(t, filepath.Join(procDir, "maps"), mapsContent)

		// Runtime addr = pieBase + ELF symbol Value (first segment offset=0)
		stackAddr := pieBase + functionAddr
		resolver := NewUsymResolver()
		got := resolver.UsymStackStrs(processID, []uint64{stackAddr}, 1)
		want := []string{functionName}
		if !slices.Equal(got, want) {
			t.Errorf("UsymStackStrs PIE: got %v, want %v", got, want)
		}
	})
}

func TestUsymResolveAddrFailFrames(t *testing.T) {
	newResolver := func(pid uint32, inode uint64) *UsymResolver {
		resolver := NewUsymResolver()
		key := cacheKey{inode: inode}
		resolver.processes[pid] = processELF{cacheKey: key}
		resolver.exeCache[key] = &executableCache{
			sections: sections{
				&procfs.ProcMap{
					StartAddr: uintptr(0x1000),
					EndAddr:   uintptr(0x2000),
					Pathname:  ".text",
				},
			},
		}
		return resolver
	}

	tests := []struct {
		name    string
		addr    uint64
		inode   uint64
		prepare func(t *testing.T, resolver *UsymResolver, pid uint32)
		want    string
	}{
		{
			name:  "elf-no-sym",
			addr:  0x1010,
			inode: 1,
			want:  "unknown elf-no-sym",
		},
		{
			name:  "procmap-fail",
			addr:  0x3000,
			inode: 2,
			prepare: func(t *testing.T, _ *UsymResolver, _ uint32) {
				setupTempProcRoot(t)
			},
			want: "unknown procmap-fail",
		},
		{
			name:  "proc-unmapped",
			addr:  0x90000000,
			inode: 3,
			prepare: func(_ *testing.T, resolver *UsymResolver, pid uint32) {
				resolver.procmaps[pid] = sections{
					&procfs.ProcMap{
						StartAddr: uintptr(0x70000000),
						EndAddr:   uintptr(0x71000000),
						Pathname:  "/usr/lib/libhuatuo.so",
					},
				}
			},
			want: "unknown proc-unmapped",
		},
		{
			name:  "non-lib",
			addr:  0x80000000,
			inode: 4,
			prepare: func(_ *testing.T, resolver *UsymResolver, pid uint32) {
				resolver.procmaps[pid] = sections{
					&procfs.ProcMap{
						StartAddr: uintptr(0x80000000),
						EndAddr:   uintptr(0x81000000),
						Pathname:  "[heap]",
					},
				}
			},
			want: "unknown non-lib[heap]",
		},
		{
			name:  "lib-load-fail",
			addr:  0x70000000,
			inode: 5,
			prepare: func(t *testing.T, resolver *UsymResolver, pid uint32) {
				setTestXfsMounts(t, []string{"/"})
				setupTempProcRoot(t)
				resolver.procmaps[pid] = sections{
					&procfs.ProcMap{
						StartAddr: uintptr(0x70000000),
						EndAddr:   uintptr(0x71000000),
						Pathname:  "/usr/lib/libhuatuo-missing.so",
					},
				}
			},
			want: "unknown lib-load-fail/usr/lib/libhuatuo-missing.so",
		},
		{
			name:  "lib-no-sym",
			addr:  0x70000010,
			inode: 6,
			prepare: func(t *testing.T, resolver *UsymResolver, pid uint32) {
				setupTempProcRoot(t)

				libPathname := "/usr/lib/libhuatuo.so"
				resolver.procmaps[pid] = sections{
					&procfs.ProcMap{
						StartAddr: uintptr(0x70000000),
						EndAddr:   uintptr(0x71000000),
						Offset:    0,
						Pathname:  libPathname,
					},
				}

				libPath := filepath.Join(procfs.Path(strconv.Itoa(int(pid))+"/root"), libPathname)
				libKey := cacheKey{inode: 7}
				resolver.libKeys[libPath] = libKey
				resolver.libCaches[libKey] = &elfSymbolCache{}
			},
			want: "unknown lib-no-sym/usr/lib/libhuatuo.so",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pid := uint32(1001)
			resolver := newResolver(pid, tt.inode)
			if tt.prepare != nil {
				tt.prepare(t, resolver, pid)
			}

			got := resolver.resolveAddr(pid, tt.addr)
			if got != tt.want {
				t.Errorf("resolveAddr %s: got %q, want %q", tt.name, got, tt.want)
			}
		})
	}
}

func TestUsymStackStrsInvalidPid(t *testing.T) {
	setTestXfsMounts(t, []string{"/"})
	resolver := NewUsymResolver()

	// Invalid pid: elf-load-fail reason is encoded in the frame string.
	const wantFrame = "unknown elf-load-fail"

	got := resolver.UsymStackStrs(uint32(99999998), []uint64{0x400100}, 1)
	if len(got) != 1 || got[0] != wantFrame {
		t.Errorf("UsymStackStrs invalid pid: got %v, want [%s]", got, wantFrame)
	}

	byteFrames := resolver.UsymStackBytes(uint32(99999998), []uint64{0x400100}, 1)
	if len(byteFrames) != 1 || string(byteFrames[0]) != wantFrame {
		t.Errorf("UsymStackBytes invalid pid: got %v, want [%s]", byteFrames, wantFrame)
	}
}

func runningExecutableFixture(tb testing.TB, pie bool) (uint32, uint64, string) {
	tb.Helper()
	compiler, err := exec.LookPath("clang")
	if err != nil {
		tb.Skip("clang is required for real ELF process fixtures")
	}
	dir := tb.TempDir()
	source := filepath.Join(dir, "probe.c")
	binary := filepath.Join(dir, "running-app")
	if err := os.WriteFile(source, []byte(`#include <stdio.h>
void huatuo_symbol_probe(void) { puts("probe"); }
int main(void) {
 printf("%p\n", (void *)huatuo_symbol_probe);
 fflush(stdout);
 getchar();
 return 0;
}
`), 0o600); err != nil {
		tb.Fatal(err)
	}
	args := []string{"-O0", "-g", "-o", binary, source, "-fno-pie", "-no-pie"}
	if pie {
		args = []string{"-O0", "-g", "-o", binary, source, "-fPIE", "-pie"}
	}
	if output, err := exec.Command(compiler, args...).CombinedOutput(); err != nil {
		tb.Fatalf("compile: %v: %s", err, output)
	}
	cmd := exec.Command(binary)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		tb.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		tb.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			tb.Error(err)
		}
	})
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		tb.Fatalf("read child address: %v", scanner.Err())
	}
	addr, err := strconv.ParseUint(scanner.Text(), 0, 64)
	if err != nil {
		tb.Fatal(err)
	}
	return uint32(cmd.Process.Pid), addr, binary
}

func TestResolveRunningExecutableAfterUpgrade(t *testing.T) {
	setTestXfsMounts(t, nil)
	for _, pie := range []bool{false, true} {
		for _, warm := range []string{"cold", "elf", "preloaded-maps", "maps"} {
			for _, change := range []string{"unlink", "replace", "rename"} {
				t.Run(fmt.Sprintf("pie=%t/%s/%s", pie, warm, change), func(t *testing.T) {
					pid, addr, binary := runningExecutableFixture(t, pie)
					resolver := NewUsymResolver()
					if warm != "cold" {
						if _, err := resolver.loadElfCaches(pid); err != nil {
							t.Fatal(err)
						}
					}
					if warm == "preloaded-maps" {
						if err := resolver.loadProcMaps(pid, false); err != nil {
							t.Fatal(err)
						}
					}
					if warm == "maps" {
						if got := resolver.resolveAddr(pid, addr); got != "huatuo_symbol_probe" {
							t.Fatalf("warm function = %q", got)
						}
					}
					if change == "rename" {
						if err := os.Rename(binary, binary+".renamed"); err != nil {
							t.Fatal(err)
						}
					} else {
						if err := os.Remove(binary); err != nil {
							t.Fatal(err)
						}
						if change == "replace" {
							if err := os.WriteFile(binary, []byte("replacement is not the running ELF"), 0o600); err != nil {
								t.Fatal(err)
							}
						}
					}
					if got := resolver.resolveAddr(pid, addr); got != "huatuo_symbol_probe" {
						t.Fatalf("running function = %q, want huatuo_symbol_probe", got)
					}
				})
			}
		}
	}
}

func TestResolveEmptyAddressesDoesNotLoadProcess(t *testing.T) {
	resolver := NewUsymResolver()
	pid := uint32(os.Getpid())
	if got := resolver.resolveAddrs(pid, nil); got == nil || len(got) != 0 {
		t.Fatalf("empty addresses = %v", got)
	}
	if len(resolver.processes) != 0 || len(resolver.exeCache) != 0 || len(resolver.procmaps) != 0 {
		t.Fatal("empty addresses loaded process state")
	}
}

func BenchmarkCachedPIEExecutableSymbol(b *testing.B) {
	setTestXfsMounts(b, nil)
	pid, addr, _ := runningExecutableFixture(b, true)
	resolver := NewUsymResolver()
	if got := resolver.resolveAddr(pid, addr); got != "huatuo_symbol_probe" {
		b.Fatalf("warm function = %q", got)
	}
	cache := resolver.exeCache[resolver.processes[pid].cacheKey]
	if cache.typ != elf.ET_DYN {
		b.Fatalf("fixture ELF type = %v, want ET_DYN", cache.typ)
	}
	for _, depth := range []int{0, 1, 16, 64} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			addrs := slices.Repeat([]uint64{addr}, depth)
			b.ReportAllocs()
			for b.Loop() {
				resolver.resolveAddrs(pid, addrs)
			}
		})
	}
}

func TestRunningExecutableCacheKeepsXFSMountIdentity(t *testing.T) {
	root := setupTempProcRoot(t)
	pid := uint32(1001)
	setupHostProcessProcFS(t, root, pid)
	binary := filepath.Join(root, "binary")
	copyCurrentExecutable(t, binary)
	mustSymlink(t, binary, filepath.Join(root, "proc", "1001", "exe"))
	setTestXfsMounts(t, []string{root, "/unrelated-xfs"})
	resolver := NewUsymResolver()
	if _, err := resolver.loadElfCaches(pid); err != nil {
		t.Fatal(err)
	}
	if got := resolver.processes[pid].cacheKey.mountKey; got != root {
		t.Errorf("XFS identity = %q, want %q", got, root)
	}
}

func TestLoadProcMapsWithExecutableCanRetryOnLaterLookup(t *testing.T) {
	for _, failure := range []string{"readlink", "maps", "mismatch"} {
		t.Run(failure, func(t *testing.T) {
			root := setupTempProcRoot(t)
			const pid = uint32(1001)
			dir := filepath.Join(root, "proc", "1001")
			mustMkdirAll(t, dir)
			exe := filepath.Join(dir, "exe")
			const module = "/bin/app (deleted)"
			if failure != "readlink" {
				mustSymlink(t, module, exe)
			}
			mapsPath := filepath.Join(dir, "maps")
			maps := "70000000-71000000 r-xp 00000000 fd:01 1001 " + module + "\n"
			if failure != "maps" {
				content := maps
				if failure == "mismatch" {
					content = "70000000-71000000 r-xp 00000000 fd:01 1001 /bin/old-name\n"
				}
				mustWriteFile(t, mapsPath, content)
			}
			resolver := NewUsymResolver()
			resolver.processes[pid] = processELF{path: exe}
			oldMap := &procfs.ProcMap{Pathname: "/previous-map"}
			resolver.procmaps[pid] = sections{oldMap}
			if err := resolver.loadProcMaps(pid, true); err == nil {
				t.Fatal("incomplete snapshot accepted")
			}
			if resolver.processes[pid].module != "" || resolver.procmaps[pid][0] != oldMap {
				t.Fatal("failed snapshot changed cached state")
			}
			if failure == "readlink" {
				mustSymlink(t, module, exe)
			}
			mustWriteFile(t, mapsPath, maps)
			if err := resolver.loadProcMaps(pid, false); err != nil || resolver.procmaps[pid][0] != oldMap {
				t.Fatalf("maps-only fallback did not retain existing mappings: %v", err)
			}
			if err := resolver.loadProcMaps(pid, true); err != nil {
				t.Fatalf("later snapshot: %v", err)
			}
			if got := resolver.processes[pid].module; got != module || resolver.procmaps[pid][0].Pathname != module {
				t.Fatalf("later snapshot = %q, want %q and paired maps", got, module)
			}
			if err := os.Remove(exe); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(mapsPath); err != nil {
				t.Fatal(err)
			}
			if err := resolver.loadProcMaps(pid, true); err != nil || resolver.processes[pid].module != module {
				t.Fatalf("warm snapshot reread process: %v", err)
			}
		})
	}
}
