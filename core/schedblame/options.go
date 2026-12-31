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

package schedblame

import (
	"context"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/cgroups"
)

type Group struct {
	Ref         cgroups.CSSRef
	CPUPath     string
	ContainerID string
	Name        string
}
type Selection struct {
	Groups        []Group
	DiagnosticRef cgroups.CSSRef
	Err           error
}
type Options struct {
	Config           Config
	BPFPath          string
	BestEffortOutput bool
	Initial          Selection
	Updates          <-chan Selection
	WriteObservation func(context.Context, *Observation) error
	WriteIntervals   func(*IntervalBatch) error
	PublishMetrics   func(*Snapshot)
}
type MetricSample struct {
	Ref             cgroups.CSSRef
	ExternalPercent float64
	InternalPercent float64
	InternalValid   bool
}
type Snapshot []MetricSample

func (s Selection) slots() ([MaxGroups]schedBlameTarget, error) {
	var result [MaxGroups]schedBlameTarget
	if s.Err != nil {
		return result, s.Err
	}
	if len(s.Groups) > MaxGroups {
		return result, fmt.Errorf("sched-blame supports at most %d groups", MaxGroups)
	}
	seen := make(map[uint64]bool, len(s.Groups))
	for i, g := range s.Groups {
		if g == (Group{}) {
			continue
		}
		if g.Ref.CSSAddr == 0 || g.Ref.CgroupID == 0 || seen[g.Ref.CSSAddr] {
			return result, fmt.Errorf("invalid or duplicate CSS identity at slot %d", i)
		}
		seen[g.Ref.CSSAddr] = true
		result[i] = schedBlameTarget{cssAddr: g.Ref.CSSAddr, cgroupID: g.Ref.CgroupID, containerID: g.ContainerID, name: g.Name, cgroupPath: g.CPUPath}
	}
	if s.DiagnosticRef != (cgroups.CSSRef{}) && (len(s.Groups) == 0 || s.Groups[0].Ref != s.DiagnosticRef) {
		return result, errors.New("diagnostic group must occupy slot zero")
	}
	return result, nil
}
