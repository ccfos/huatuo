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
	"fmt"

	"github.com/ccfos/huatuo/internal/matcher"
	"github.com/ccfos/huatuo/internal/procfs"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
)

type mountPointCollector struct{}

func init() {
	tracing.RegisterEventTracing("mountpoint_perm", newMountPoint)
}

func newMountPoint() (*tracing.EventTracingAttr, error) {
	return &tracing.EventTracingAttr{
		TracingData: &mountPointCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (c *mountPointCollector) Update() ([]*metric.Data, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, err
	}

	mountinfo, err := fs.GetMounts()
	if err != nil {
		return nil, err
	}

	cfg := configSnapshot()
	f, err := matcher.NewValueMatcher(cfg.MountPointStat.MountPointsIncluded, "")
	if err != nil {
		return nil, fmt.Errorf("mount point filter: %w", err)
	}

	metrics := []*metric.Data{}
	for _, v := range mountinfo {
		if !f.Match(v.MountPoint) {
			continue
		}

		mountTag := map[string]string{"mountpoint": v.MountPoint}
		ro := 0
		if _, ok := v.Options["ro"]; ok {
			ro = 1
		}

		metrics = append(metrics,
			metric.NewGaugeData("ro", float64(ro), "read-only mount flag: 1 for a mount with the ro option, otherwise 0.", mountTag))
	}
	return metrics, nil
}
