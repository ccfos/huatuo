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

package events

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
	"github.com/ccfos/huatuo/pkg/types"
)

type memoryReclaimTracing struct{}

// MemoryReclaimTracingData is the full data structure.
type MemoryReclaimTracingData struct {
	PID               uint32 `json:"pid"`
	TID               uint32 `json:"tid"`
	Comm              string `json:"comm"`
	ReclaimDurationNS uint64 `json:"reclaim_duration_ns"`
}

func init() {
	tracing.RegisterEventTracing("memory_reclaim_events", newMemoryReclaim)
}

func newMemoryReclaim() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &memoryReclaimTracing{},
		Interval:    5,
		Flag:        tracing.FlagTracing,
	}, nil
}

const cssCacheTTL = 5 * time.Second

// Start detect work, load bpf and wait data form perfevent
//
//go:generate $BPF_COMPILE $BPF_INCLUDE -s $BPF_DIR/memory_reclaim_events.c -o $BPF_DIR/memory_reclaim_events.o
func (c *memoryReclaimTracing) Start(ctx context.Context) (retErr error) {
	cfg := configSnapshot()
	b, err := bpf.LoadBPF(bpf.ThisBpfOBJ(), map[string]any{
		"reclaim_duration_threshold_ns": cfg.MemoryReclaim.BlockedThreshold,
	})
	if err != nil {
		return err
	}
	defer b.Close()

	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	reader, err := b.AttachAndEventPipe(childCtx, "reclaim_perf_events", bpf.DefaultPerfEventBufferBytes)
	if err != nil {
		return err
	}
	defer reader.Close()

	cleanup := b.DetachOnContextDone(childCtx)
	defer func() {
		retErr = errors.Join(retErr, cleanup())
	}()

	var (
		cssToContainer map[uint64]*pod.Container
		cacheTime      time.Time
	)

	refreshContainerCache := func() error {
		containers, err := pod.Containers()
		if err != nil {
			return err
		}
		cssToContainer = pod.BuildCssContainers(containers, subsystem.SubsystemCPU)
		cacheTime = time.Now()
		return nil
	}

	for {
		select {
		case <-childCtx.Done():
			return nil
		default:
			var data abi.MemoryReclaimEvent
			if err := reader.ReadInto(&data); err != nil {
				if errors.Is(err, bpf.ErrPerfEventSamplesLost) {
					log.WithError(err).Warn("lost BPF perf event samples")
					continue
				}
				return fmt.Errorf("ReadFromPerfEvent fail: %w", err)
			}

			var container *pod.Container
			// Zero CSS needs no container lookup; unresolved events still persist.
			if data.CPUCSSAddr != 0 {
				refreshFailed := false
				if cssToContainer == nil || time.Since(cacheTime) > cssCacheTTL {
					if err := refreshContainerCache(); err != nil {
						log.Errorf("refresh container cache: %v", err)
						cssToContainer = nil
						refreshFailed = true
					}
				}
				container = cssToContainer[data.CPUCSSAddr]
				if container == nil && !refreshFailed {
					if err := refreshContainerCache(); err != nil {
						log.Errorf("refresh container cache: %v", err)
					} else {
						container = cssToContainer[data.CPUCSSAddr]
					}
				}
			}

			// save storage
			tracingData := &MemoryReclaimTracingData{
				PID:               data.TGID,
				TID:               data.TID,
				Comm:              bytesutil.ToStr(data.Comm[:]),
				ReclaimDurationNS: data.ReclaimDurationNS,
			}

			containerID := ""
			if container != nil {
				containerID = container.ID
			}

			log.Infof("memory_reclaim saves storage: %+v", tracingData)
			if err := tracing.Save(&tracing.WriteRequest{
				TracerName:        types.TracerNameMemoryReclaim,
				ContainerID:       containerID,
				ObservedTimestamp: timeutil.Now(),
				TracerData:        tracingData,
			}); err != nil {
				log.Warnf("failed to save tracing data: %v", err)
			}
		}
	}
}
