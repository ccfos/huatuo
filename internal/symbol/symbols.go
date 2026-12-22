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
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	promprocfs "github.com/prometheus/procfs"
	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/procfs"
)

// symbol is the unified symbol descriptor shared by all resolvers.
type symbol struct {
	Addr   uint64
	Size   uint64 // 0 = unknown (kernel symbols)
	Name   string
	Module string
}

func (s symbol) String() string {
	return fmt.Sprintf("{Addr: %x Name: %s Module: %s}", s.Addr, s.Name, s.Module)
}

// symbols is a symbol slice sorted by Addr ascending.
type (
	symbols  []*symbol
	sections []*procfs.ProcMap
)

var (
	// Tasks share one immutable mount list. A failed discovery can be retried.
	mountsMu     sync.Mutex
	mounts       []string
	mountsInited bool
)

func (syms symbols) sort() {
	sort.Slice(syms, func(i, j int) bool { return syms[i].Addr < syms[j].Addr })
}

func (secs sections) sort() {
	sort.Slice(secs, func(i, j int) bool { return secs[i].StartAddr < secs[j].StartAddr })
}

// find returns the section containing addr from a start-sorted slice, or nil.
func (secs sections) find(addr uint64) *procfs.ProcMap {
	idx := searchFloorIndex(len(secs), func(i int) bool { return uint64(secs[i].StartAddr) > addr })
	if idx < 0 || idx >= len(secs) {
		return nil
	}
	if s := secs[idx]; s.Pathname != "" && addr >= uint64(s.StartAddr) && addr < uint64(s.EndAddr) {
		return s
	}
	return nil
}

// searchFloorIndex returns the index of the largest item that is <= key.
// The callback should return true when item[index] > key.
func searchFloorIndex(n int, isGreater func(index int) bool) int {
	if n == 0 {
		return -1
	}
	return sort.Search(n, isGreater) - 1
}

// floorSym returns the last symbol with Addr <= key, or nil.
func (syms symbols) floorSym(key uint64) *symbol {
	idx := searchFloorIndex(len(syms), func(i int) bool { return syms[i].Addr > key })
	if idx < 0 || idx >= len(syms) {
		return nil
	}
	return syms[idx]
}

func isLibPath(path string) bool {
	// Only absolute paths can refer to an ELF. Exclude pseudo-files as well.
	switch path {
	case "//anon", "/dev/zero", "/anon_hugepage", "/SYSV":
		return false
	}
	return strings.HasPrefix(path, "/")
}

// ProcMaps rejoins whitespace-separated fields, which can change the name
// used to open a mapped file. Keep the pathname from the same snapshot.
func parseMaps(pid uint32) (sections, error) {
	path := procfs.Path(strconv.FormatUint(uint64(pid), 10), "maps")
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var mappings sections
	scanner := bufio.NewScanner(file)
	scanner.Split(scanMapsLine)
	for scanner.Scan() {
		mapping, err := parseMapsLine(scanner.Text())
		if err != nil {
			return nil, fmt.Errorf("parse %s line %d: %w", path, len(mappings)+1, err)
		}
		mappings = append(mappings, mapping)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s line %d: %w", path, len(mappings)+1, err)
	}

	return mappings, nil
}

// A carriage return before the terminating LF belongs to the pathname.
func scanMapsLine(data []byte, atEOF bool) (int, []byte, error) {
	if end := bytes.IndexByte(data, '\n'); end >= 0 {
		return end + 1, data[:end], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}

	return 0, nil, nil
}

func parseMapsLine(line string) (*procfs.ProcMap, error) {
	var fields [5]string
	for i := range fields {
		line = strings.TrimLeft(line, " \t")
		if line == "" {
			return nil, fmt.Errorf("%w: truncated mapping", promprocfs.ErrFileParse)
		}
		end := strings.IndexAny(line, " \t")
		if end < 0 {
			end = len(line)
		}
		fields[i], line = line[:end], line[end:]
	}

	lo, hi, ok := strings.Cut(fields[0], "-")
	if !ok {
		return nil, fmt.Errorf("%w: invalid address range %q", promprocfs.ErrFileParse, fields[0])
	}
	start, err := strconv.ParseUint(lo, 16, strconv.IntSize)
	if err != nil {
		return nil, fmt.Errorf("start address: %w", err)
	}
	end, err := strconv.ParseUint(hi, 16, strconv.IntSize)
	if err != nil {
		return nil, fmt.Errorf("end address: %w", err)
	}
	if start >= end {
		return nil, fmt.Errorf("%w: invalid address range %q", promprocfs.ErrFileParse, fields[0])
	}

	perms := fields[1]
	if len(perms) < 4 {
		return nil, fmt.Errorf("%w: invalid permissions %q", promprocfs.ErrFileParse, perms)
	}
	offset, err := strconv.ParseUint(fields[2], 16, 63)
	if err != nil {
		return nil, fmt.Errorf("file offset: %w", err)
	}

	majorText, minorText, ok := strings.Cut(fields[3], ":")
	if !ok {
		return nil, fmt.Errorf("%w: invalid device %q", promprocfs.ErrFileParse, fields[3])
	}
	major, err := strconv.ParseUint(majorText, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("device major: %w", err)
	}
	minor, err := strconv.ParseUint(minorText, 16, 32)
	if err != nil {
		return nil, fmt.Errorf("device minor: %w", err)
	}
	inode, err := strconv.ParseUint(fields[4], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("inode: %w", err)
	}

	return &procfs.ProcMap{
		StartAddr: uintptr(start),
		EndAddr:   uintptr(end),
		Perms: &promprocfs.ProcMapPermissions{
			Read:    strings.Contains(perms, "r"),
			Write:   strings.Contains(perms, "w"),
			Execute: strings.Contains(perms, "x"),
			Private: strings.Contains(perms, "p"),
			Shared:  strings.Contains(perms, "s"),
		},
		Offset:   int64(offset),
		Dev:      unix.Mkdev(uint32(major), uint32(minor)),
		Inode:    inode,
		Pathname: strings.TrimLeft(line, " \t"),
	}, nil
}

func xfsMountPoints() ([]string, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, err
	}

	mountInfo, err := fs.GetMounts()
	if err != nil {
		return nil, err
	}

	if inContainer, _ := process.IsInContainer(os.Getpid()); inContainer {
		if host, err := fs.GetProcMounts(1); err == nil {
			if points := uniqueXfsMounts(host); len(points) > 0 {
				log.Infof("symbol: discovered %d host xfs mount(s): %v", len(points), points)
				return points, nil
			}
		}
	}
	return uniqueXfsMounts(mountInfo), nil
}

// Preserve mount order because matchXfsMount returns the first matching prefix.
func uniqueXfsMounts(mountInfo []*promprocfs.MountInfo) []string {
	points := make([]string, 0, len(mountInfo))
	seen := make(map[string]bool, len(mountInfo))
	for _, mount := range mountInfo {
		if mount == nil || mount.FSType != "xfs" {
			continue
		}
		point := filepath.Clean(mount.MountPoint)
		if !seen[point] {
			points = append(points, point)
			seen[point] = true
		}
	}
	return points
}

func initXfsMounts() error {
	mountsMu.Lock()
	defer mountsMu.Unlock()
	if mountsInited {
		return nil
	}

	xfsMounts, err := xfsMountPoints()
	if err != nil {
		return err
	}

	mounts = xfsMounts
	mountsInited = true
	log.Infof("symbol: discovered %d xfs mount(s): %v", len(mounts), mounts)
	return nil
}

func matchXfsMount(path string, xfsMounts []string) string {
	for _, mount := range xfsMounts {
		if path == mount || strings.HasPrefix(path, strings.TrimRight(mount, "/")+"/") {
			return mount
		}
	}

	// Paths outside known XFS mounts need no XFS discriminator in the ELF cache key.
	return ""
}

func lowerDirFromMountInfo(pid uint32) (string, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return "", err
	}

	mountInfo, err := fs.GetProcMounts(int(pid))
	if err != nil {
		return "", err
	}

	for _, mount := range mountInfo {
		if mount == nil || mount.FSType != "overlay" {
			continue
		}

		if lowerDir := mount.SuperOptions["lowerdir"]; lowerDir != "" {
			last := strings.LastIndexByte(lowerDir, ':') + 1
			return filepath.Clean(lowerDir[last:]), nil
		}
	}

	return "", fmt.Errorf("lowerdir not found for pid %d", pid)
}
