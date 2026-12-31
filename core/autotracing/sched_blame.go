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

package autotracing

import (
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing("sched_blame", newSchedBlameTracing)
	tracing.Register("sched-blame", prepareSchedBlame)
}

func newSchedBlameTracing() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &schedBlameTracing{
			schedBlameMetricCollector: &schedBlameMetricCollector{},
		},
		Interval: 300,
		Flag:     tracing.FlagTracing | tracing.FlagMetric,
	}, nil
}

const (
	schedBlameMaxTargets    = schedblame.MaxGroups
	schedBlamePriorityIndex = 0
)

type (
	schedBlameTracing struct{ *schedBlameMetricCollector }
	schedBlameTarget  struct {
		cssAddr     uint64
		cgroupID    uint64
		containerID string
		name        string
		cgroupPath  string
	}
)

func (target *schedBlameTarget) active() bool {
	return target.cssAddr != 0 && target.cgroupID != 0 && target.containerID != ""
}

func schedBlameSameTargetOwner(left, right *schedBlameTarget) bool {
	if !left.active() || !right.active() {
		return !left.active() && !right.active()
	}
	return left.containerID == right.containerID &&
		left.cssAddr == right.cssAddr && left.cgroupID == right.cgroupID
}

func schedBlameTargetFromContainer(
	containerID string,
	container *pod.Container,
) (schedBlameTarget, bool) {
	if container == nil {
		return schedBlameTarget{}, false
	}
	cssAddr, exists := container.CgroupCss[subsystem.SubsystemCPU]
	if !exists || cssAddr == 0 {
		return schedBlameTarget{}, false
	}
	ref, err := schedBlameContainerCSSRef(containerID, subsystem.SubsystemCPU)
	if err != nil || ref.CSSAddr != cssAddr || ref.CgroupID == 0 {
		return schedBlameTarget{}, false
	}
	return schedBlameTarget{
		cssAddr:     cssAddr,
		cgroupID:    ref.CgroupID,
		containerID: containerID,
		name:        container.Hostname,
		cgroupPath:  container.CgroupPath,
	}, true
}

var schedBlameContainerCSSRef = pod.ContainerCSSBySubsys

func schedBlameFindPriorityTarget(
	containers map[string]*pod.Container,
	selector string,
	requireConfigured bool,
) (schedBlameTarget, bool, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return schedBlameTarget{}, false, nil
	}

	var selectedContainerID string
	var selectedContainer *pod.Container
	matches := 0
	for containerID, container := range containers {
		if container == nil ||
			!schedBlamePriorityContainerMatches(
				selector,
				containerID,
				container.Hostname,
			) {
			continue
		}
		matches++
		selectedContainerID = containerID
		selectedContainer = container
	}

	switch matches {
	case 0:
		if requireConfigured {
			return schedBlameTarget{}, false, fmt.Errorf(
				"sched-blame: priority container %q not found",
				selector,
			)
		}
		return schedBlameTarget{}, false, nil
	case 1:
		target, valid := schedBlameTargetFromContainer(
			selectedContainerID,
			selectedContainer,
		)
		if !valid {
			if !requireConfigured {
				return schedBlameTarget{}, false, nil
			}
			return schedBlameTarget{}, false, fmt.Errorf(
				"sched-blame: priority container %q has no CPU cgroup CSS",
				selector,
			)
		}
		return target, true, nil
	default:
		return schedBlameTarget{}, false, fmt.Errorf(
			"sched-blame: priority container %q matched %d containers",
			selector,
			matches,
		)
	}
}

func schedBlameSelectTargets(
	containers map[string]*pod.Container,
	oldTargets *[schedBlameMaxTargets]schedBlameTarget,
	config *schedBlameRuntimeConfig,
	requireConfiguredPriority bool,
	shuffle func(int, func(int, int)) error,
) ([schedBlameMaxTargets]schedBlameTarget, error) {
	var selected [schedBlameMaxTargets]schedBlameTarget
	priorityConfigured := config.priorityContainer != ""
	priority, priorityExists, err := schedBlameFindPriorityTarget(
		containers,
		config.priorityContainer,
		requireConfiguredPriority,
	)
	if err != nil {
		return selected, err
	}
	if priorityExists {
		selected[schedBlamePriorityIndex] = priority
	}
	firstCandidateIndex := 0
	if priorityConfigured {
		firstCandidateIndex = schedBlamePriorityIndex + 1
	}

	candidateCPUValid := 0
	filterAllowed := 0
	candidates := make(map[string]schedBlameTarget, len(containers))
	for containerID, container := range containers {
		target, valid := schedBlameTargetFromContainer(containerID, container)
		if !valid {
			continue
		}
		if priorityExists && containerID == priority.containerID {
			continue
		}
		candidateCPUValid++
		if (config.normalOnly && !container.Type.IsNormal()) || !config.filter.Match(container) {
			continue
		}
		filterAllowed++
		candidates[containerID] = target
	}

	for targetIndex := firstCandidateIndex; targetIndex < schedBlameMaxTargets; targetIndex++ {
		oldTarget := &oldTargets[targetIndex]
		candidate, exists := candidates[oldTarget.containerID]
		if !exists || !schedBlameSameTargetOwner(oldTarget, &candidate) {
			continue
		}
		selected[targetIndex] = candidate
		delete(candidates, oldTarget.containerID)
	}

	randomTargets := make([]schedBlameTarget, 0, len(candidates))
	for _, target := range candidates {
		randomTargets = append(randomTargets, target)
	}
	if err := shuffle(len(randomTargets), func(left, right int) {
		randomTargets[left], randomTargets[right] = randomTargets[right], randomTargets[left]
	}); err != nil {
		return selected, fmt.Errorf(
			"sched-blame: shuffle target candidates: %w",
			err,
		)
	}
	nextRandom := 0
	for targetIndex := firstCandidateIndex; targetIndex < schedBlameMaxTargets &&
		nextRandom < len(randomTargets); targetIndex++ {
		if selected[targetIndex].active() {
			continue
		}
		selected[targetIndex] = randomTargets[nextRandom]
		nextRandom++
	}
	selectedCount := 0
	for i := range selected {
		if selected[i].active() {
			selectedCount++
		}
	}
	log.Debugf(
		"sched-blame: target selection discovered=%d priority_configured=%t priority_found=%t candidate_cpu_css_valid=%d filter_allowed=%d selected=%d",
		len(containers),
		priorityConfigured,
		priorityExists,
		candidateCPUValid,
		filterAllowed,
		selectedCount,
	)
	return selected, nil
}

func schedBlameShuffleTargets(
	length int,
	swap func(int, int),
) error {
	for left := length - 1; left > 0; left-- {
		right, err := cryptorand.Int(
			cryptorand.Reader,
			big.NewInt(int64(left+1)),
		)
		if err != nil {
			return err
		}
		swap(left, int(right.Int64()))
	}
	return nil
}

func resolveSchedBlameTargets(
	oldTargets *[schedBlameMaxTargets]schedBlameTarget,
	config *schedBlameRuntimeConfig,
	requireConfiguredPriority bool,
) ([schedBlameMaxTargets]schedBlameTarget, error) {
	containers, err := pod.Containers()
	if err != nil {
		return [schedBlameMaxTargets]schedBlameTarget{}, fmt.Errorf(
			"sched-blame: list containers: %w",
			err,
		)
	}
	return schedBlameSelectTargets(
		containers,
		oldTargets,
		config,
		requireConfiguredPriority,
		schedBlameShuffleTargets,
	)
}

func schedBlamePriorityContainerMatches(selector, containerID, name string) bool {
	selector = strings.TrimSpace(selector)
	return selector != "" && (selector == name || selector == containerID ||
		strings.HasPrefix(containerID, selector))
}

func (tracer *schedBlameTracing) Start(ctx context.Context) error {
	defer tracer.latest.Store(nil)
	cfg := configSnapshot().SchedBlame
	runtimeConfig, err := cfg.selectionConfig()
	if err != nil {
		return err
	}
	subscription, err := pod.SubscribeContainers(ctx)
	if err != nil {
		return fmt.Errorf("sched-blame: subscribe to container lifecycle: %w", err)
	}
	defer subscription.Close()

	// The shared producer initializes asynchronously. A pending view does not
	// establish that a configured priority is absent.
	for {
		_, err = subscription.DrainEvents()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if !errors.Is(err, pod.ErrContainersUnavailable) {
			return fmt.Errorf("sched-blame: initial container view: %w", err)
		}
		select {
		case <-ctx.Done():
			continue
		case _, open := <-subscription.Notify():
			if !open && ctx.Err() == nil {
				return pod.ErrContainerSubscriptionClosed
			}
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return types.ErrExitByCancelCtx
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("sched-blame: waiting for the initial container snapshot: %w", err)
	}
	initialTargets := [schedBlameMaxTargets]schedBlameTarget{}
	targets, err := resolveSchedBlameTargets(
		&initialTargets,
		&runtimeConfig,
		true,
	)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	updates := make(chan schedblame.Selection)
	done := make(chan struct{})
	initial := schedBlameSelection(&targets, runtimeConfig.priorityContainer != "")
	go func() {
		defer close(done)
		defer close(updates)
		timer := time.NewTimer(time.Minute)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case _, open := <-subscription.Notify():
				if !open {
					return
				}
			case <-timer.C:
			}
			var update schedblame.Selection
			_, err := subscription.DrainEvents()
			if errors.Is(err, pod.ErrContainerSubscriptionClosed) {
				return
			}
			if err == nil {
				next, selErr := resolveSchedBlameTargets(&targets, &runtimeConfig, false)
				err = selErr
				if err == nil {
					targets = next
					update = schedBlameSelection(&targets, runtimeConfig.priorityContainer != "")
				}
			}
			delay := time.Minute
			if err != nil {
				update.Err = err
				delay = 5 * time.Second
			}
			timer.Reset(delay)
			select {
			case <-ctx.Done():
				return
			case updates <- update:
			}
		}
	}()
	defer func() { cancel(); <-done }()
	opts := schedblame.Options{BestEffortOutput: true, Config: cfg.Config, Initial: initial, Updates: updates, WriteObservation: func(ctx context.Context, o *schedblame.Observation) error {
		prepared, err := prepareSchedBlame(tracing.OutputMeta{}, o)
		if err != nil {
			return err
		}
		return tracing.SaveContext(ctx, prepared.Event)
	}, PublishMetrics: tracer.publish}
	return schedblame.Run(ctx, &opts)
}

func schedBlameSelection(targets *[schedBlameMaxTargets]schedBlameTarget, priority bool) schedblame.Selection {
	selection := schedblame.Selection{Groups: make([]schedblame.Group, len(targets))}
	for i := range targets {
		t := &targets[i]
		if !t.active() {
			continue
		}
		selection.Groups[i] = schedblame.Group{Ref: cgroups.CSSRef{CSSAddr: t.cssAddr, CgroupID: t.cgroupID}, CPUPath: t.cgroupPath, ContainerID: t.containerID, Name: t.name}
	}
	if priority {
		selection.DiagnosticRef = selection.Groups[0].Ref
	}
	return selection
}
