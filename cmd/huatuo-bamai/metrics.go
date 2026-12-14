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

package main

import (
	"context"

	"github.com/ccfos/huatuo/cmd/huatuo-bamai/config"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/metric/runtime"

	"github.com/prometheus/client_golang/prometheus"
)

func setupMetrics(d *Daemon) (func(context.Context) error, error) {
	cfg := config.Get()
	nc, err := metric.NewCollectorManager(
		&d.metadata,
		metric.WithBlacklist(cfg.BlackList),
		metric.WithEnabledModules(cfg.EnabledModules),
	)
	if err != nil {
		return nil, err
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(nc)

	runtime.RegisterCollector(
		reg,
		metric.DefaultNamespace,
		runtime.BuildInOpts{
			Name:   "build_info",
			Help:   "bamai build information in labels; always 1.",
			Labels: d.opts.VersionInfo.Labels(),
		},
	)
	d.metrics = reg

	return nil, nil
}
