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

package collector

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"strconv"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/utils/cpuutil"
	"github.com/ccfos/huatuo/pkg/metric"
)

//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/cpu_runqlat_tracing.c -o $BPF_DIR/cpu_runqlat_tracing.o

const (
	runqlatGroupsMap = "runqlat_groups"
	runqlatHostMap   = "runqlat_host"
	runnableAtNSMap  = "runnable_at_ns"
)

type runqlatCollector struct {
	bpf          bpf.Reference
	hostCounters abi.RunqueueLatCounters
}

func init() {
	tracing.RegisterEventTracing("runqlat", newRunqlatCollector)
	_ = pod.RegisterContainerLifeResources("runqlat", reflect.TypeOf(&abi.RunqueueLatCounters{}))
}

func newRunqlatCollector() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &runqlatCollector{},
		Interval:    10,
		Flag:        tracing.FlagTracing | tracing.FlagMetric,
	}, nil
}

func (c *runqlatCollector) Start(ctx context.Context) (retErr error) {
	possibleCPUs, err := cpuutil.PossibleCPU()
	if err != nil {
		return fmt.Errorf("count possible CPUs for runqlat: %w", err)
	}

	object, err := bpf.LoadWithOptions(bpf.LoadOptions{
		ObjectSource: bpf.FromFile(bpf.ThisBpfOBJ()),
		Maps: map[string]bpf.MapOptions{
			// A running thread can retain its slot until the next switch-out.
			runnableAtNSMap: {ExtraMaxEntries: possibleCPUs},
		},
	})
	if err != nil {
		return err
	}

	if err = object.Attach(); err != nil {
		return errors.Join(err, object.Close())
	}
	if err = c.bpf.Publish(object); err != nil {
		return errors.Join(err, object.Close())
	}
	defer func() {
		retErr = errors.Join(retErr, c.bpf.UnPublish())
	}()

	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cleanup := object.DetachOnContextDone(childCtx)
	defer func() {
		retErr = errors.Join(retErr, cleanup())
	}()

	// wait stop
	<-childCtx.Done()
	return nil
}

func sumRunqlatCounters(raw []byte, dst *abi.RunqueueLatCounters) error {
	const chunkSize = abi.RunqueueLatCountersSize

	if len(raw)%chunkSize != 0 {
		return fmt.Errorf("unexpected data length %d (chunkSize %d)", len(raw), chunkSize)
	}

	*dst = abi.RunqueueLatCounters{}
	reader := bytes.NewReader(nil)
	for off := 0; off < len(raw); off += chunkSize {
		var cpu abi.RunqueueLatCounters
		reader.Reset(raw[off : off+chunkSize])
		if err := binary.Read(reader, binary.LittleEndian, &cpu); err != nil {
			return err
		}
		dst.VoluntarySwitches += cpu.VoluntarySwitches
		dst.InvoluntarySwitches += cpu.InvoluntarySwitches
		for zone, count := range cpu.WaitBuckets {
			dst.WaitBuckets[zone] += count
		}
	}

	return nil
}

func (c *runqlatCollector) updateContainerCounters(
	object bpf.BPF,
	containersByCSS map[uint64]*pod.Container,
) error {
	items, err := object.DumpMapByName(runqlatGroupsMap)
	if err != nil {
		return fmt.Errorf("dump %s: %w", runqlatGroupsMap, err)
	}

	var css uint64

	for _, v := range items {
		buf := bytes.NewReader(v.Key)

		if err := binary.Read(buf, binary.LittleEndian, &css); err != nil {
			return fmt.Errorf("read %s key: %w", runqlatGroupsMap, err)
		}

		container, ok := containersByCSS[css]
		if !ok {
			continue
		}

		cache, ok := container.LifeResources("runqlat").(*abi.RunqueueLatCounters)
		if !ok || cache == nil {
			continue
		}
		if err := sumRunqlatCounters(v.Value, cache); err != nil {
			return fmt.Errorf("aggregate %s value: %w", runqlatGroupsMap, err)
		}
	}

	return nil
}

func (c *runqlatCollector) collectHostLatencyMetrics(object bpf.BPF) []*metric.Data {
	item, err := object.ReadMap(object.MapIDByName(runqlatHostMap), []byte{0, 0, 0, 0})
	if err != nil || len(item) == 0 {
		return nil
	}

	if err = sumRunqlatCounters(item, &c.hostCounters); err != nil {
		return nil
	}

	data := make([]*metric.Data, 0, len(c.hostCounters.WaitBuckets))
	for zone, count := range c.hostCounters.WaitBuckets {
		data = append(data, metric.NewCounterData(
			"latency",
			float64(count),
			"cumulative host runnable-to-running delay observations by zone; zones 0/1/2/3 denote [0,10)/[10,20)/[20,50)/[50,+Inf) milliseconds.",
			map[string]string{"zone": strconv.Itoa(zone)},
		))
	}

	return data
}

func (c *runqlatCollector) Update() ([]*metric.Data, error) {
	lease, ok := c.bpf.Acquire()
	if !ok {
		return nil, nil
	}
	defer lease.Release()

	containers, err := pod.ContainersByType(pod.ContainerTypeNormal)
	if err != nil {
		return nil, err
	}

	containersByCSS := pod.BuildCssContainers(containers, subsystem.SubsystemCPU)

	// update all containers cache data
	if err := c.updateContainerCounters(lease.BPF, containersByCSS); err != nil {
		log.Warnf("runqlat: update container cache: %v", err)
	}

	data := []*metric.Data{}
	for _, container := range containers {
		// Skip containers with no CPU cgroup address: they are absent from
		// containersByCSS and therefore never updated by updateContainerCounters.
		// Reporting their zero/stale cache would produce misleading metrics.
		if _, ok := container.CgroupCss[subsystem.SubsystemCPU]; !ok {
			continue
		}

		cache, ok := container.LifeResources("runqlat").(*abi.RunqueueLatCounters)
		if !ok || cache == nil {
			continue
		}

		for zone, count := range cache.WaitBuckets {
			data = append(data, metric.NewContainerCounterData(
				container,
				"latency",
				float64(count),
				"cumulative container runnable-to-running delay observations by zone; zones 0/1/2/3 denote [0,10)/[10,20)/[20,50)/[50,+Inf) milliseconds.",
				map[string]string{"zone": strconv.Itoa(zone)},
			))
		}
	}

	return append(data, c.collectHostLatencyMetrics(lease.BPF)...), nil
}
