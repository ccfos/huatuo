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

// Package metric provides the metrics collection framework used by HuaTuo
// to expose runtime observability data via Prometheus.
//
// Tracers implement the Collector interface and register with a
// CollectorManager, which adapts them to prometheus.Collector and
// publishes scrape duration and success metrics for each registered
// collector.
package metric

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/tracing"
	"github.com/ccfos/huatuo/pkg/observation"

	"github.com/prometheus/client_golang/prometheus"
)

var DefaultNamespace = "huatuo_bamai"

// Collector is the interface a collector has to implement.
//
//go:generate mockery --config /dev/null --name=Collector --dir=. --filename=mock_collector_test.go --inpackage --case=underscore
type Collector interface {
	// Get new metrics and expose them via prometheus registry. Implementations
	// may return partial metrics with an error when only part of a scrape fails.
	Update() ([]*Data, error)
}

// CollectorWrapper adds a mutex to a Collector for thread-safe access.
type CollectorWrapper struct {
	collector Collector
	mu        sync.Mutex
}

// CollectorManager implements the prometheus.Collector interface.
type CollectorManager struct {
	collectors         map[string]*CollectorWrapper
	hostname           string
	region             string
	scrapeDurationDesc *prometheus.Desc
	scrapeSuccessDesc  *prometheus.Desc
}

type collectorOptions struct {
	blacklist      []string
	enabledModules []string
}

// CollectorOption configures module selection for metric collection.
type CollectorOption func(*collectorOptions)

// WithBlacklist excludes modules when no explicit enabled list is configured.
func WithBlacklist(names []string) CollectorOption {
	names = slices.Clone(names)
	return func(options *collectorOptions) { options.blacklist = names }
}

// WithEnabledModules restricts registration to the named modules when nonempty.
func WithEnabledModules(names []string) CollectorOption {
	names = slices.Clone(names)
	return func(options *collectorOptions) { options.enabledModules = names }
}

func NewCollectorManager(metadata *observation.Metadata, opts ...CollectorOption) (*CollectorManager, error) {
	var options collectorOptions
	for _, opt := range opts {
		if opt == nil {
			return nil, fmt.Errorf("%w: collector option must not be nil", tracing.ErrInvalidTracer)
		}
		opt(&options)
	}

	// Init defaultRegion, defaultHostname firstly,
	// NewGaugeData may be used for data caching in tracing.NewRegister.
	defaultRegion, defaultHostname = metadata.Region, metadata.Hostname

	tracings, err := tracing.NewRegister(
		tracing.WithBlacklist(options.blacklist),
		tracing.WithEnabledModules(options.enabledModules),
	)
	if err != nil {
		return nil, err
	}

	collectors := make(map[string]*CollectorWrapper, len(tracings))
	for key, trace := range tracings {
		if trace.Flag&tracing.FlagMetric == 0 {
			continue
		}

		collector, ok := trace.TracingData.(Collector)
		if !ok {
			return nil, fmt.Errorf(
				"%w: %q does not implement metric.Collector",
				tracing.ErrInvalidTracer,
				key,
			)
		}
		collectors[key] = &CollectorWrapper{
			collector: collector,
			mu:        sync.Mutex{},
		}
	}

	scrapeDurationDesc := prometheus.NewDesc(
		prometheus.BuildFQName(DefaultNamespace, "scrape", "collector_duration_seconds"),
		"duration of the latest collector scrape in seconds.",
		[]string{observation.FieldHostname, observation.FieldRegion, "collector"},
		nil,
	)
	scrapeSuccessDesc := prometheus.NewDesc(
		prometheus.BuildFQName(DefaultNamespace, "scrape", "collector_success"),
		"collector scrape status: 1 for success, 0 for an error or no data.",
		[]string{observation.FieldHostname, observation.FieldRegion, "collector"},
		nil,
	)

	return &CollectorManager{
		collectors:         collectors,
		hostname:           metadata.Hostname,
		region:             metadata.Region,
		scrapeDurationDesc: scrapeDurationDesc,
		scrapeSuccessDesc:  scrapeSuccessDesc,
	}, nil
}

// Describe implements the prometheus.Collector interface.
func (m *CollectorManager) Describe(ch chan<- *prometheus.Desc) {
	ch <- m.scrapeDurationDesc
	ch <- m.scrapeSuccessDesc
}

// Collect implements the prometheus.Collector interface.
func (m *CollectorManager) Collect(ch chan<- prometheus.Metric) {
	wg := sync.WaitGroup{}
	wg.Add(len(m.collectors))

	for name, c := range m.collectors {
		go func(name string, c *CollectorWrapper) {
			m.doCollect(name, c, ch)
			wg.Done()
		}(name, c)
	}
	wg.Wait()
}

func (m *CollectorManager) doCollect(collectorName string, c *CollectorWrapper, ch chan<- prometheus.Metric) {
	var (
		success float64
		metrics []*Data
		err     error
	)

	begin := time.Now()
	// only one goroutine fetches metrics from a collector at a time
	func() {
		c.mu.Lock()
		defer c.mu.Unlock()

		metrics, err = c.collector.Update()
	}()

	duration := time.Since(begin)

	if err != nil {
		if IsNoDataError(err) {
			log.Debugf("collector %s returned no data, duration_seconds %f: %v", collectorName, duration.Seconds(), err)
		} else {
			log.Infof("collector %s failed, duration_seconds %f: %v", collectorName, duration.Seconds(), err)
		}
		success = 0
	} else {
		log.Debugf("collector %s succeeded, duration_seconds %f", collectorName, duration.Seconds())
		success = 1
	}

	for _, data := range metrics {
		ch <- data.prometheusMetric(collectorName)
	}

	ch <- prometheus.MustNewConstMetric(m.scrapeDurationDesc, prometheus.GaugeValue, duration.Seconds(), m.hostname, m.region, collectorName)
	ch <- prometheus.MustNewConstMetric(m.scrapeSuccessDesc, prometheus.GaugeValue, success, m.hostname, m.region, collectorName)
}
