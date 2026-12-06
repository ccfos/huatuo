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

package mcp

import (
	"cmp"
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
	"github.com/ccfos/huatuo/pkg/observation"
)

const grafanaAllLabels = "__all"

func (input *grafanaMetricsInput) applyLabelFilters(request *QueryMetricsRequest) error {
	if input.Node != "" && input.Node != grafanaAllLabels {
		node, err := base64.RawURLEncoding.DecodeString(input.Node)
		if err != nil || len(node) == 0 {
			return invalid("invalid Grafana node selection")
		}
		request.Filters = append(request.Filters, exactLabels(map[string]string{observation.FieldHostname: string(node)})...)
	}
	if input.Scope == "" || input.Scope == "all" {
		return nil
	}
	scope, err := observation.ParseScope(input.Scope)
	if err != nil {
		return invalid("Grafana scope must be all, host, or container")
	}
	matcher := labels.Matcher{Type: labels.MatchEqual, Name: observation.FieldContainerID}
	if scope == observation.ScopeTypeContainer {
		matcher.Type = labels.MatchNotEqual
	}
	request.labelMatchers = append(request.labelMatchers, matcher)
	if scope != observation.ScopeTypeContainer || input.ContainerHost == "" || input.ContainerHost == grafanaAllLabels {
		return nil
	}
	host, namespace, ok := strings.Cut(input.ContainerHost, ".")
	hostname, hostErr := base64.RawURLEncoding.DecodeString(host)
	namespaceBytes, namespaceErr := base64.RawURLEncoding.DecodeString(namespace)
	if !ok || hostErr != nil || namespaceErr != nil || len(hostname) == 0 {
		return invalid("invalid Grafana container hostname selection")
	}
	request.Filters = append(request.Filters, exactLabels(map[string]string{observation.FieldContainerHostname: string(hostname)})...)
	// An empty namespace must still distinguish a non-Kubernetes container from a pod with the same name.
	request.labelMatchers = append(request.labelMatchers, labels.Matcher{
		Type: labels.MatchEqual, Name: observation.FieldContainerNamespace, Value: string(namespaceBytes),
	})
	return nil
}

func (s *Queries) grafanaLabelOptions(ctx context.Context, request *QueryMetricsRequest, input *grafanaMetricsInput) ([]grafanaMetricOption, error) {
	validated, err := s.prepareMetricsRequest(request)
	if err != nil {
		return nil, err
	}
	region := validated.Regions[0]
	if input.View == "region" {
		return []grafanaMetricOption{{Text: region, Value: region}}, nil
	}
	options := []grafanaMetricOption{{Text: "All", Value: grafanaAllLabels}}
	containers := input.View == "container_hostnames"
	if containers && input.Scope != string(observation.ScopeTypeContainer) {
		return options, nil
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	route, err := s.storage.Resolve(StorageKindPrometheus, region)
	if err != nil {
		return nil, err
	}
	names := validated.Names
	if len(names) == 0 {
		names = []string{""}
	}
	expressions := make([]string, 0, len(names))
	var at time.Time
	for _, name := range names {
		expression, evaluation, err := statisticsExpression(name, validated.Filters, "last", validated.Window, validated.labelMatchers...)
		if err != nil {
			return nil, err
		}
		at = evaluation
		expressions = append(expressions, expression)
	}
	groupBy := observation.FieldHostname
	if containers {
		groupBy = observation.FieldContainerHostname + "," + observation.FieldContainerNamespace
	}
	// Group in Prometheus so discovering labels does not consume the link's chart series budget.
	result, err := s.promBackends[route.Prometheus].Query(ctx, mcpstorage.PrometheusQueryRequest{
		Region: region, Expression: "group by (" + groupBy + ") (" + strings.Join(expressions, " or ") + ")",
		Time: at, MaxSeries: DefaultMaxPoints,
	})
	if err := normalizePrometheusError(ctx, "discover Grafana metric labels", region, err); err != nil {
		return nil, err
	}
	vector := result.Value.(model.Vector)
	if !containers {
		for _, sample := range vector {
			node := string(sample.Metric[observation.FieldHostname])
			if node != "" {
				options = append(options, grafanaMetricOption{Text: node, Value: base64.RawURLEncoding.EncodeToString([]byte(node))})
			}
		}
	} else {
		counts := make(map[string]int, len(vector))
		for _, sample := range vector {
			counts[string(sample.Metric[observation.FieldContainerHostname])]++
		}
		for _, sample := range vector {
			hostname := string(sample.Metric[observation.FieldContainerHostname])
			if hostname == "" {
				continue
			}
			namespace := string(sample.Metric[observation.FieldContainerNamespace])
			text := hostname
			if counts[hostname] > 1 && namespace != "" {
				text += " (" + namespace + ")"
			}
			value := base64.RawURLEncoding.EncodeToString([]byte(hostname)) + "." + base64.RawURLEncoding.EncodeToString([]byte(namespace))
			options = append(options, grafanaMetricOption{Text: text, Value: value})
		}
	}
	slices.SortFunc(options[1:], func(a, b grafanaMetricOption) int { return cmp.Compare(a.Text, b.Text) })
	return options, nil
}
