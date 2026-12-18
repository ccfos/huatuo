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

package main

import (
	"debug/elf"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		panic("usage: go-snapshot <memory-profile-rate>")
	}

	rate, err := strconv.Atoi(os.Args[1])
	if err != nil || (rate != 0 && rate != 1) {
		panic("memory profile rate must be 0 or 1")
	}

	if mode := os.Getenv("MEMSNAPSHOT_PIE_MAPPING"); mode != "" {
		cleanup, err := preparePIEMapping(mode)
		if err != nil {
			panic(err)
		}
		defer func() {
			if err := cleanup(); err != nil {
				panic(err)
			}
		}()
	}

	runtime.MemProfileRate = rate
	// Automatic GC can attribute its bookkeeping objects to the allocating stack.
	// Explicit cycles below publish the workload without introducing that noise.
	debug.SetGCPercent(-1)

	// Let the test observe the container before charging its memory.
	waitForCommand('a')
	primary := allocatePrimary()
	secondary := allocateSecondary()
	allocateReleased()

	// Publish frees as well as allocations before the shell can trigger capture.
	runtime.GC()
	runtime.GC()
	debug.FreeOSMemory()
	// Opt-in churn exercises capture while the target allocates, frees and runs GC.
	if os.Getenv("MEMSNAPSHOT_CHURN") == "1" {
		go func() {
			for {
				block := allocateBlock(2 << 20)
				runtime.KeepAlive(block)
				runtime.GC()
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	fmt.Println("ready")
	waitForCommand('p')

	pressureMiB := 64
	if value := os.Getenv("MEMSNAPSHOT_PRESSURE_MIB"); value != "" {
		pressureMiB, err = strconv.Atoi(value)
		if err != nil || pressureMiB < 1 || pressureMiB > 512 {
			panic("pressure size must be in [1, 512] MiB")
		}
	}
	// Anonymous mmap charges real memory without adding Go heap profile samples.
	pressure, err := syscall.Mmap(
		-1,
		0,
		pressureMiB<<20,
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_ANON,
	)
	if err != nil {
		panic(fmt.Errorf("map pressure memory: %w", err))
	}
	touchPages(pressure)
	fmt.Println("pressure ready")
	waitForCommand('q')
	if err := syscall.Munmap(pressure); err != nil {
		panic(fmt.Errorf("unmap pressure memory: %w", err))
	}

	runtime.KeepAlive(primary)
	runtime.KeepAlive(secondary)
}

func preparePIEMapping(mode string) (func() error, error) {
	if mode != "data" && mode != "split" {
		return nil, fmt.Errorf("unknown PIE mapping mode %q; use data or split", mode)
	}

	executable, err := os.Open("/proc/self/exe")
	if err != nil {
		return nil, fmt.Errorf("open PIE executable: %w", err)
	}
	defer executable.Close()

	file, err := elf.NewFile(executable)
	if err != nil {
		return nil, fmt.Errorf("read PIE ELF metadata: %w", err)
	}
	defer file.Close()
	if file.Type != elf.ET_DYN {
		return nil, fmt.Errorf("PIE mapping mode %q requires -buildmode=pie", mode)
	}

	pageSize := uintptr(os.Getpagesize())
	if mode == "data" {
		// A low address hint puts this data view before the PIE image in maps.
		// The Shell test checks the actual layout before requesting a snapshot.
		address, _, errno := syscall.Syscall6(syscall.SYS_MMAP, 0x10000000,
			pageSize, syscall.PROT_READ, syscall.MAP_PRIVATE, executable.Fd(), 0)
		if errno != 0 {
			return nil, fmt.Errorf("map PIE data page: %w", errno)
		}
		return func() error {
			if _, _, errno := syscall.Syscall(syscall.SYS_MUNMAP, address, pageSize, 0); errno != 0 {
				return fmt.Errorf("unmap PIE data page: %w", errno)
			}
			return nil
		}, nil
	}

	// Only remove execute permission from a header page that contains no code.
	text := file.Section(".text")
	var headerProgram *elf.Prog
	for _, program := range file.Progs {
		if program.Type == elf.PT_LOAD && program.Off == 0 && program.Flags&elf.PF_X != 0 {
			headerProgram = program
			break
		}
	}
	if headerProgram == nil || text == nil || text.Addr < headerProgram.Vaddr+uint64(pageSize) {
		return nil, fmt.Errorf("PIE split mapping requires an executable header page separate from .text")
	}

	var stat syscall.Stat_t
	if err := syscall.Fstat(int(executable.Fd()), &stat); err != nil {
		return nil, fmt.Errorf("stat PIE executable: %w", err)
	}
	path, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return nil, fmt.Errorf("read PIE executable path: %w", err)
	}
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return nil, fmt.Errorf("read PIE process maps: %w", err)
	}
	inode := strconv.FormatUint(stat.Ino, 10)
	for _, line := range strings.Split(string(maps), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[1] != "r-xp" || fields[4] != inode || !strings.HasSuffix(line, " "+path) {
			continue
		}
		offset, err := strconv.ParseUint(fields[2], 16, 64)
		if err != nil || offset != 0 {
			continue
		}
		start, _, ok := strings.Cut(fields[0], "-")
		if !ok {
			continue
		}
		address, err := strconv.ParseUint(start, 16, 64)
		if err != nil {
			return nil, fmt.Errorf("parse PIE header address %q: %w", start, err)
		}
		if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, uintptr(address), pageSize, syscall.PROT_READ); errno != 0 {
			return nil, fmt.Errorf("restrict PIE header page: %w", errno)
		}
		return func() error {
			if _, _, errno := syscall.Syscall(syscall.SYS_MPROTECT, uintptr(address), pageSize,
				syscall.PROT_READ|syscall.PROT_EXEC); errno != 0 {
				return fmt.Errorf("restore PIE header permissions: %w", errno)
			}
			return nil
		}, nil
	}

	return nil, fmt.Errorf("PIE executable has no executable mapping at file offset zero")
}

func waitForCommand(expected byte) {
	var command [1]byte
	if _, err := io.ReadFull(os.Stdin, command[:]); err != nil {
		panic(fmt.Errorf("read command %q: %w", expected, err))
	}
	if command[0] != expected {
		panic(fmt.Sprintf("command = %q, want %q", command[0], expected))
	}
}

// Keep the same allocation PC for both sizes so runtime buckets must be merged.
//
//go:noinline
func allocatePrimary() [6][]byte {
	var blocks [6][]byte
	for i := range blocks {
		size := 2 << 20
		if i >= 4 {
			size = 4 << 20
		}
		blocks[i] = allocateBlock(size)
	}

	return blocks
}

//go:noinline
func allocateSecondary() [3][]byte {
	var blocks [3][]byte
	for i := range blocks {
		blocks[i] = allocateBlock(2 << 20)
	}

	return blocks
}

//go:noinline
func allocateReleased() {
	block := allocateBlock(4 << 20)
	runtime.KeepAlive(block)
}

// The shared leaf makes caller identity part of the aggregation contract.
//
//go:noinline
func allocateBlock(size int) []byte {
	block := make([]byte, size)
	touchPages(block)
	return block
}

func touchPages(memory []byte) {
	for i := 0; i < len(memory); i += os.Getpagesize() {
		memory[i] = 1
	}
}
