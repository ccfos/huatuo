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

package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/types"
)

// Filter selects one record type using its producer-owned observation time.
type Filter struct {
	Regions       []string
	Hostname      string
	Hostnames     []string
	ContainerID   string
	Window        observation.TimeRange
	ByUploadTime  bool
	TracerRunType string
	TracerNames   []string
	TracerIDs     []string
	TracerTaskIDs []string
	Extra         []driver.Filter
	Limit         int
	Offset        int
	// SkipInvalidRecords lets callers return usable results from a mixed batch.
	SkipInvalidRecords bool
}

// Get retrieves a tracing document by its Elasticsearch document ID.
func (s *Store) Get(ctx context.Context, id string) (*Document, error) {
	if s.queryStore == nil {
		return nil, fmt.Errorf("%w: tracing Elasticsearch query store is not configured", driver.ErrUnsupported)
	}
	return s.queryStore.Get(ctx, id)
}

// Search streams bounded batches from the ES read backend, never the write fanout.
func (s *Store) Search(ctx context.Context, filter *Filter, consume func([]*Document) error) error {
	if s.queryStore == nil {
		return fmt.Errorf("%w: tracing Elasticsearch query store is not configured", driver.ErrUnsupported)
	}
	query, err := buildSearchQuery(filter)
	if err != nil {
		return err
	}
	if filter.SkipInvalidRecords {
		return s.queryStore.QueryValidRecords(ctx, query, consume)
	}
	return s.queryStore.Query(ctx, query, consume)
}

func (s *Store) Values(ctx context.Context, filter *Filter, field string) ([]string, error) {
	if s.queryStore == nil {
		return nil, fmt.Errorf("%w: tracing Elasticsearch query store is not configured", driver.ErrUnsupported)
	}
	switch field {
	case observation.FieldRegion, observation.FieldHostname, observation.FieldContainerID,
		types.DocumentFieldTracerName, types.DocumentFieldTracerID, types.DocumentFieldTracerType:
	default:
		return nil, fmt.Errorf("%w: tracing aggregation field %q", driver.ErrInvalidField, field)
	}
	query, err := buildSearchQuery(filter)
	if err != nil {
		return nil, err
	}
	return s.queryStore.Values(ctx, field+".keyword", query, min(filter.Limit, 1001))
}

// TimestampField selects the field used to filter and order records.
func TimestampField(runType string) (string, error) {
	switch runType {
	case types.TracerRunTypeEvent, types.TracerRunTypeTracing:
		return types.DocumentFieldObservedTimestamp, nil
	case types.TracerRunTypeAutotracing:
		return types.DocumentFieldStartedTimestamp, nil
	default:
		return "", fmt.Errorf("%w: tracing record type %q", driver.ErrUnsupported, runType)
	}
}

func buildSearchQuery(filter *Filter) (driver.Query, error) {
	if filter == nil || filter.Limit <= 0 || filter.Offset < 0 {
		return driver.Query{}, fmt.Errorf("%w: tracing requires a filter, positive limit, and nonnegative offset", driver.ErrInvalidQuery)
	}
	if (len(filter.Regions) == 0 && !filter.ByUploadTime) || filter.Window.Start.IsZero() || filter.Window.End.IsZero() || !filter.Window.Start.Before(filter.Window.End) {
		return driver.Query{}, fmt.Errorf("%w: tracing requires regions and a nonempty observation window", driver.ErrInvalidQuery)
	}
	for _, region := range filter.Regions {
		if region == "" {
			return driver.Query{}, fmt.Errorf("%w: empty tracing region", driver.ErrInvalidQuery)
		}
	}
	timestamp, err := TimestampField(filter.TracerRunType)
	if err != nil {
		return driver.Query{}, err
	}
	if filter.ByUploadTime {
		timestamp = types.DocumentFieldUploadedTimestamp
	}
	conditions := make([]driver.Filter, 0, 9)
	if len(filter.Regions) > 0 {
		conditions = append(conditions, driver.Filter{Field: observation.FieldRegion + ".keyword", Op: driver.OpIn, Value: filter.Regions})
	}
	query := driver.Query{
		Filters: append(
			conditions,
			driver.Filter{
				Field: types.DocumentFieldTracerType + ".keyword",
				Op:    driver.OpEq,
				Value: filter.TracerRunType,
			},
			driver.Filter{
				Field: timestamp,
				Op:    driver.OpGte,
				Value: timeutil.FormatUTC(filter.Window.Start),
			},
			driver.Filter{
				Field: timestamp,
				Op:    driver.OpLt,
				Value: timeutil.FormatUTC(filter.Window.End),
			},
		),
		Sorts: []driver.Sort{
			{
				Field:        timestamp,
				Desc:         filter.ByUploadTime,
				UnmappedType: "date",
			},
			{
				Field:        types.DocumentFieldTracerID + ".keyword",
				UnmappedType: "keyword",
			},
		},
		Limit:  filter.Limit,
		Offset: filter.Offset,
	}
	if filter.ByUploadTime {
		query.Filters = append(query.Filters, driver.Filter{Field: types.DocumentFieldStartedTimestamp, Op: driver.OpExists})
	}
	if len(filter.Hostnames) > 0 {
		query.Filters = append(query.Filters, driver.Filter{Field: observation.FieldHostname + ".keyword", Op: driver.OpIn, Value: filter.Hostnames})
	}
	for _, item := range []struct{ field, value string }{
		{observation.FieldHostname, filter.Hostname},
		{observation.FieldContainerID, filter.ContainerID},
	} {
		if item.value != "" {
			query.Filters = append(query.Filters, driver.Filter{
				Field: item.field + ".keyword",
				Op:    driver.OpEq,
				Value: item.value,
			})
		}
	}
	if len(filter.TracerNames) > 0 {
		query.Filters = append(query.Filters, driver.Filter{
			Field: types.DocumentFieldTracerName + ".keyword",
			Op:    driver.OpIn,
			Value: filter.TracerNames,
		})
	}
	if len(filter.TracerIDs) > 0 {
		query.Filters = append(query.Filters, driver.Filter{
			Field: types.DocumentFieldTracerID + ".keyword",
			Op:    driver.OpIn,
			Value: filter.TracerIDs,
		})
	}
	if len(filter.TracerTaskIDs) > 0 {
		query.Filters = append(query.Filters, driver.Filter{
			Field: types.DocumentFieldTracerTaskID + ".keyword",
			Op:    driver.OpIn,
			Value: filter.TracerTaskIDs,
		})
	}
	// Extra is an internal, business-validated filter list, never raw caller DSL.
	for _, condition := range filter.Extra {
		condition.Field += ".keyword"
		query.Filters = append(query.Filters, condition)
	}
	return query, nil
}

// QueryLabels declares indexed metadata and the operations tracing reads support.
func QueryLabels() []observation.LabelDefinition {
	fields, _ := observation.MetadataLabels(observation.ScopeTypeUnknown)
	for i := range fields {
		fields[i].Operators = []string{"eq", "ne", "in", "exists", "not_exists"}
	}
	fields = append(fields, observation.LabelDefinition{
		Name:      types.DocumentFieldTracerTaskID,
		Help:      "Collection ID shared by related observations",
		ValueKind: "string",
		Operators: []string{"eq", "ne", "in", "exists", "not_exists"},
	})
	return fields
}

// BuildFieldFilter validates a business condition before physical field mapping.
func BuildFieldFilter(field string, operator driver.Op, values []string) (driver.Filter, error) {
	if field != types.DocumentFieldTracerTaskID && !observation.IsMetadataField(field) {
		return driver.Filter{}, fmt.Errorf("%w: tracing field %q is not queryable", driver.ErrUnsupported, field)
	}
	result := driver.Filter{
		Field: field,
		Op:    operator,
	}
	switch operator {
	case driver.OpEq, driver.OpNe:
		if len(values) != 1 {
			return driver.Filter{}, fmt.Errorf("%w: field %q requires one string value", driver.ErrInvalidQuery, field)
		}
		result.Value = values[0]
	case driver.OpIn:
		if len(values) == 0 {
			return driver.Filter{}, fmt.Errorf("%w: field %q requires string values", driver.ErrInvalidQuery, field)
		}
		result.Value = slices.Clone(values)
	case driver.OpExists, driver.OpNotExists:
		if len(values) != 0 {
			return driver.Filter{}, fmt.Errorf("%w: existence field %q does not accept values", driver.ErrInvalidQuery, field)
		}
	default:
		return driver.Filter{}, fmt.Errorf("%w: operator %q is not supported for tracing field %q", driver.ErrInvalidQuery, operator, field)
	}
	return result, nil
}

// SearchTask reads on-demand tracing observations sharing a task ID.
func (s *Store) SearchTask(ctx context.Context, taskID string, limit, offset, batchSize int, consume func([]*Document) error) (bool, error) {
	if s == nil || s.queryStore == nil {
		return false, fmt.Errorf("%w: tracing query storage is not configured", driver.ErrUnsupported)
	}
	if taskID == "" || limit <= 0 || offset < 0 {
		return false, fmt.Errorf("%w: task and valid pagination are required", driver.ErrInvalidQuery)
	}
	return s.queryStore.QueryPage(ctx, driver.Query{
		Filters: []driver.Filter{
			{
				Field: types.DocumentFieldTracerType + ".keyword",
				Op:    driver.OpEq,
				Value: types.TracerRunTypeTracing,
			},
			{
				Field: types.DocumentFieldTracerTaskID + ".keyword",
				Op:    driver.OpEq,
				Value: taskID,
			},
		},
		Sorts: []driver.Sort{
			{
				Field:        types.DocumentFieldUploadedTimestamp,
				Desc:         true,
				UnmappedType: "date",
			},
			{
				Field:        types.DocumentFieldTracerID + ".keyword",
				UnmappedType: "keyword",
			},
		},
		Limit:     limit,
		BatchSize: batchSize,
		Offset:    offset,
	}, consume)
}
