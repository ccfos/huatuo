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

package provider

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/pod"
	hostprocess "github.com/ccfos/huatuo/internal/process"
	"github.com/ccfos/huatuo/internal/procfs"
)

// executableFilter identifies processes by executable name and path.
type executableFilter struct {
	// ExecutableName matches the executable basename exactly.
	ExecutableName string
	// ExecutablePrefix matches the beginning of the executable basename and
	// accepts the RHEL platform-python alias for the python prefix.
	ExecutablePrefix string
	// ExecutablePath matches either the executable or an exact command-line argument.
	ExecutablePath string
}

type procInfo struct {
	pid  int
	ppid int
}

// containerRootPIDs returns one root PID per matching process tree in containerID.
func containerRootPIDs(containerID string, filter executableFilter) ([]int, error) {
	if err := filter.validate(); err != nil {
		return nil, err
	}

	cgroupPath, err := pod.ContainerCgroupPathByID(containerID)
	if err != nil {
		return nil, err
	}

	pidMap, err := findProcessesInCgroups(cgroupPath, filter)
	if err != nil {
		return nil, fmt.Errorf("scan container %q processes: %w", containerID, err)
	}

	rootPIDs := make([]int, 0, len(pidMap))
	for pid := range pidMap {
		rootPIDs = append(rootPIDs, pid)
	}
	slices.Sort(rootPIDs)

	return rootPIDs, nil
}

func (f executableFilter) validate() error {
	hasName := f.ExecutableName != ""
	hasPrefix := f.ExecutablePrefix != ""
	if hasName == hasPrefix {
		return errors.New("set exactly one executable name or prefix")
	}

	return nil
}

func (f executableFilter) matchesName(name string) bool {
	if f.ExecutableName != "" {
		return name == f.ExecutableName
	}

	// Discovery must accept the executables that validation accepts, so the
	// RHEL platform-python alias is included here too.
	return hasExecutablePrefix(name, f.ExecutablePrefix)
}

// findProcessesInCgroups keeps one root per matching process tree so callers
// start only one profiler for that tree.
func findProcessesInCgroups(cgroupSuffix string, filter executableFilter) (map[int][]int, error) {
	cgroup, err := cgroups.NewManager()
	if err != nil {
		return nil, err
	}

	pids, err := cgroup.Procs(cgroupSuffix)
	if err != nil {
		return nil, err
	}
	return findProcesses(pids, filter)
}

// findProcesses resolves PIDs through the default procfs mount.
func findProcesses(pids []int32, filter executableFilter) (map[int][]int, error) {
	procRoot := procfs.DefaultPath()
	procFS, err := procfs.NewFS(procRoot)
	if err != nil {
		return nil, fmt.Errorf("open procfs: %w", err)
	}

	return findProcessesInFS(pids, procFS, procRoot, filter)
}

// findProcessesInFS is the test seam. The executable link and the inode check
// share one root, so a caller that mounts procfs elsewhere keeps both lookups
// in the same tree.
func findProcessesInFS(
	pids []int32,
	procFS procfs.FS,
	procRoot string,
	filter executableFilter,
) (map[int][]int, error) {
	targetProcs := make([]procInfo, 0, len(pids))
	for _, rawPID := range pids {
		pid := int(rawPID)

		proc, err := procFS.Proc(pid)
		if processNoLongerExists(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("open proc for PID %d: %w", pid, err)
		}

		resolvedExecutable, err := proc.Executable()
		if processNoLongerExists(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read executable for PID %d: %w", pid, err)
		}
		if resolvedExecutable == "" {
			continue
		}
		matches, err := filter.matchesProcess(proc, resolvedExecutable, filepath.Join(procRoot, strconv.Itoa(pid), "exe"))
		if processNoLongerExists(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("match executable for PID %d: %w", pid, err)
		}
		if !matches {
			continue
		}

		stat, err := proc.Stat()
		if processNoLongerExists(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read stat for PID %d: %w", pid, err)
		}

		targetProcs = append(targetProcs, procInfo{pid: pid, ppid: stat.PPID})
	}

	return groupProcessesByRoot(targetProcs)
}

func groupProcessesByRoot(processes []procInfo) (map[int][]int, error) {
	parents := make(map[int]int, len(processes))
	for _, proc := range processes {
		parents[proc.pid] = proc.ppid
	}

	result := make(map[int][]int)
	for _, proc := range processes {
		root := proc.pid
		parent := proc.ppid
		seen := map[int]struct{}{proc.pid: {}}

		for {
			next, ok := parents[parent]
			if !ok {
				break
			}
			if _, ok := seen[parent]; ok {
				return nil, fmt.Errorf("parent cycle at PID %d", parent)
			}

			seen[parent] = struct{}{}
			root = parent
			parent = next
		}

		result[root] = append(result[root], proc.pid)
	}

	return result, nil
}

// matchesProcess keeps command-line arguments as an alternative path match
// for interpreters. Rule out unrelated paths before inspecting the target root.
func (f executableFilter) matchesProcess(proc procfs.Proc, raw, exeLink string) (bool, error) {
	trimmed := strings.TrimSuffix(raw, procfs.DeletedMarker)
	rawName := f.matchesName(filepath.Base(raw))
	shortName := f.matchesName(filepath.Base(trimmed))
	if !rawName && !shortName {
		return false, nil
	}

	path := f.ExecutablePath
	var args []string
	if path != "" && path != raw && path != trimmed {
		var err error
		args, err = proc.CmdLine()
		if err != nil {
			return false, fmt.Errorf("read cmdline: %w", err)
		}
		if !slices.Contains(args, path) {
			return false, nil
		}
		path = "" // An exact argument already satisfies the path filter.
	}
	if rawName == shortName && (path == "" || raw == trimmed) {
		return true, nil
	}
	paths, err := hostprocess.ResolveExecutablePaths(raw, exeLink)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(paths, func(candidate string) bool { return f.matchesName(filepath.Base(candidate)) }) {
		return false, nil
	}
	if path == "" || slices.Contains(paths, path) {
		return true, nil
	}
	if args == nil {
		args, err = proc.CmdLine()
	}
	if err != nil {
		return false, fmt.Errorf("read cmdline: %w", err)
	}
	return slices.Contains(args, path), nil
}

func processNoLongerExists(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func resolveJavaPIDs(execPath, containerID string) ([]int, error) {
	pids, err := containerRootPIDs(containerID, executableFilter{
		ExecutableName: "java",
		ExecutablePath: execPath,
	})
	if err != nil {
		return nil, err
	}
	if len(pids) == 0 {
		return nil, fmt.Errorf("no Java process in container %q", containerID)
	}
	return pids, nil
}
