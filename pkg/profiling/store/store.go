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
	"errors"
	"fmt"
	"time"

	"github.com/rs/xid"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	maxValuesSize = 1001
)

// Config contains the Elasticsearch settings used by profiling storage.
type Config struct {
	Addresses []string
	Username  string
	Password  string
	Index     string
}

// Filter selects profiling aggregation windows.
type Filter struct {
	Scope              observation.Scope
	ID                 string
	Region             string
	Hostname           string
	ContainerID        string
	ContainerName      string
	ContainerHostname  string
	ContainerNamespace string
	ContainerType      string
	ContainerQoS       string
	TracerID           string
	TaskID             string
	StartTime          time.Time
	Window             *observation.TimeRange
	EndTime            time.Time
	ProfileType        string
	Limit              int
	BatchSize          int
	Offset             int
}

// Store persists and queries profiling aggregation windows.
type Store struct {
	store   *storage.Store[*Document]
	commits *commitStore
}

// NewFromConfig creates profiling storage backed by Elasticsearch.
func NewFromConfig(ctx context.Context, config *Config) (*Store, error) {
	if config == nil {
		return nil, errors.New("create profiling store: config is required")
	}
	profileStore, err := storage.NewFromConfig[*Document](ctx, &driver.Config{
		Driver:      "elasticsearch",
		ESAddresses: config.Addresses,
		ESUsername:  config.Username,
		ESPassword:  config.Password,
		ESIndex:     config.Index,
	}, Collection, mapper{})
	if err != nil {
		return nil, err
	}
	log.WithField("driver", "elasticsearch").WithField("index", config.Index).Info(
		"initialized profile storage",
	)
	commits, err := newCommitStore(ctx, &driver.Config{
		Driver:      "elasticsearch",
		ESAddresses: config.Addresses,
		ESUsername:  config.Username,
		ESPassword:  config.Password,
		ESIndex:     config.Index,
	})
	if err != nil {
		return nil, errors.Join(err, profileStore.Close(context.WithoutCancel(ctx)))
	}
	return &Store{
		store:   profileStore,
		commits: commits,
	}, nil
}

// SaveSync persists a profiling window and waits until subsequent queries can see it.
func (s *Store) SaveSync(ctx context.Context, document *Document) error {
	if s == nil || s.store == nil {
		return errors.New("profile storage is not initialized")
	}
	if document == nil {
		return errors.New("profiling document is required")
	}
	document.UploadedTimestamp = timeutil.Now()
	if document.ID == "" {
		document.ID = xid.New().String()
	}
	return s.store.Save(ctx, document, driver.SaveOptions{WaitForVisibility: true})
}

// Close releases the underlying storage client.
func (s *Store) Close(ctx context.Context) error {
	if s == nil || s.store == nil {
		return nil
	}
	return errors.Join(s.store.Close(ctx), s.commits.Close(ctx))
}

// Ready checks whether the backing store can serve queries.
func (s *Store) Ready(ctx context.Context) error {
	if s == nil || s.store == nil {
		return errors.New("profile storage is not initialized")
	}
	if _, err := s.store.Count(ctx, driver.Query{Limit: 1}); err != nil {
		return fmt.Errorf("profile storage readiness: %w", err)
	}
	if s.commits != nil {
		return s.commits.Ready(ctx)
	}
	return nil
}

// GetCommitted retrieves one window by document ID if its task is published.
func (s *Store) GetCommitted(ctx context.Context, id string) (*Document, error) {
	document, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	published, err := s.IsCommitted(ctx, document.TaskID)
	if err != nil {
		return nil, err
	}
	if !published {
		return nil, driver.ErrNotFound
	}
	return document, nil
}

// Search delivers matching profiling windows without retaining earlier batches.
func (s *Store) Search(ctx context.Context, filter *Filter, consume func([]*Document) error) error {
	if s == nil || s.store == nil {
		return errors.New("profile storage is not initialized")
	}
	if err := validateObservationWindow(filter); err != nil {
		return err
	}
	return s.store.Query(ctx, buildSearchQuery(filter), consume)
}

// SearchPage delivers matching windows in stable order and reports whether another window exists.
func (s *Store) SearchPage(
	ctx context.Context,
	filter *Filter,
	consume func([]*Document) error,
) (hasMore bool, err error) {
	if s == nil || s.store == nil {
		return false, errors.New("profile storage is not initialized")
	}
	if err := validateObservationWindow(filter); err != nil {
		return false, err
	}

	q := buildSearchQuery(filter)
	q.Sorts = append(q.Sorts, driver.Sort{Field: fieldID + ".keyword", UnmappedType: "keyword"})
	return s.store.QueryPage(ctx, q, consume)
}

// Values returns distinct indexed values matching filter.
func (s *Store) Values(
	ctx context.Context,
	filter *Filter,
	field string,
) ([]string, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("profile storage is not initialized")
	}
	if err := validateObservationWindow(filter); err != nil {
		return nil, err
	}
	normalizedField, err := normalizeAggregationField(field)
	if err != nil {
		return nil, err
	}
	return s.store.Values(
		ctx,
		normalizedField+".keyword",
		buildAggregationQuery(filter),
		normalizeValuesSize(filter),
	)
}

func buildSearchQuery(filter *Filter) driver.Query {
	query := buildAggregationQuery(filter)
	if filter != nil {
		query.Limit = filter.Limit
		query.BatchSize = filter.BatchSize
		query.Offset = filter.Offset
	}
	timestampField := types.DocumentFieldUploadedTimestamp
	if filter != nil && (filter.Window != nil || filter.ProfileType == profiling.ProfileTypePhysicalUsage) {
		timestampField = types.DocumentFieldObservedTimestamp
	}
	query.Sorts = []driver.Sort{{
		Field:        timestampField,
		Desc:         true,
		UnmappedType: "date",
	}}
	return query
}

func buildAggregationQuery(filter *Filter) driver.Query {
	query := driver.Query{Filters: []driver.Filter{{
		Field: types.DocumentFieldTracerType + ".keyword",
		Op:    driver.OpEq,
		Value: types.TracerRunTypeProfiling,
	}}}
	if filter == nil {
		return query
	}
	// Live snapshots are selected by observation time, independent of delivery lag.
	timestampField := types.DocumentFieldUploadedTimestamp
	if filter.Window != nil || filter.ProfileType == profiling.ProfileTypePhysicalUsage {
		timestampField = types.DocumentFieldObservedTimestamp
	}
	if filter.Window != nil {
		query.Filters = append(
			query.Filters,
			driver.Filter{
				Field: timestampField,
				Op:    driver.OpGte,
				Value: timeutil.FormatUTC(filter.Window.Start),
			},
			driver.Filter{
				Field: timestampField,
				Op:    driver.OpLt,
				Value: timeutil.FormatUTC(filter.Window.End),
			},
		)
	}
	if !filter.StartTime.IsZero() {
		query.Filters = append(query.Filters, driver.Filter{
			Field: timestampField,
			Op:    driver.OpGte,
			Value: timeutil.FormatUTC(filter.StartTime),
		})
	}
	if !filter.EndTime.IsZero() {
		query.Filters = append(query.Filters, driver.Filter{
			Field: timestampField,
			Op:    driver.OpLte,
			Value: timeutil.FormatUTC(filter.EndTime),
		})
	}
	if filter.TracerID != "" || filter.ID != "" {
		id := filter.TracerID
		if id == "" {
			id = filter.ID
		}
		query.Filters = append(query.Filters, driver.Filter{
			Field: types.DocumentFieldTracerID + ".keyword",
			Op:    driver.OpEq,
			Value: id,
		})
	}
	appendTextFilter := func(field, value string) {
		if value == "" {
			return
		}
		query.Filters = append(query.Filters, driver.Filter{
			Field: field + ".keyword",
			Op:    driver.OpEq,
			Value: value,
		})
	}
	appendTextFilter(types.DocumentFieldTaskID, filter.TaskID)
	appendTextFilter(observation.FieldRegion, filter.Region)
	appendTextFilter(observation.FieldContainerID, filter.ContainerID)
	appendTextFilter(observation.FieldContainerName, filter.ContainerName)
	appendTextFilter(observation.FieldContainerHostname, filter.ContainerHostname)
	appendTextFilter(observation.FieldContainerNamespace, filter.ContainerNamespace)
	appendTextFilter(observation.FieldContainerType, filter.ContainerType)
	appendTextFilter(observation.FieldContainerQoS, filter.ContainerQoS)
	appendTextFilter(fieldProfileType, filter.ProfileType)
	appendTextFilter(observation.FieldHostname, filter.Hostname)
	switch filter.Scope {
	case observation.ScopeTypeHost:
		query.Filters = append(query.Filters, driver.Filter{
			Field: observation.FieldContainerID,
			Op:    driver.OpNotExists,
		})
	case observation.ScopeTypeContainer:
		query.Filters = append(query.Filters, driver.Filter{
			Field: observation.FieldContainerID,
			Op:    driver.OpExists,
		})
	}
	return query
}

func normalizeAggregationField(field string) (string, error) {
	switch field {
	case "id":
		return types.DocumentFieldTracerID, nil
	case "profile_type":
		return fieldProfileType, nil
	case observation.FieldRegion,
		observation.FieldHostname,
		observation.FieldContainerHostname,
		observation.FieldContainerNamespace,
		observation.FieldContainerID,
		observation.FieldContainerName,
		observation.FieldContainerType,
		observation.FieldContainerQoS,
		types.DocumentFieldTracerName,
		types.DocumentFieldTaskID,
		types.DocumentFieldTracerID,
		types.DocumentFieldTracerType:
		return field, nil
	default:
		return "", fmt.Errorf("invalid aggregation field: %q", field)
	}
}

func normalizeValuesSize(filter *Filter) int {
	if filter == nil || filter.Limit <= 0 {
		return 100
	}
	return min(filter.Limit, maxValuesSize)
}

// Commit publishes a task after its caller has persisted all windows successfully.
func (s *Store) Commit(ctx context.Context, taskID string) error {
	if s == nil || s.commits == nil {
		return errors.New("profiling commit store is not initialized")
	}
	if taskID == "" {
		return errors.New("profiling commit requires task ID")
	}
	return s.commits.Commit(ctx, taskID)
}

// IsCommitted reports whether a task has a durable completion marker.
func (s *Store) IsCommitted(ctx context.Context, taskID string) (bool, error) {
	if s == nil || s.commits == nil {
		return false, errors.New("profiling commit store is not initialized")
	}
	return s.commits.IsCommitted(ctx, taskID)
}

func validateObservationWindow(filter *Filter) error {
	if filter == nil || filter.Window == nil {
		return nil
	}
	if !filter.StartTime.IsZero() || !filter.EndTime.IsZero() {
		return fmt.Errorf("%w: observation window cannot be combined with legacy start or end time", driver.ErrInvalidQuery)
	}
	if filter.Window.Start.IsZero() || filter.Window.End.IsZero() || !filter.Window.Start.Before(filter.Window.End) {
		return fmt.Errorf("%w: observation window requires nonzero start < end", driver.ErrInvalidQuery)
	}
	return nil
}

// QueryLabels declares the document conditions supported by profiling reads.
func QueryLabels(scope observation.Scope) ([]observation.LabelDefinition, error) {
	metadata, err := observation.MetadataLabels(scope)
	if err != nil {
		return nil, err
	}
	// The legacy empty LabelNames response exposes this declaration order.
	result := []observation.LabelDefinition{
		{
			Name:      "tracer_id",
			Help:      "Profiling observation ID",
			ValueKind: "string",
		},
		{Name: types.DocumentFieldTaskID, Help: "Profiling task ID", ValueKind: "string"},
		{
			Name:      "scope",
			Help:      "Host or container scope",
			ValueKind: "string",
		},
	}
	result = append(result, metadata...)
	result = append(result, observation.LabelDefinition{
		Name:      "profile_type",
		Help:      "Stored profile type",
		ValueKind: "string",
	})
	for i := range result {
		result[i].Operators = []string{"eq"}
	}
	// Indexed identity is readable by the legacy value API, but not a selector.
	result = append(
		result,
		observation.LabelDefinition{
			Name:      "tracer_name",
			Help:      "Producer name",
			ValueKind: "string",
		},
		observation.LabelDefinition{
			Name:      "tracer_type",
			Help:      "Observation category",
			ValueKind: "string",
		},
	)
	return result, nil
}

// ListByTracerID returns one page of profiling windows for a task.
func (s *Store) ListByTracerID(
	ctx context.Context,
	tracerID string,
	limit int,
	offset int,
) ([]*Document, error) {
	var documents []*Document
	err := s.Search(ctx, &Filter{
		TracerID: tracerID,
		Limit:    limit,
		Offset:   offset,
	}, func(batch []*Document) error {
		documents = append(documents, batch...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return documents, nil
}
