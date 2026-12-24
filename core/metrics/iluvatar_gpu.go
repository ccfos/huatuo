// Copyright 2026 The HuaTuo Authors
// Copyright 2026 The Iluvatar CoreX Authors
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
	"github.com/ccfos/huatuo/core/metrics/iluvatar"
	"github.com/ccfos/huatuo/core/metrics/iluvatar/ixml"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/types"
)

func init() {
	tracing.RegisterEventTracing("iluvatar_gpu", newIluvatarGpuCollector)
}

type iluvatarGpuCollector struct{}

func newIluvatarGpuCollector() (*tracing.EventTracingAttr, error) {
	if err := ixml.Init(); err != nil {
		log.Warnf("iluvatar: GPU collector disabled (ixml init failed: %v)", err)
		return nil, types.ErrNotSupported
	}

	return &tracing.EventTracingAttr{
		TracingData: &iluvatarGpuCollector{},
		Flag:        tracing.FlagMetric,
	}, nil
}

func (m *iluvatarGpuCollector) Update() ([]*metric.Data, error) {
	samples, err := iluvatar.Update()
	if err != nil {
		log.Warnf("iluvatar: GPU metrics update failed: %v", err)
	}

	metrics := make([]*metric.Data, 0, len(samples))
	for _, sample := range samples {
		if sample == nil {
			continue
		}
		if sample.Counter {
			metrics = append(metrics, metric.NewCounterData(sample.Name, sample.Value, sample.Help, sample.Labels))
			continue
		}
		metrics = append(metrics, metric.NewGaugeData(sample.Name, sample.Value, sample.Help, sample.Labels))
	}
	return metrics, err
}
