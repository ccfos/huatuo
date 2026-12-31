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

	"golang.org/x/time/rate"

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

var duplicateWindowWarning = rate.Sometimes{Interval: time.Minute}

// Config contains the Elasticsearch settings used by profiling storage.
type Config struct {
	Addresses []string
	Username  string
	Password  string
	Index     string
}

// Filter selects profiling aggregation windows.
type Filter struct {
	SampleRange        *observation.TimeRange
	Scope              observation.Scope
	Region             string
	Hostname           string
	ContainerID        string
	ContainerName      string
	ContainerHostname  string
	ContainerNamespace string
	ContainerType      string
	ContainerQoS       string
	TracerID           string
	TracerTaskID       string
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

// SaveSync waits for newly created windows to become searchable.
// An existing tracer ID keeps its first window, including its upload time.
func (s *Store) SaveSync(ctx context.Context, document *Document) error {
	if s == nil || s.store == nil {
		return errors.New("profile storage is not initialized")
	}
	if document == nil {
		return errors.New("profiling document is required")
	}
	candidate := *document
	candidate.UploadedTimestamp = timeutil.Now()
	if data := document.ProfileData; data != nil && data.ProfileTypes.HasCPUTime() && data.Profile != nil {
		profileData := *data
		if err := profileData.setSampleBounds(candidate.UploadedTimestamp.UnixMilli()); err != nil {
			return err
		}
		candidate.ProfileData = &profileData
	}
	err := s.store.Save(ctx, &candidate, driver.SaveOptions{
		Mode:              driver.SaveModeCreateOnly,
		WaitForVisibility: true,
	})
	if errors.Is(err, driver.ErrAlreadyExists) {
		duplicateWindowWarning.Do(func() {
			log.WithField("tracer_task_id", document.TracerTaskID).
				WithField("tracer_id", document.TracerID).
				Warn("profiling window skipped: tracer_id already exists")
		})
		return nil
	}
	if err != nil {
		return err
	}
	document.UploadedTimestamp = candidate.UploadedTimestamp
	document.ProfileData = candidate.ProfileData
	return nil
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

// GetCommitted retrieves one window by tracer ID if its task is published.
func (s *Store) GetCommitted(ctx context.Context, tracerID string) (*Document, error) {
	if err := observation.ValidateID(tracerID); err != nil {
		return nil, fmt.Errorf("tracer_id: %w", err)
	}
	document, err := s.store.Get(ctx, tracerID)
	if err != nil {
		return nil, err
	}
	published, err := s.IsCommitted(ctx, document.TracerTaskID)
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
	q.Sorts = append(q.Sorts, driver.Sort{Field: types.DocumentFieldTracerID + ".keyword", UnmappedType: "keyword"})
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
	if filter != nil && (filter.Window != nil || profiling.IsPhysicalUsageID(filter.ProfileType)) {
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
	if span := filter.SampleRange; span != nil {
		// Untimed CPU windows include the upload millisecond at the end.
		// The query layer checks the exact bounds of timestamped hits.
		query.Filters = append(query.Filters,
			driver.Filter{Field: "profile_data.first_ms", Op: driver.OpLte, Value: span.End.UnixMilli()},
			driver.Filter{Field: "profile_data.last_ms", Op: driver.OpGte, Value: span.Start.UnixMilli()})
	}
	// Live snapshots are selected by observation time, independent of delivery lag.
	timestampField := types.DocumentFieldUploadedTimestamp
	if filter.Window != nil || profiling.IsPhysicalUsageID(filter.ProfileType) {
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
	appendTextFilter(types.DocumentFieldTracerID, filter.TracerID)
	appendTextFilter(types.DocumentFieldTracerTaskID, filter.TracerTaskID)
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
		types.DocumentFieldTracerTaskID,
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

// Commit publishes a task after its caller has processed all windows successfully.
func (s *Store) Commit(ctx context.Context, tracerTaskID string) error {
	if s == nil || s.commits == nil {
		return errors.New("profiling commit store is not initialized")
	}
	if err := observation.ValidateID(tracerTaskID); err != nil {
		return fmt.Errorf("tracer_task_id: %w", err)
	}
	return s.commits.Commit(ctx, tracerTaskID)
}

// IsCommitted reports whether a task has a durable completion marker.
func (s *Store) IsCommitted(ctx context.Context, tracerTaskID string) (bool, error) {
	if s == nil || s.commits == nil {
		return false, errors.New("profiling commit store is not initialized")
	}
	if err := observation.ValidateID(tracerTaskID); err != nil {
		return false, fmt.Errorf("tracer_task_id: %w", err)
	}
	return s.commits.IsCommitted(ctx, tracerTaskID)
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
	// LabelNames exposes this declaration order.
	result := []observation.LabelDefinition{
		{
			Name:      types.DocumentFieldTracerID,
			Help:      "Profiling observation ID",
			ValueKind: "string",
		},
		{Name: types.DocumentFieldTracerTaskID, Help: "Profiling task ID", ValueKind: "string"},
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
