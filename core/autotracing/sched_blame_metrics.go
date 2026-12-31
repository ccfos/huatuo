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
	"sync/atomic"

	"github.com/ccfos/huatuo/core/schedblame"
	"github.com/ccfos/huatuo/internal/pod"
	"github.com/ccfos/huatuo/pkg/metric"
)

type schedBlameContentionSample struct {
	container       *pod.Container
	externalPercent float64
	internalPercent float64
	internalValid   bool
}

// Snapshot samples refer to container metadata from the published pod view.
// The evaluator never changes a snapshot once a scrape can read it.
type schedBlameContentionSnapshot []schedBlameContentionSample

type schedBlameMetricCollector struct {
	latest atomic.Pointer[schedBlameContentionSnapshot]
}

func (collector *schedBlameMetricCollector) Update() ([]*metric.Data, error) {
	snapshot := collector.latest.Load()
	if snapshot == nil || len(*snapshot) == 0 {
		return nil, metric.ErrNoData
	}
	data := make([]*metric.Data, 0, 2*len(*snapshot))
	for _, sample := range *snapshot {
		data = append(data, metric.NewContainerGaugeData(
			sample.container, "external_contention_percent", sample.externalPercent,
			"estimated external CPU contention as a percentage of target runtime plus external contention.", nil,
		))
		if sample.internalValid {
			data = append(data, metric.NewContainerGaugeData(
				sample.container, "internal_contention_percent", sample.internalPercent,
				"estimated internally contended CPU runtime as a percentage of target runtime.", nil,
			))
		}
	}
	return data, nil
}

func (collector *schedBlameMetricCollector) publish(samples *schedblame.Snapshot) {
	snapshot := make(schedBlameContentionSnapshot, 0, len(*samples))
	for _, s := range *samples {
		if c, ok := schedBlameLookup(s.Ref, "cpu"); ok {
			snapshot = append(snapshot, schedBlameContentionSample{container: c, externalPercent: s.ExternalPercent, internalPercent: s.InternalPercent, internalValid: s.InternalValid})
		}
	}
	collector.latest.Store(&snapshot)
}
