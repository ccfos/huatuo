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
	"time"
)

const (
	MaxQueryTimeRange          = 12 * time.Hour
	MaxRegionsPerQuery         = 1
	DefaultPageLimit           = 100
	DefaultRawProfilePageLimit = 20
	DefaultMaxSeries           = 100
	DefaultMaxPoints           = 100_000
	DefaultMaxStatisticQueries = 128
	DefaultStepSeconds         = 60
	maxPageLimit               = 1000
)

var toolNames = [...]string{
	"search_objects", "search_observations", "search_relations", "query_metrics",
	"query_events", "query_traces", "query_profiles", "compare_profiles",
}

// CheckLimit checks a positive limit against its internal ceiling.
func CheckLimit[T ~int | ~int64](name string, value, maximum T) error {
	if value <= 0 || value > maximum {
		return invalid("%s=%d must be greater than zero and at most %d", name, value, maximum)
	}
	return nil
}

func requireSingleRegion(regions []string) (string, error) {
	unique := make(map[string]struct{}, len(regions))
	for _, region := range regions {
		if region == "" {
			return "", invalid("region must not be empty")
		}
		unique[region] = struct{}{}
	}
	if err := CheckLimit("regions", len(unique), MaxRegionsPerQuery); err != nil {
		return "", err
	}
	var result string
	for region := range unique {
		result = region
	}
	return result, nil
}

func (s *Queries) validateQueryWindow(window TimeRange) error {
	if window.Start.IsZero() || window.End.IsZero() || !window.Start.Before(window.End) {
		return invalid("window requires start < end and nonzero absolute timestamps")
	}
	if window.End.Sub(window.Start) > time.Duration(s.config.MaxQueryTimeRange) {
		return invalid("window exceeds MCP.MaxQueryTimeRange=%s", time.Duration(s.config.MaxQueryTimeRange))
	}
	return nil
}

func pageLimit(page PageRequest) (int, error) {
	limit := page.Limit
	if limit == 0 {
		limit = DefaultPageLimit
	}
	return limit, CheckLimit("page.limit", limit, maxPageLimit)
}

// outputSize counts the JSON payload without the protocol envelope.
func outputSize(value any) (int64, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return 0, fmt.Errorf("marshal query result: %w", err)
	}
	return int64(len(data)), nil
}

func (s *Queries) checkOutput(ctx context.Context, value any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	size, err := outputSize(value)
	if err != nil {
		return err
	}
	if size > s.config.MaxOutputPerQuery {
		return &QueryError{
			Reason:  "output_limit_exceeded",
			Message: "result exceeds MCP.MaxOutputPerQuery; narrow the window or filters, or reduce the page size",
		}
	}
	return ctx.Err()
}
