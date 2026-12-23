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

//go:build !didi

package pod

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"

	"github.com/cilium/ebpf/btf"
	mapset "github.com/deckarep/golang-set"
)

// XXX go:generate go run -mod=mod github.com/cilium/ebpf/cmd/bpf2go -target amd64 cgroupCssGather $BPF_DIR/cgroup_css_sync.c -- $BPF_INCLUDE
// use the huatuo bpf framework:
//
//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/cgroup_css_sync.c -o $BPF_DIR/cgroup_css_sync.o

func init() {
	cgroupCSSCacheInit = cgroupInitSubSysIDs
	cgroupCSSCacheSync = cgroupCssExistedSync
	cgroupCSSCacheEvent = updateCgroupCSSCache
}

func updateCgroupCSSCache(data *containerCssPerfEvent, containerID string) {
	log.Debugf("sync container css data: %+v", data)

	switch data.Operation {
	case abi.CgroupCSSOperationUpdate:
		_ = cgroupUpdateOrCreateCssData(data, containerID)
	case abi.CgroupCSSOperationRemove:
		_ = cgroupDeleteCssData(data, containerID)
	default:
		log.Errorf("unsupported cgroup CSS operation: %+v", data)
	}
}

func parseContainerCSS(containerID string) (map[string]uint64, error) {
	msg := make(map[string]uint64)
	cssList := cgroupListCssDataByKnode(containerID)
	for _, css := range cssList {
		msg[css.SubSys] = css.CSS
	}

	return msg, nil
}

const (
	kubeletContainerIDKnodeNameMinlen = 64
)

var (
	cgroupv1SubSysName        = []string{subsystem.SubsystemCPU, subsystem.SubsystemCPUAcct, subsystem.SubsystemCPUSet, subsystem.SubsystemMemory, subsystem.SubsystemBlkIO}
	cgroupv1NotifyFile        = "cgroup.clone_children"
	cgroupv2NotifyFile        = "memory.current"
	cgroupCssID2SubSysNameMap = map[int]string{}
	cgroupCssMetaDataMap      sync.Map
)

type containerCssMetaData struct {
	CSS         uint64
	CgroupID    uint64
	SubSys      string
	Cgroup      uint64
	CgroupRoot  int32
	CgroupLevel int32
	ContainerID string
}

func cgroupListCssDataByKnode(containerID string) []*containerCssMetaData {
	res := []*containerCssMetaData{}
	cgroupCssMetaDataMap.Range(func(k, v any) bool {
		if m, ok := v.(*containerCssMetaData); ok {
			if m.ContainerID == containerID {
				res = append(res, m)
			}
		}
		return true
	})
	return res
}

func cgroupUpdateOrCreateCssData(data *containerCssPerfEvent, containerID string) error {
	if containerID == "" {
		return fmt.Errorf("knode name is not containterID")
	}

	for index, css := range data.CSS {
		if css == 0 {
			continue
		}

		if sysName, ok := cgroupCssID2SubSysNameMap[index]; ok {
			m := &containerCssMetaData{
				CSS:         css,
				CgroupID:    data.CgroupID,
				Cgroup:      data.Cgroup,
				CgroupRoot:  data.CgroupRoot,
				CgroupLevel: data.CgroupLevel,
				ContainerID: containerID,
				SubSys:      sysName,
			}
			log.Debugf("update container css data: %+v", m)
			cgroupCssMetaDataMap.Store(css, m)
		}
	}

	return nil
}

func cgroupDeleteCssData(data *containerCssPerfEvent, containerID string) error {
	if containerID == "" {
		return fmt.Errorf("knode name is not containterID")
	}

	for index, css := range data.CSS {
		if css == 0 {
			continue
		}

		if _, ok := cgroupCssID2SubSysNameMap[index]; ok {
			m, loaded := cgroupCssMetaDataMap.Load(css)
			if loaded && m.(*containerCssMetaData).CgroupID == data.CgroupID &&
				m.(*containerCssMetaData).ContainerID == containerID &&
				cgroupCssMetaDataMap.CompareAndDelete(css, m) {
				log.Debugf("delete container css data: %+v", m)
			}
		}
	}

	return nil
}

func cgroupRootNotify(realRoot, name string, reader bpf.PerfEventReader) error {
	if err := filepath.WalkDir(realRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path != realRoot {
				return nil // ignore error for container destroy, but not for root path
			}
			return err
		}
		// for containerd, the length of cgroup name is 85
		// for docker, it is 64
		if !d.IsDir() || len(d.Name()) < kubeletContainerIDKnodeNameMinlen {
			return nil
		}

		// Match container ID format only; skip pod-level .slice dirs
		// whose names can also be ≥64 chars (e.g. kubepods-burstable-podXXX.slice).
		if !kubeletContainerIDRegexp.MatchString(d.Name()) {
			return nil
		}

		notifyPath := filepath.Join(path, name)
		if err := syncCgroupCSSFile(notifyPath, reader); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}

		log.Debugf("read cgroup path: %s", notifyPath)
		return filepath.SkipDir
	}); err != nil {
		var e *os.PathError
		if errors.As(err, &e) && errors.Is(e.Err, syscall.ENOENT) {
			return nil
		}

		return err
	}

	return nil
}

func cgroupCssNotifyFile(reader bpf.PerfEventReader) error {
	switch cgroups.CgroupMode() {
	case cgroups.Legacy, cgroups.Hybrid:
		rootSet := mapset.NewSet()
		for _, subsys := range cgroupv1SubSysName {
			root := cgroups.RootFsFilePath(subsys)
			realRoot, err := filepath.EvalSymlinks(root)
			if err != nil {
				continue
			}

			if rootSet.Contains(realRoot) {
				continue
			}

			rootSet.Add(realRoot)

			if err := cgroupRootNotify(realRoot, cgroupv1NotifyFile, reader); err != nil {
				return err
			}
		}
	case cgroups.Unified:
		return cgroupRootNotify(cgroups.RootfsDefaultPath(), cgroupv2NotifyFile, reader)
	}
	return nil
}

func syncCgroupCSSFile(path string, reader bpf.PerfEventReader) error {
	if _, err := os.ReadFile(path); err != nil {
		return fmt.Errorf("read cgroup notification file %q: %w", path, err)
	}

	// The kprobe has completed when ReadFile returns. Drain before the next
	// notification so a large hierarchy cannot overflow the startup perf ring.
	batch, err := reader.ReadBatch(func() any { return new(containerCssPerfEvent) },
		bpf.WithReadBatchDeadline(time.Now()))
	for _, event := range batch.Events {
		data := event.(*containerCssPerfEvent)
		updateCgroupCSSCache(data, extractContainerID(bytesutil.ToStr(data.KnodeName[:])))
	}
	if err != nil {
		return fmt.Errorf("read CSS sync for %q: %w", path, err)
	}
	if batch.LostSamples != 0 {
		return fmt.Errorf("CSS sync for %q: %w", path, &bpf.PerfEventSamplesLostError{Count: batch.LostSamples})
	}
	return nil
}

var (
	cgroupSubSysInitMu sync.Mutex
	cgroupSubSysLoader = loadCgroupSubSysIDs
)

func cgroupInitSubSysIDs() error {
	cgroupSubSysInitMu.Lock()
	defer cgroupSubSysInitMu.Unlock()
	if len(cgroupCssID2SubSysNameMap) != 0 {
		return nil
	}
	// A temporary BTF or FD failure must not poison later subscribers.
	return cgroupSubSysLoader()
}

func loadCgroupSubSysIDs() error {
	spec, err := btf.LoadSpec("/sys/kernel/btf/vmlinux")
	if err != nil {
		return fmt.Errorf("load kernel BTF: %w", err)
	}

	var subsystems *btf.Enum
	if err := spec.TypeByName("cgroup_subsys_id", &subsystems); err != nil {
		return fmt.Errorf("find cgroup_subsys_id in kernel BTF: %w", err)
	}

	ids, err := cgroupSubSysIDNameMap(subsystems.Values)
	if err != nil {
		return err
	}

	cgroupCssID2SubSysNameMap = ids
	return nil
}

func cgroupSubSysIDNameMap(values []btf.EnumValue) (map[int]string, error) {
	ids := make(map[int]string, len(values))
	nameIDs := make(map[string]int, len(values))
	for _, value := range values {
		name, ok := strings.CutSuffix(value.Name, "_cgrp_id")
		if !ok {
			continue
		}
		if value.Value >= uint64(len(containerCssPerfEvent{}.CSS)) {
			continue
		}

		// Kernel BTF calls this controller io, while cgroup v1 paths and the
		// project's canonical subsystem key use blkio.
		if name == "io" {
			name = subsystem.SubsystemBlkIO
		}

		id := int(value.Value)
		if previous, ok := ids[id]; ok {
			return nil, fmt.Errorf(
				"cgroup subsystem id %d maps to both %q and %q",
				id,
				previous,
				name,
			)
		}
		if previous, ok := nameIDs[name]; ok {
			return nil, fmt.Errorf(
				"cgroup subsystem %q maps to both ids %d and %d",
				name,
				previous,
				id,
			)
		}

		ids[id] = name
		nameIDs[name] = id
	}

	if len(ids) == 0 {
		return nil, errors.New("cgroup_subsys_id has no subsystem values")
	}

	return ids, nil
}

func cgroupCssExistedSync() error {
	cssBpf, err := bpf.LoadBPF("cgroup_css_sync.o", nil)
	if err != nil {
		return fmt.Errorf("load bpf: %w", err)
	}
	defer cssBpf.Close()

	if err := cssBpf.AttachWithOptions([]bpf.AttachOption{
		{
			ProgramName: "bpf_cgroup_subsys_state_prog",
			Symbol:      "cgroup_clone_children_read",
		},
		{
			ProgramName: "bpf_cgroup_subsys_state_prog",
			Symbol:      "memory_current_read",
		},
	}); err != nil {
		return err
	}

	reader, err := cssBpf.EventPipeByName(context.Background(), "cgroup_perf_events", bpf.DefaultPerfEventBufferBytes)
	if err != nil {
		return err
	}
	defer reader.Close()

	return cgroupCssNotifyFile(reader)
}

// ContainerCSSBySubsys returns a paired CSS address and cgroup ID for one
// container subsystem. A missing cache entry triggers one BPF sync.
// This function is compatible with the shared cgroup lifecycle initialization.
func ContainerCSSBySubsys(containerID, subsysName string) (CgroupCSSRef, error) {
	if containerID == "" {
		return CgroupCSSRef{}, nil
	}

	// Ensure subsystem IDs are initialized
	if err := cgroupInitSubSysIDs(); err != nil {
		return CgroupCSSRef{}, fmt.Errorf("init subsystem IDs: %w", err)
	}

	// Check if CSS data already exists in cache
	cssList := cgroupListCssDataByKnode(containerID)
	for _, css := range cssList {
		if css.SubSys == subsysName {
			return containerCSSRef(css, containerID)
		}
	}

	// CSS not found in cache, trigger one-time collection
	if err := syncContainerCSS(containerID, subsysName); err != nil {
		return CgroupCSSRef{}, fmt.Errorf("sync container CSS: %w", err)
	}

	// Retry lookup after sync
	cssList = cgroupListCssDataByKnode(containerID)
	for _, css := range cssList {
		if css.SubSys == subsysName {
			return containerCSSRef(css, containerID)
		}
	}

	return CgroupCSSRef{}, fmt.Errorf("container %q CSS for subsystem %q not found", containerID, subsysName)
}

func containerCSSRef(css *containerCssMetaData, containerID string) (CgroupCSSRef, error) {
	if css.CSS == 0 || css.CgroupID == 0 {
		return CgroupCSSRef{}, fmt.Errorf("container %q %s CSS identity is incomplete: address=%#x cgroup_id=%#x",
			containerID, css.SubSys, css.CSS, css.CgroupID)
	}
	return CgroupCSSRef{CSSAddr: css.CSS, CgroupID: css.CgroupID}, nil
}

// syncContainerCSS triggers a one-time BPF-based CSS collection for a specific container.
// It finds the container's cgroup path, reads a notification file to trigger the BPF program,
// and waits for the CSS data to be populated.
func syncContainerCSS(containerID, subsysName string) error {
	// Find container cgroup path
	cgroupPath, err := findContainerCgroupPath(containerID, subsysName)
	if err != nil {
		return fmt.Errorf("find container cgroup path: %w", err)
	}

	if cgroupPath == "" {
		return fmt.Errorf("container %q cgroup path not found", containerID)
	}

	// Load BPF for one-time sync (similar to cgroupCssExistedSync but targeted)
	if err := triggerContainerCSSSync(cgroupPath); err != nil {
		return fmt.Errorf("trigger CSS sync: %w", err)
	}

	return nil
}

// findContainerCgroupPath resolves the container's kernel cgroup membership on this host.
func findContainerCgroupPath(containerID, subsysName string) (string, error) {
	paths, err := containerCgroupPathsByID(containerID)
	if err != nil {
		return "", err
	}

	mode := cgroups.CgroupMode()
	membershipPath, err := cgroupMembershipForSubsystem(paths, mode, subsysName)
	if err != nil {
		return "", fmt.Errorf("resolve container %q CSS membership: %w", containerID, err)
	}
	root, notifyFile := cgroups.RootfsDefaultPath(), cgroupv2NotifyFile
	if mode == cgroups.Legacy || mode == cgroups.Hybrid {
		root, notifyFile = cgroups.RootFsFilePath(subsysName), cgroupv1NotifyFile
	}
	return resolveCgroupFilesystemPath(root, membershipPath, notifyFile)
}

func cgroupMembershipForSubsystem(paths *cgroups.ProcessPaths, mode cgroups.Mode, subsysName string) (string, error) {
	if paths == nil {
		return "", errors.New("missing process cgroup membership")
	}
	switch mode {
	case cgroups.Legacy, cgroups.Hybrid:
		membershipPath := paths.Controllers[subsysName]
		if membershipPath == "" {
			return "", fmt.Errorf("no %s cgroup v1 membership", subsysName)
		}
		// A v1 hierarchy only reports its own controllers. Reading CPU's
		// notification file cannot populate a missing memory CSS entry.
		return membershipPath, nil
	case cgroups.Unified:
		if paths.Unified == "" {
			return "", errors.New("no cgroup v2 membership")
		}
		return paths.Unified, nil
	default:
		return "", fmt.Errorf("unsupported cgroup mode %d", mode)
	}
}

func resolveCgroupFilesystemPath(root, membershipPath, notifyFile string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve cgroup root %q: %w", root, err)
	}

	cgroupPath := filepath.Join(realRoot, strings.TrimPrefix(membershipPath, "/"))
	notifyPath := filepath.Join(cgroupPath, notifyFile)
	if _, err := os.Stat(notifyPath); err != nil {
		return "", fmt.Errorf("access cgroup notification file %q: %w", notifyPath, err)
	}

	return cgroupPath, nil
}

// triggerContainerCSSSync loads BPF and triggers CSS collection for a specific cgroup path.
func triggerContainerCSSSync(cgroupPath string) error {
	// Load BPF for CSS collection
	cssBpf, err := bpf.LoadBPF("cgroup_css_sync.o", nil)
	if err != nil {
		return fmt.Errorf("load BPF: %w", err)
	}
	defer cssBpf.Close()

	// Attach BPF programs
	if err := cssBpf.AttachWithOptions([]bpf.AttachOption{
		{
			ProgramName: "bpf_cgroup_subsys_state_prog",
			Symbol:      "cgroup_clone_children_read",
		},
		{
			ProgramName: "bpf_cgroup_subsys_state_prog",
			Symbol:      "memory_current_read",
		},
	}); err != nil {
		return fmt.Errorf("attach BPF: %w", err)
	}

	// Create event reader
	reader, err := cssBpf.EventPipeByName(context.Background(), "cgroup_perf_events", bpf.DefaultPerfEventBufferBytes)
	if err != nil {
		return fmt.Errorf("create event pipe: %w", err)
	}
	defer reader.Close()

	// Trigger notification by reading the file
	var notifyFile string
	switch cgroups.CgroupMode() {
	case cgroups.Legacy, cgroups.Hybrid:
		notifyFile = cgroupv1NotifyFile
	case cgroups.Unified:
		notifyFile = cgroupv2NotifyFile
	}

	notifyPath := filepath.Join(cgroupPath, notifyFile)
	if err := syncCgroupCSSFile(notifyPath, reader); err != nil {
		return err
	}

	log.Debugf("triggered CSS sync for cgroup path: %s", cgroupPath)

	return nil
}
