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
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/driver"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
	"github.com/ccfos/huatuo/pkg/types"
)

var errPageFull = errors.New("tool page is full")

func (s *Queries) QueryEvents(ctx context.Context, input *QueryTracingRequest) (QueryTracingResponse, error) {
	if input == nil {
		return QueryTracingResponse{}, invalid("request is required")
	}
	request := *input
	if len(request.TracerTypes) == 0 {
		request.TracerTypes = []string{types.TracerRunTypeEvent}
	}
	return s.queryTracing(ctx, &request, "query_events")
}

func (s *Queries) QueryTraces(ctx context.Context, input *QueryTracingRequest) (QueryTracingResponse, error) {
	if input == nil {
		return QueryTracingResponse{}, invalid("request is required")
	}
	request := *input
	if len(request.TracerTypes) == 0 {
		request.TracerTypes = []string{types.TracerRunTypeAutotracing}
	}
	return s.queryTracing(ctx, &request, "query_traces")
}

func tracingFilters(filters []LabelFilter) ([]driver.Filter, error) {
	var result []driver.Filter
	for i := range filters {
		filter := &filters[i]
		value, err := parseLabelFilterValue(filter)
		if err != nil {
			return nil, err
		}
		condition, err := tracingstore.BuildFieldFilter(filter.Name, driver.OpEq, []string{value})
		if err != nil {
			if errors.Is(err, driver.ErrUnsupported) {
				return nil, unsupported("tracing field %q is not queryable", filter.Name)
			}
			return nil, invalid("invalid condition for tracing field %q; check operator and value count", filter.Name)
		}
		result = append(result, condition)
	}
	return result, nil
}

func normalizedStrings(values []string) ([]string, error) {
	values = slices.Clone(values)
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return nil, invalid("query lists must not contain empty values")
		}
	}
	slices.Sort(values)
	return slices.Compact(values), nil
}

func (s *Queries) queryTracing(ctx context.Context, input *QueryTracingRequest, toolName string) (_ QueryTracingResponse, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(returnedErr) }()
	if input == nil {
		return QueryTracingResponse{}, invalid("request is required")
	}
	request := *input
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	defer done()
	if err := s.validateQueryWindow(request.Window); err != nil {
		return QueryTracingResponse{}, err
	}
	limit, err := pageLimit(request.Page)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	identity, err := resolveNode(request.Object, request.Regions)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	request.Regions = []string{identity.Region}
	request.TracerTypes, err = normalizedStrings(request.TracerTypes)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	for _, runType := range request.TracerTypes {
		if _, err := tracingstore.TimestampField(runType); err != nil {
			return QueryTracingResponse{}, unsupported("tracer type %q is not supported", runType)
		}
	}
	request.TracerNames, err = normalizedStrings(request.TracerNames)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	request.TracerIDs, err = normalizedStrings(request.TracerIDs)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	extra, err := tracingFilters(request.Filters)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	route, err := s.storage.Resolve(StorageKindElasticsearch, identity.Region)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	store, err := s.esBackends[route.Elasticsearch].TracingStore(identity.Region)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	cursor := request.Page.Cursor
	request.Page = PageRequest{}
	position, err := s.cursors.Decode(cursor, toolName, request)
	if err != nil {
		return QueryTracingResponse{}, err
	}
	if position.QueryIndex >= len(request.TracerTypes) {
		return QueryTracingResponse{}, invalid("page cursor query position is out of range")
	}
	response := QueryTracingResponse{Documents: []TracingDocument{}}
	var issues []QueryIssue
	for index := position.QueryIndex; index < len(request.TracerTypes); index++ {
		if err := ctx.Err(); err != nil {
			return QueryTracingResponse{}, err
		}
		runType := request.TracerTypes[index]
		offset := 0
		if index == position.QueryIndex {
			offset = position.Offset
		}
		delivered := 0
		hasMore := false

		err = store.Search(ctx, &tracingstore.Filter{
			Regions:       []string{identity.Region},
			Hostname:      identity.Hostname,
			Window:        request.Window,
			TracerRunType: runType,
			TracerNames:   request.TracerNames,
			TracerIDs:     request.TracerIDs,
			Extra:         extra,
			Limit:         limit - len(response.Documents) + 1,
			Offset:        offset,
		}, func(batch []*tracingstore.Document) error {
			for _, document := range batch {
				if err := ctx.Err(); err != nil {
					return err
				}
				if len(response.Documents) >= limit {
					hasMore = true
					return errPageFull
				}
				mapped, err := mapTracingDocument(document, identity.Region)
				if err != nil {
					return err
				}
				documentIssues := issues
				if toolName == "query_traces" && runType == types.TracerRunTypeAutotracing {
					if err := addCPUTraceView(s.profileViewBaseURL, &mapped); err != nil {
						log.WithError(err).WithField("tracer_id", document.TracerID).Warn("build CPU trace view")
						path := fmt.Sprintf("/documents/%d/view_url", len(response.Documents))
						documentIssues = append(documentIssues, queryIssueForError(path, err))
					}
				}

				response.Documents = append(response.Documents, mapped)
				// Reserve space for the signed cursor and issue metadata after stopping.
				response.Meta = responseMeta(documentIssues)
				size, err := outputSize(response)
				if err != nil {
					return err
				}
				if size+2048 > s.config.MaxOutputPerQuery {
					response.Documents = response.Documents[:len(response.Documents)-1]
					if len(response.Documents) == 0 {
						return ErrOutputLimitExceeded
					}
					hasMore = true
					return errPageFull
				}
				issues = documentIssues
				delivered++
			}
			return nil
		})
		err = normalizeStorageError(ctx, toolName, identity.Region, err)
		if err != nil && !errors.Is(err, errPageFull) {
			if ctx.Err() != nil {
				return QueryTracingResponse{}, ctx.Err()
			}
			if len(response.Documents) == 0 {
				return QueryTracingResponse{}, err
			}
			issue := queryIssueForError("/documents", err)
			if requestIndex := slices.Index(input.TracerTypes, runType); len(input.TracerTypes) > 1 && requestIndex >= 0 {
				issue.RequestPath = fmt.Sprintf("/tracer_types/%d", requestIndex)
			}
			issues = append(issues, issue)
			if errors.Is(err, ErrQueryTimeout) && errors.Is(err, ErrShardFailure) {
				shardIssue := newQueryIssue("/documents", QueryReasonShardFailed)
				shardIssue.RequestPath, shardIssue.Retryable = issue.RequestPath, true
				issues = append(issues, shardIssue)
			}
			// An incomplete stream does not establish a safe continuation position.
			response.NextCursor = ""
			break
		}
		if hasMore {
			response.NextCursor, err = s.cursors.Encode(toolName, request, pagePosition{
				QueryIndex: index,
				Offset:     offset + delivered,
			})
			if err != nil {
				return QueryTracingResponse{}, err
			}
			break
		}
	}
	response.Meta = responseMeta(issues)
	if err := s.checkOutput(ctx, response); err != nil {
		return QueryTracingResponse{}, err
	}
	return response, nil
}

func mapTracingDocument(document *tracingstore.Document, region string) (TracingDocument, error) {
	if document.Region != region || document.Hostname == "" || document.TracerID == "" {
		return TracingDocument{}, fmt.Errorf("stored tracing document is missing or conflicts with its query identity")
	}
	timestamp := document.ObservedTimestamp
	if document.TracerRunType == types.TracerRunTypeAutotracing {
		timestamp = document.StartedTimestamp
	}
	if timestamp == nil {
		return TracingDocument{}, fmt.Errorf("stored tracing document has no primary observation timestamp")
	}
	return TracingDocument{
		Document: document,
		Ref: TracingRecordRef{
			Region: document.Region,
			ID:     document.TracerID,
		},
		Timestamp: timestamp.Time,
		Objects:   metadataObjects(&document.Metadata),
	}, nil
}

func validateValue(value *Value) error {
	count := 0
	if value.String != nil {
		count++
	}
	if value.Integer != nil {
		count++
	}
	if value.Number != nil {
		count++
	}
	if value.Boolean != nil {
		count++
	}
	if value.Strings != nil {
		count++
	}
	if value.Integers != nil {
		count++
	}
	valid := value.Kind == "string" && value.String != nil || value.Kind == "integer" && value.Integer != nil ||
		value.Kind == "number" && value.Number != nil || value.Kind == "boolean" && value.Boolean != nil ||
		value.Kind == "strings" && value.Strings != nil || value.Kind == "integers" && value.Integers != nil
	if count != 1 || !valid {
		return invalid("field value must set exactly the member selected by kind")
	}
	return nil
}
