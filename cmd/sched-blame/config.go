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
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/cgroups/css"
	"github.com/ccfos/huatuo/internal/cgroups/subsystem"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/internal/toolcli"
	"github.com/ccfos/huatuo/internal/toolcli/output"
)

var schedOutput = toolcli.OutputSpec{
	Formats:       []output.Format{output.Text, output.JSON, output.CSV, output.Stream},
	DefaultFormat: output.Text,
	AllowAsync:    true,
}

func engineFlags(cfg schedblame.Config) []cli.Flag {
	return append(
		toolcli.LogFlags(),
		&cli.StringSliceFlag{Name: "container-id", Usage: "select a kubelet container by full ID or unique 12–64 hex prefix (repeatable); default: up to 84 in path order"},
		&cli.Float64Flag{Name: "external-contention-p99-factor", Value: cfg.ExternalContentionP99Factor, Usage: "multiply the historical P99 external contention ratio by this factor"},
		&cli.UintFlag{Name: "slice-drop-percent", Value: uint(cfg.SliceDropPercent), Usage: "percentage of scheduler slices to drop (0..99)"},
		&cli.UintFlag{Name: "slice-batch-max-size", Value: uint(cfg.SliceBatchMaxSize), Usage: "maximum scheduler slices per batch (1..128)"},
		&cli.UintFlag{Name: "perf-per-cpu-buffer-bytes", Value: uint(cfg.PerfPerCPUBufferBytes), Usage: "perf ring buffer size per CPU in bytes"},
		&cli.UintFlag{Name: "perf-wakeup-watermark-bytes", Value: uint(cfg.PerfWakeupWatermarkBytes), Usage: "perf wakeup watermark in bytes"},
		&cli.IntFlag{Name: "perf-queue-max-records", Value: cfg.PerfQueueMaxRecords, Usage: "maximum decoded perf records in the userspace queue"},
		&cli.UintFlag{Name: "perf-queue-drain-interval-ms", Value: uint(cfg.PerfQueueDrainIntervalMs), Usage: "userspace perf queue drain interval in milliseconds (1..1000)"},
	)
}

func parseConfig(c *cli.Context) (schedblame.Config, error) {
	cfg := schedblame.DefaultConfig()
	cfg.ExternalContentionP99Factor = c.Float64("external-contention-p99-factor")
	cfg.PerfQueueMaxRecords = c.Int("perf-queue-max-records")
	fields := map[string]*uint32{
		"slice-drop-percent":           &cfg.SliceDropPercent,
		"slice-batch-max-size":         &cfg.SliceBatchMaxSize,
		"perf-per-cpu-buffer-bytes":    &cfg.PerfPerCPUBufferBytes,
		"perf-wakeup-watermark-bytes":  &cfg.PerfWakeupWatermarkBytes,
		"perf-queue-drain-interval-ms": &cfg.PerfQueueDrainIntervalMs,
	}
	for name, p := range fields {
		n := c.Uint(name)
		if uint64(n) > math.MaxUint32 {
			return cfg, fmt.Errorf("--%s exceeds uint32", name)
		}
		*p = uint32(n)
	}
	return cfg, cfg.Validate()
}

func selectGroups(ctx context.Context, c *cli.Context) (out schedblame.Selection, err error) {
	root := cgroups.RootfsDefaultPath()
	if cgroups.CgroupMode() != cgroups.Unified {
		root = cgroups.RootFsFilePath("cpu")
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return out, err
	}
	var probe *css.Probe
	defer func() {
		if probe != nil {
			if closeErr := probe.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()
	readCPU := func(path string) (cgroups.CSSRef, error) {
		if probe == nil {
			var openErr error
			probe, openErr = css.New(nil)
			if openErr != nil {
				return cgroups.CSSRef{}, openErr
			}
		}
		return probe.Path(ctx, path, subsystem.SubsystemCPU)
	}
	return selectPaths(ctx, root, c.StringSlice("container-id"), readCPU)
}

func selectPaths(ctx context.Context, root string, ids []string, readCPU func(string) (cgroups.CSSRef, error)) (out schedblame.Selection, err error) {
	for _, id := range ids {
		if err := pod.ValidateContainerID(id); err != nil {
			return out, err
		}
	}
	type candidate struct{ path, id string }
	var candidates []candidate
	err = pod.WalkKubeletContainerCgroups(ctx, root, func(path, id string) {
		candidates = append(candidates, candidate{path: path, id: id})
	})
	if err != nil {
		return out, err
	}
	slices.SortFunc(candidates, func(a, b candidate) int { return cmp.Compare(a.path, b.path) })
	selected := make(map[string]bool)
	for _, id := range ids {
		prefix := strings.ToLower(id)
		match := ""
		for _, c := range candidates {
			if strings.HasPrefix(c.id, prefix) {
				if match != "" {
					return out, fmt.Errorf("container ID %q matches both %q and %q", id, match, c.path)
				}
				match = c.path
			}
		}
		if match == "" {
			return out, fmt.Errorf("no kubelet container matches ID %q under %q", id, root)
		}
		selected[match] = true
	}
	if len(selected) > schedblame.MaxGroups {
		return out, fmt.Errorf("selected %d containers; maximum is %d", len(selected), schedblame.MaxGroups)
	}
	for i, c := range candidates {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if len(ids) != 0 && !selected[c.path] {
			continue
		}
		if len(out.Groups) == schedblame.MaxGroups {
			log.Infof("sched-blame: selected %d groups, %d more candidates exceed the limit", schedblame.MaxGroups, len(candidates)-i)
			break
		}
		ref, err := readCPU(c.path)
		if err != nil {
			if len(ids) == 0 && unavailableCPUGroup(c.path, err) {
				continue
			}
			return out, fmt.Errorf("resolve CPU CSS for %q: %w", c.path, err)
		}
		out.Groups = append(out.Groups, schedblame.Group{Ref: ref, ContainerID: c.id, CPUPath: c.path})
	}
	if len(out.Groups) == 0 {
		return out, fmt.Errorf("no kubelet container with a local CPU controller under %q", root)
	}
	if len(ids) != 0 && len(out.Groups) == 1 {
		out.DiagnosticRef = out.Groups[0].Ref
	}
	return out, nil
}

// A missing notification file on a live cgroup is a probe setup error.
func unavailableCPUGroup(path string, err error) bool {
	if errors.Is(err, css.ErrControllerUnavailable) {
		return true
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, err = os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}
