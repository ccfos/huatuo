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

package autotracing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/paths"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/toolstream"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"

	"github.com/google/cadvisor/utils/cpuload/netlink"
	"github.com/prometheus/procfs"
	"github.com/shirou/gopsutil/v4/process"
)

func init() {
	tracing.RegisterEventTracing(types.TracerNameDLoad, newDload)
}

func newDload() (*tracing.EventTracingAttr, error) {
	tracer, err := newDloadTracing(configSnapshot())
	if err != nil {
		return nil, err
	}

	return &tracing.EventTracingAttr{
		TracingData: tracer,
		Interval:    30,
		Flag:        tracing.FlagTracing,
	}, nil
}

type containerDloadInfo struct {
	cpuPath     string
	cgroupName  string
	container   *pod.Container
	runnableAvg [2]uint64
	loadAvg     [2]float64
	dLoadAvg    [2]uint64
	dLoad       [2]float64
	isSeen      bool
	lastTraceAt time.Time
}

// DloadLoadStats contains the measured cgroup v1 load statistics for an event.
type DloadLoadStats struct {
	NrSleeping        uint64  `json:"nr_sleeping"`
	NrRunning         uint64  `json:"nr_running"`
	NrStopped         uint64  `json:"nr_stopped"`
	NrUninterruptible uint64  `json:"nr_uninterruptible"`
	NrIoWait          uint64  `json:"nr_iowait"`
	LoadAvg           float64 `json:"load_avg"`
	DLoadAvg          float64 `json:"dload_avg"`
}

// DloadTask keeps thread identity and capture scope alongside its leaf-first stack.
type DloadTask struct {
	Scope observation.Scope      `json:"scope"`
	TID   int32                  `json:"tid"`
	Comm  string                 `json:"comm"`
	Stack [][]types.ProfileFrame `json:"stack"`
	// Keep the diagnostic even when the raw trace exceeds profile limits.
	RawStack string `json:"raw_stack,omitempty"`
}

// DloadTracingData contains task stacks and any available load statistics.
type DloadTracingData struct {
	*DloadLoadStats
	Threshold  uint64      `json:"threshold"`
	KnownIssue string      `json:"known_issue"`
	TaskStacks []DloadTask `json:"task_stacks"`

	ProfileType   string             `json:"profile_type"`
	ProfileStatus dloadProfileStatus `json:"profile_status"`
	ProfileError  string             `json:"profile_error,omitempty"`
}

type dloadTracing struct {
	containers map[string]*containerDloadInfo
	interval   time.Duration
	threshold  dloadThreshold
}

type dloadThreshold struct {
	load             int64
	minTraceInterval time.Duration
	isDebug          bool
}

func newDloadTracing(config *Config) (*dloadTracing, error) {
	if config.Dload.Interval <= 0 {
		return nil, errors.New("dload sampling interval must be positive")
	}
	if config.Dload.IntervalTracing < 0 {
		return nil, errors.New("dload tracing interval must be non-negative")
	}
	if config.Dload.ThresholdLoad < 0 {
		return nil, errors.New("dload threshold must be non-negative")
	}

	return &dloadTracing{
		containers: make(map[string]*containerDloadInfo),
		interval:   time.Duration(config.Dload.Interval) * time.Second,
		threshold: dloadThreshold{
			load:             config.Dload.ThresholdLoad,
			minTraceInterval: time.Duration(config.Dload.IntervalTracing) * time.Second,
			isDebug:          config.Dload.EnableDebug,
		},
	}, nil
}

func (d *dloadTracing) reconcileContainers(containers map[string]*pod.Container) {
	for _, info := range d.containers {
		info.isSeen = false
	}
	for _, container := range containers {
		info, ok := d.containers[container.ID]
		if ok {
			if info.cgroupName != container.CgroupPath {
				// A new cgroup must not inherit the old path's measurements.
				info.runnableAvg = [2]uint64{}
				info.loadAvg = [2]float64{}
				info.dLoadAvg = [2]uint64{}
				info.dLoad = [2]float64{}
			}
			info.cgroupName = container.CgroupPath
			info.cpuPath = paths.Path(subsystem.SubsystemCPU, container.CgroupPath)
			info.container = container
			info.isSeen = true
			continue
		}

		d.containers[container.ID] = &containerDloadInfo{
			cpuPath:    paths.Path(subsystem.SubsystemCPU, container.CgroupPath),
			cgroupName: container.CgroupPath,
			container:  container,
			isSeen:     true,
		}
	}
	for id, info := range d.containers {
		if !info.isSeen {
			delete(d.containers, id)
		}
	}
}

func (d *dloadTracing) shouldTrace(container *containerDloadInfo, sampledAt time.Time) bool {
	if d.threshold.isDebug {
		return true
	}
	if container.dLoad[0] <= float64(d.threshold.load) {
		return false
	}
	if sampledAt.Sub(container.lastTraceAt) < d.threshold.minTraceInterval {
		return false
	}

	return true
}

func (d *dloadTracing) selectTraceTarget(
	sampledAt time.Time,
) (*containerDloadInfo, *DloadLoadStats, error) {
	n, err := netlink.New()
	if err != nil {
		return nil, nil, fmt.Errorf("open dload netlink connection: %w", err)
	}
	defer n.Stop()

	for _, container := range d.containers {
		stats, err := n.GetCpuLoad(container.cgroupName, container.cpuPath)
		if err != nil {
			log.WithError(err).
				WithField("container_id", container.container.ID).
				WithField("hostname", container.container.Hostname).
				Debug("failed to read container cpu load")
			continue
		}

		updateLoad(container, stats.NrRunning, stats.NrUninterruptible)
		if !d.shouldTrace(container, sampledAt) {
			continue
		}

		log.WithField("container_id", container.container.ID).
			WithField("threshold", d.threshold.load).
			WithField("load_average", container.loadAvg[0]).
			WithField("dload_average", container.dLoad[0]).
			Info("dload threshold exceeded")
		return container, &DloadLoadStats{
			NrSleeping:        stats.NrSleeping,
			NrRunning:         stats.NrRunning,
			NrStopped:         stats.NrStopped,
			NrUninterruptible: stats.NrUninterruptible,
			NrIoWait:          stats.NrIoWait,
			LoadAvg:           container.loadAvg[0],
			DLoadAvg:          container.dLoad[0],
		}, nil
	}

	return nil, nil, nil
}

func (d *dloadTracing) traceDebugContainer(
	ctx context.Context,
	containers map[string]*pod.Container,
	profileSocketPath string,
) error {
	for _, container := range containers {
		if container.CgroupPath == "" || container.CgroupPath == "/" {
			continue
		}

		return d.buildAndSave(ctx, container, nil, time.Time{}, profileSocketPath)
	}

	return nil
}

type dloadTaskStack struct {
	tid       int32
	tgid      int32
	eventName string
	comm      string
	raw       string
	// Shared by the event and the optional profile for this snapshot only.
	frames []types.ProfileFrame
}

func (t *dloadTaskStack) kernelFrames() ([]types.ProfileFrame, error) {
	if t.frames == nil {
		frames, err := dloadKernelFrames(t.raw)
		if err != nil {
			return nil, err
		}
		t.frames = frames
	}
	return t.frames, nil
}

func (d *DloadTracingData) appendTasks(scope observation.Scope, tasks []dloadTaskStack) {
	for i := range tasks {
		t := &tasks[i]
		task := DloadTask{Scope: scope, TID: t.tid, Comm: t.eventName}
		frames, err := t.kernelFrames()
		if err != nil {
			task.RawStack = t.raw
		} else {
			// procfs gives one line per physical frame. The profile stores them root first.
			task.Stack = make([][]types.ProfileFrame, len(frames))
			for j := range frames {
				task.Stack[len(frames)-1-j] = frames[j : j+1 : j+1]
			}
		}
		d.TaskStacks = append(d.TaskStacks, task)
	}
}

// Keep the container text format expected by existing issue patterns.
func dloadMatcherText(tasks []dloadTaskStack) string {
	if len(tasks) == 0 {
		return ""
	}
	var stacks bytes.Buffer
	stacks.WriteString("\nstacktrace of D task in cgroup:\n")
	for i := range tasks {
		task := &tasks[i]
		fmt.Fprintf(&stacks, "Comm: %s\tPid: %d\n%s\n", task.eventName, task.tid, task.raw)
	}
	return stacks.String()
}

func (d *dloadTracing) buildAndSave(
	ctx context.Context,
	container *pod.Container,
	loadStats *DloadLoadStats,
	sampledAt time.Time,
	profileSocketPath string,
) error {
	startedTimestamp := timeutil.Now()
	profilingEnabled := profileSocketPath != ""
	cgroupTasks, err := d.collectTaskStacks(observation.ScopeTypeContainer, container.CgroupPath, profilingEnabled)
	if err != nil {
		// The v2 debug path can select a container just before its cgroup disappears.
		if loadStats == nil && errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("capture container task stacks: %w", err)
	}

	if len(cgroupTasks) == 0 && !d.threshold.isDebug {
		return nil
	}

	hostTasks, err := d.collectTaskStacks(observation.ScopeTypeHost, "", profilingEnabled)
	if err != nil {
		return fmt.Errorf("capture host task stacks: %w", err)
	}
	return d.publishAndSaveDloadEvent(ctx, container, loadStats, startedTimestamp, sampledAt, cgroupTasks, hostTasks, profileSocketPath)
}

func (d *dloadTracing) publishAndSaveDloadEvent(
	ctx context.Context,
	container *pod.Container,
	loadStats *DloadLoadStats,
	startedTimestamp timeutil.Timestamp, sampledAt time.Time,
	cgroupTasks, hostTasks []dloadTaskStack,
	profileSocketPath string,
) error {
	containerMetadata := container.ObservationMetadata()
	taskID := observation.NewID()

	data := &DloadTracingData{
		DloadLoadStats: loadStats,
		Threshold:      uint64(d.threshold.load),
		TaskStacks:     make([]DloadTask, 0, len(cgroupTasks)+len(hostTasks)),
		ProfileType:    profiling.ProfileTypeID(profiling.ProfileNameDload, profiling.DloadTasks),
		ProfileStatus:  dloadProfileDisabled,
	}

	data.appendTasks(observation.ScopeTypeContainer, cgroupTasks)
	data.appendTasks(observation.ScopeTypeHost, hostTasks)

	// Check if this is caused by known issues.
	cfg := configSnapshot()
	knownIssue, _ := matcher.Classify(cfg.IssuesList, dloadMatcherText(cgroupTasks))
	data.KnownIssue = knownIssue

	if profileSocketPath != "" {
		published, err := publishDloadSnapshot(ctx, profileSocketPath, taskID, &containerMetadata, startedTimestamp.Time, cgroupTasks, hostTasks)
		switch {
		case err != nil:
			data.ProfileStatus = dloadProfileFailed
			data.ProfileError = err.Error()
			log.WithField("tracer_task_id", taskID).
				WithField("profile_error", data.ProfileError).
				Warn("dload profile publication failed")
		case published:
			data.ProfileStatus = dloadProfileReady
		default:
			data.ProfileStatus = dloadProfileEmpty
		}
	}

	if err := tracing.Save(&tracing.WriteRequest{
		TracerName:        types.TracerNameDLoad,
		TracerTaskID:      taskID,
		TracerID:          taskID,
		ContainerMetadata: &containerMetadata,
		StartedTimestamp:  startedTimestamp,
		ObservedTimestamp: timeutil.Timestamp{Time: sampledAt},
		TracerData:        data,
		TracerRunType:     types.TracerRunTypeAutotracing,
	}); err != nil {
		return fmt.Errorf("save dload trace %s: %w", taskID, err)
	}
	return nil
}

const (
	loadFractionBits = 11
	fixedOne         = 1 << loadFractionBits
	expOneMinute     = 1884
	expFiveMinutes   = 2014
)

func calcLoad(load, exp, active uint64) uint64 {
	newLoad := load*exp + active*(fixedOne-exp)
	newLoad += 1 << (loadFractionBits - 1)

	return newLoad / fixedOne
}

func calcLoadAvg(previous [2]uint64, active uint64) [2]uint64 {
	active *= fixedOne

	return [2]uint64{
		calcLoad(previous[0], expOneMinute, active),
		calcLoad(previous[1], expFiveMinutes, active),
	}
}

func loadInt(load uint64) uint64 {
	return load >> loadFractionBits
}

func loadFraction(load uint64) uint64 {
	return loadInt((load & (fixedOne - 1)) * 100)
}

func loadAverages(averages [2]uint64, offset uint64, shift int) [2]float64 {
	loads := [2]uint64{
		(averages[0] + offset) << shift,
		(averages[1] + offset) << shift,
	}

	return [2]float64{
		float64(loadInt(loads[0])) + float64(loadFraction(loads[0]))/100,
		float64(loadInt(loads[1])) + float64(loadFraction(loads[1]))/100,
	}
}

func updateLoad(info *containerDloadInfo, nrRunning, nrUninterruptible uint64) {
	info.runnableAvg = calcLoadAvg(info.runnableAvg, nrRunning+nrUninterruptible)
	info.loadAvg = loadAverages(info.runnableAvg, fixedOne/200, 0)
	info.dLoadAvg = calcLoadAvg(info.dLoadAvg, nrUninterruptible)
	info.dLoad = loadAverages(info.dLoadAvg, fixedOne/200, 0)
}

func pidStack(pid int32) string {
	data, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stack", pid))
	return string(data)
}

func cgroupHostTasks(scope observation.Scope, path string) ([]int32, error) {
	switch scope {
	case observation.ScopeTypeContainer:
		cgroup, err := cgroups.NewManager()
		if err != nil {
			return nil, err
		}

		return cgroup.Pids(path)
	case observation.ScopeTypeHost:
		procs, err := procfs.AllProcs()
		if err != nil {
			return nil, err
		}

		pidList := make([]int32, 0, len(procs))
		for _, p := range procs {
			pidList = append(pidList, int32(p.PID))
		}
		return pidList, nil
	default:
		return nil, fmt.Errorf("unsupported task scope %q", scope)
	}
}

func (d *dloadTracing) collectTaskStacks(scope observation.Scope, path string, profilingEnabled bool) ([]dloadTaskStack, error) {
	tasks, err := cgroupHostTasks(scope, path)
	if err != nil {
		return nil, err
	}

	var stacks []dloadTaskStack
	for _, tid := range tasks {
		proc, err := process.NewProcess(tid)
		if err != nil {
			continue
		}

		status, err := proc.Status()
		if !d.threshold.isDebug && (err != nil || !slices.Contains(status, process.Blocked)) {
			continue
		}
		stack := pidStack(tid)
		if stack == "" {
			continue
		}

		task := dloadTaskStack{tid: tid, raw: stack}
		task.eventName, _ = proc.Name()
		if profilingEnabled {
			// Event matching uses gopsutil's display name, which can expand comm from argv[0].
			if comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", tid)); err == nil {
				task.comm = string(bytes.TrimSuffix(comm, []byte("\n")))
			}
			task.tgid, _ = proc.Tgid()
		}
		stacks = append(stacks, task)
	}
	return stacks, nil
}

// Start detect work, monitor the load of containers.
func (d *dloadTracing) Start(ctx context.Context) error {
	mode := cgroups.CgroupMode()
	// CGROUPSTATS_CMD_GET requires a v1 hierarchy. Debug can collect stacks on v2.
	if mode != cgroups.Legacy && !(mode == cgroups.Unified && d.threshold.isDebug) {
		log.Info("skipping dload tracing because cgroup v2 lacks load statistics")
		<-ctx.Done()
		return types.ErrExitByCancelCtx
	}

	var profileSocketPath string
	if configSnapshot().Dload.EnableProfiling {
		profileSocketPath = toolstream.DefaultSockPath
	}

	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return types.ErrExitByCancelCtx
		case sampledAt := <-ticker.C:
			containers, err := pod.Containers()
			if err != nil {
				return fmt.Errorf("list containers for dload sampling: %w", err)
			}
			if mode == cgroups.Unified {
				if err := d.traceDebugContainer(ctx, containers, profileSocketPath); err != nil {
					return err
				}

				continue
			}

			d.reconcileContainers(containers)

			container, loadStats, err := d.selectTraceTarget(sampledAt)
			if err != nil {
				return err
			}
			if container == nil {
				continue
			}

			if err := d.buildAndSave(ctx, container.container, loadStats, sampledAt, profileSocketPath); err != nil {
				return err
			}
			container.lastTraceAt = sampledAt
		}
	}
}
