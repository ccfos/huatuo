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
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
	"github.com/ccfos/huatuo/internal/log"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/metric"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	"github.com/ccfos/huatuo/pkg/tracing"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

func (s *Queries) SearchObjects(ctx context.Context, input *SearchObjectsRequest) (_ SearchObjectsResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	if input == nil {
		return SearchObjectsResponse{}, invalid("request is required")
	}
	request := *input
	if request.Window != nil {
		window := *request.Window
		request.Window = &window
	}
	if request.At != nil {
		at := *request.At
		request.At = &at
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return SearchObjectsResponse{}, err
	}
	defer done()
	if (request.At == nil) == (request.Window == nil) {
		return SearchObjectsResponse{}, invalid("search_objects requires exactly one of at or window")
	}
	if request.At != nil && request.At.IsZero() {
		return SearchObjectsResponse{}, invalid("at must be a nonzero absolute timestamp")
	}
	if request.Window != nil {
		if err := s.validateQueryWindow(*request.Window); err != nil {
			return SearchObjectsResponse{}, err
		}
	}
	if request.Object != nil && (request.Query != "" || len(request.Kinds) != 0) {
		return SearchObjectsResponse{}, invalid("object is mutually exclusive with query and kinds")
	}
	for _, kind := range request.Kinds {
		if kind != ObjectKindNode {
			return SearchObjectsResponse{}, unsupported("search_objects kind %q requires an identity source that is not available", kind)
		}
	}
	for _, field := range request.Fields {
		if field != "region" && field != "hostname" {
			return SearchObjectsResponse{}, unsupported("object field %q is not supported; use region or hostname", field)
		}
	}
	regions := slices.Clone(request.Regions)
	if region, ok := request.Scope["region"]; ok {
		regions = append(regions, region)
	}
	hostname := request.Scope["hostname"]
	for key := range request.Scope {
		if key != "region" && key != "hostname" {
			return SearchObjectsResponse{}, unsupported("object scope field %q is not supported", key)
		}
	}
	if request.Object != nil {
		identity, err := resolveNode(*request.Object, regions)
		if err != nil {
			return SearchObjectsResponse{}, err
		}
		if hostname != "" && hostname != identity.Hostname {
			return SearchObjectsResponse{}, invalid("object hostname conflicts with scope")
		}
		hostname = identity.Hostname
		regions = append(regions, identity.Region)
	}
	region, err := requireSingleRegion(regions)
	if err != nil {
		return SearchObjectsResponse{}, err
	}
	limit, err := pageLimit(request.Page)
	if err != nil {
		return SearchObjectsResponse{}, err
	}
	cursor := request.Page.Cursor
	request.Page = PageRequest{}
	request.Regions = []string{region}
	position, err := s.cursors.Decode(cursor, "search_objects", request)
	if err != nil {
		return SearchObjectsResponse{}, err
	}
	if position.QueryIndex != 0 {
		return SearchObjectsResponse{}, invalid("invalid object cursor position")
	}
	hosts, err := s.findObservedNodes(ctx, region, hostname, request.At, request.Window)
	if err != nil {
		return SearchObjectsResponse{}, err
	}
	slices.Sort(hosts)
	hosts = slices.Compact(hosts)
	candidates := hosts[:0]
	for _, host := range hosts {
		ref := nodeRef(region, host)
		if request.Query != "" && !strings.Contains(host, request.Query) && ref.ID != request.Query {
			continue
		}
		candidates = append(candidates, host)
	}
	if position.Offset > len(candidates) {
		return SearchObjectsResponse{}, invalid("object cursor position no longer exists; repeat discovery")
	}
	response := SearchObjectsResponse{
		Objects:    []ObjectMatch{},
		Unresolved: []ObjectResolution{},
	}
	end := position.Offset + min(limit, len(candidates)-position.Offset)
	for _, host := range candidates[position.Offset:end] {
		ref := nodeRef(region, host)
		response.Objects = append(response.Objects, ObjectMatch{
			Object: Object{
				Ref: ref,
				Scope: ObjectScope{
					"region":   region,
					"hostname": host,
				},
				Attributes: map[string]Value{"hostname": {
					Kind:   "string",
					String: &host,
				}},
			},
			MatchReason: "observed region and hostname; boot identity and Kubernetes Node UID are unknown",
		})
	}
	if end < len(candidates) {
		response.NextCursor, err = s.cursors.Encode("search_objects", request, pagePosition{Offset: end})
		if err != nil {
			return SearchObjectsResponse{}, err
		}
	}
	response.QueryStatus = newQueryStatus(nil)
	if err := s.checkOutput(ctx, response); err != nil {
		return SearchObjectsResponse{}, err
	}
	return response, nil
}

func (s *Queries) findObservedNodes(ctx context.Context, region, hostname string, at *time.Time, window *TimeRange) ([]string, error) {
	labels := []LabelFilter{{
		Name:     "region",
		Operator: FilterOperatorEqual,
		Values: []Value{{
			Kind:   ValueKindString,
			String: &region,
		}},
	}}
	if hostname != "" {
		labels = append(labels, LabelFilter{
			Name:     "hostname",
			Operator: FilterOperatorEqual,
			Values: []Value{{
				Kind:   ValueKindString,
				String: &hostname,
			}},
		})
	}
	if len(s.storage.rules[StorageKindPrometheus]) > 0 {
		route, err := s.storage.Resolve(StorageKindPrometheus, region)
		if err != nil {
			return nil, err
		}
		expression, err := labelSelector("", labels)
		if err != nil {
			return nil, err
		}
		var evaluation time.Time
		if window != nil {
			expression, evaluation, err = statisticsExpression("", labels, "last", *window)
		} else {
			evaluation = *at
		}
		if err != nil {
			return nil, err
		}
		result, err := s.promBackends[route.Prometheus].Query(ctx, mcpstorage.PrometheusQueryRequest{
			Region:     region,
			Expression: "group by (region, hostname) (" + expression + ")",
			Time:       evaluation,
			MaxSeries:  DefaultMaxPoints,
		})
		err = normalizePrometheusError(ctx, "discover nodes", region, err)
		if err != nil {
			return nil, err
		}
		if len(result.Warnings) > 0 || len(result.Infos) > 0 {
			return nil, unsupported("object identity query has backend annotations; narrow the query and retry")
		}
		var hosts []string
		for _, sample := range result.Value.(model.Vector) {
			if string(sample.Metric["region"]) != region {
				return nil, invalid("object source returned a conflicting region")
			}
			if host := string(sample.Metric["hostname"]); host != "" {
				hosts = append(hosts, host)
			}
		}
		return hosts, nil
	}
	if window == nil {
		return nil, unsupported("point-in-time object lookup requires a Prometheus source")
	}
	route, err := s.storage.Resolve(StorageKindElasticsearch, region)
	if err != nil {
		return nil, err
	}
	store, err := s.esBackends[route.Elasticsearch].TracingStore(region)
	if err != nil {
		return nil, err
	}
	var hosts []string
	for _, runType := range []string{types.TracerRunTypeEvent, types.TracerRunTypeAutotracing} {
		values, err := store.Values(ctx, &tracingstore.Filter{
			Regions:       []string{region},
			Hostname:      hostname,
			Window:        *window,
			TracerRunType: runType,
			Limit:         1001,
		}, "hostname")
		err = normalizeStorageError(ctx, "discover nodes", region, err)
		if err != nil {
			return nil, err
		}
		if len(values) >= 1001 {
			return nil, invalid("object identity enumeration exceeds 1000 hosts; specify hostname scope")
		}
		hosts = append(hosts, values...)
	}
	return hosts, nil
}

func (s *Queries) SearchObservations(ctx context.Context, input *SearchObservationsRequest) (_ SearchObservationsResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	if input == nil {
		return SearchObservationsResponse{}, invalid("request is required")
	}
	request := *input
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return SearchObservationsResponse{}, err
	}
	defer done()
	if err := s.validateQueryWindow(request.Window); err != nil {
		return SearchObservationsResponse{}, err
	}
	identity, err := resolveNode(request.Object, request.Regions)
	if err != nil {
		return SearchObservationsResponse{}, err
	}
	if len(request.Dimensions) > 0 {
		return SearchObservationsResponse{}, unsupported("observation dimension filtering is not yet declared by these sources")
	}
	limit, err := pageLimit(request.Page)
	if err != nil {
		return SearchObservationsResponse{}, err
	}
	request.Regions = []string{identity.Region}
	cursor := request.Page.Cursor
	request.Page = PageRequest{}
	position, err := s.cursors.Decode(cursor, "search_observations", request)
	if err != nil {
		return SearchObservationsResponse{}, err
	}
	items := []ObservationDescriptor{}
	descriptorIssues := map[string][]QueryIssue{}
	var issues []QueryIssue
	forms := request.Forms
	wanted := func(form string) bool { return len(forms) == 0 || slices.Contains(forms, form) }
	for _, form := range forms {
		if form != "metric" && form != "event" && form != "autotracing" && form != "profile" {
			return SearchObservationsResponse{}, unsupported("observation form %q is not supported", form)
		}
		kind := StorageKindElasticsearch
		if form == "metric" {
			kind = StorageKindPrometheus
		}
		if len(s.storage.rules[kind]) == 0 {
			return SearchObservationsResponse{}, unsupported("observation form %q requires a configured %s source", form, kind)
		}
	}
	if len(s.storage.rules[StorageKindPrometheus])+len(s.storage.rules[StorageKindElasticsearch]) == 0 {
		return SearchObservationsResponse{}, unsupported("observation discovery requires a configured storage source")
	}
	if wanted("metric") && len(s.storage.rules[StorageKindPrometheus]) > 0 {
		route, err := s.storage.Resolve(StorageKindPrometheus, identity.Region)
		if err != nil {
			return SearchObservationsResponse{}, err
		}
		metricRequest := QueryMetricsRequest{
			Regions: []string{identity.Region},
			Window:  request.Window,
			Filters: []LabelFilter{{
				Name:     "hostname",
				Operator: FilterOperatorEqual,
				Values: []Value{{
					Kind:   ValueKindString,
					String: &identity.Hostname,
				}},
			}, {
				Name:     "region",
				Operator: FilterOperatorEqual,
				Values: []Value{{
					Kind:   ValueKindString,
					String: &identity.Region,
				}},
			}},
			Mode: QueryModeTimeSeries,
		}
		names, statuses, err := s.discoverMetricNames(ctx, s.promBackends[route.Prometheus], &metricRequest)
		if err != nil {
			return SearchObservationsResponse{}, err
		}
		for i := range statuses {
			statuses[i].Path = "/observations"
		}
		issues = append(issues, statuses...)
		metricLabels, err := metric.QueryLabels(observation.ScopeTypeUnknown)
		if err != nil {
			return SearchObservationsResponse{}, err
		}
		metricLabels = filterEqualityLabels(metricLabels)
		for _, name := range names {
			metricRequest.Names = []string{name}
			raw, err := json.Marshal(metricRequest)
			if err != nil {
				return SearchObservationsResponse{}, err
			}
			items = append(items, ObservationDescriptor{
				Regions:        []string{identity.Region},
				ID:             name,
				Form:           "metric",
				Labels:         metricLabels,
				Dimensions:     []string{},
				Help:           "Prometheus selector values; sample time and historical collection coverage may be unknown",
				QueryTool:      "query_metrics",
				QueryArguments: raw,
			})
		}
	}
	if len(s.storage.rules[StorageKindElasticsearch]) > 0 {
		// These are declared read capabilities; an entry does not assert collection
		// or coverage for the requested object and interval.
		if _, err := s.storage.Resolve(StorageKindElasticsearch, identity.Region); err != nil {
			return SearchObservationsResponse{}, err
		}
		labels := filterEqualityLabels(tracingstore.QueryLabels())
		for _, definition := range tracing.ObservationDefinitions() {
			if !wanted(definition.RunType) {
				continue
			}
			tool := "query_events"
			if definition.RunType == types.TracerRunTypeAutotracing {
				tool = "query_traces"
			}
			raw, err := json.Marshal(QueryTracingRequest{
				Regions:     []string{identity.Region},
				Object:      request.Object,
				Window:      request.Window,
				TracerTypes: []string{definition.RunType},
				TracerNames: []string{definition.Name},
			})
			if err != nil {
				return SearchObservationsResponse{}, err
			}
			items = append(items, ObservationDescriptor{
				Labels:         labels,
				Regions:        []string{identity.Region},
				ID:             "huatuo.tracing." + definition.RunType + "." + definition.Name + ".v1",
				Form:           definition.RunType,
				Dimensions:     []string{},
				Help:           "Read stored JSON; collection and historical coverage are unknown",
				QueryTool:      tool,
				QueryArguments: raw,
			})
		}
		if wanted("profile") {
			route, err := s.storage.Resolve(StorageKindElasticsearch, identity.Region)
			if err != nil {
				return SearchObservationsResponse{}, err
			}
			store, err := s.esBackends[route.Elasticsearch].ProfilingStore(identity.Region)
			if err != nil {
				return SearchObservationsResponse{}, err
			}
			profileTypes, err := store.Values(ctx, profileCatalogFilter(identity, &request.Window), "profile_type")
			err = normalizeStorageError(ctx, "list profile types", identity.Region, err)
			if err != nil {
				return SearchObservationsResponse{}, err
			}
			for _, profileType := range profileTypes {
				selection, err := profilequery.NewSelector(profileType)
				if err != nil {
					return SearchObservationsResponse{}, err
				}
				kind, mode := profiling.DescribeType(selection.ProfileName, selection.SampleType)
				definitions, definitionErr := selection.QueryLabels(observation.ScopeTypeHost)
				labels := make([]LabelDefinition, 0, len(definitions))
				for i := range definitions {
					if len(definitions[i].Operators) == 0 {
						continue
					}
					labels = append(labels, definitions[i].LabelDefinition)
				}
				if definitionErr != nil {
					issue := newQueryIssue("", QueryReasonDefinitionUnavailable)
					log.WithError(definitionErr).Warn("profile label definitions unavailable")
					descriptorIssues["profile/"+profileType] = []QueryIssue{issue}
				}

				raw, err := json.Marshal(QueryProfilesRequest{
					Selector: ProfileSelector{
						Regions:       []string{identity.Region},
						Object:        request.Object,
						Window:        request.Window,
						ProfileTypeID: profileType,
					},
				})
				if err != nil {
					return SearchObservationsResponse{}, err
				}
				items = append(items, ObservationDescriptor{
					Regions:        []string{identity.Region},
					ID:             profileType,
					Form:           "profile",
					Kind:           kind,
					Mode:           mode,
					SampleType:     selection.SampleType.Type,
					Unit:           selection.SampleType.Unit,
					Labels:         filterEqualityLabels(labels),
					Dimensions:     []string{},
					Help:           "Stored Profile type; collection coverage is unknown",
					QueryTool:      "query_profiles",
					QueryArguments: raw,
				})
			}
		}
	}
	if len(request.IDs) > 0 {
		items = slices.DeleteFunc(items, func(item ObservationDescriptor) bool { return !slices.Contains(request.IDs, item.ID) })
	}
	if position.QueryIndex != 0 || position.Offset > len(items) {
		return SearchObservationsResponse{}, invalid("observation cursor position no longer exists")
	}
	end := position.Offset + min(limit, len(items)-position.Offset)
	result := SearchObservationsResponse{Observations: items[position.Offset:end]}
	if end < len(items) {
		result.NextCursor, err = s.cursors.Encode("search_observations", request, pagePosition{Offset: end})
		if err != nil {
			return SearchObservationsResponse{}, err
		}
	}
	for i := range result.Observations {
		itemIssues := descriptorIssues[result.Observations[i].Form+"/"+result.Observations[i].ID]
		for j := range itemIssues {
			itemIssues[j].Path = fmt.Sprintf("/observations/%d", i)
			issues = append(issues, itemIssues[j])
		}
	}
	result.QueryStatus = newQueryStatus(issues)
	if err := s.checkOutput(ctx, result); err != nil {
		return SearchObservationsResponse{}, err
	}
	return result, nil
}

func (s *Queries) SearchRelations(ctx context.Context, input *SearchRelationsRequest) (_ SearchRelationsResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	if input == nil {
		return SearchRelationsResponse{}, invalid("request is required")
	}
	request := *input
	_, done, err := s.begin(ctx)
	if err != nil {
		return SearchRelationsResponse{}, err
	}
	defer done()
	if err := s.validateQueryWindow(request.Window); err != nil {
		return SearchRelationsResponse{}, err
	}
	if _, err := resolveNode(request.Object, request.Regions); err != nil {
		return SearchRelationsResponse{}, err
	}
	return SearchRelationsResponse{}, unsupported("historical Pod-to-node relations require cluster and Pod UID metadata; this tool is not registered by this build")
}

func profileCatalogFilter(identity nodeIdentity, window *TimeRange) *profilingstore.Filter {
	return &profilingstore.Filter{
		Scope:    observation.ScopeTypeHost,
		Region:   identity.Region,
		Hostname: identity.Hostname,
		Window:   window,
		Limit:    1001,
	}
}
