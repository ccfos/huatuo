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

// Serve the original pprof for a published single-window result.
package query

import (
	"context"
	"errors"
	"fmt"
	"time"

	googlev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
	querierv1 "github.com/grafana/pyroscope/api/gen/proto/go/querier/v1"

	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/observation"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
)

// SelectMergeProfile returns one published pprof window with all its sample values.
func (s *ProfileQueryService) SelectMergeProfile(ctx context.Context, req *querierv1.SelectMergeProfileRequest) (_ *googlev1.Profile, returnedErr error) {
	defer func() { returnedErr = normalizeQueryError(ctx, returnedErr) }()
	if req == nil || req.Start <= 0 || req.End < req.Start {
		return nil, fmt.Errorf("%w: a valid profile query time range is required", ErrInvalidQuery)
	}
	if req.GetMaxNodes() != 0 || req.GetStackTraceSelector() != nil {
		return nil, fmt.Errorf("%w: pprof query supports time and label selection", ErrInvalidQuery)
	}
	if _, err := window.Metadata(req.ProfileTypeID); err != nil {
		return nil, errors.Join(ErrInvalidQuery, err)
	}
	selector, err := ParseSelector(req.LabelSelector, req.ProfileTypeID)
	if err != nil {
		return nil, err
	}

	filter := &selector.DocumentFilter
	if filter.ID == "" {
		return nil, fmt.Errorf("%w: pprof query requires a single task id", ErrInvalidQuery)
	}
	if filter.Scope == observation.ScopeTypeUnknown {
		return nil, fmt.Errorf("%w: scope must be host or container", ErrInvalidQuery)
	}
	if err := validateProfileHostScope(filter); err != nil {
		return nil, err
	}
	committed, err := s.profileStorage.IsCommitted(ctx, filter.ID)
	if err != nil {
		return nil, fmt.Errorf("check profile publication: %w", err)
	}
	if !committed {
		return nil, ErrProfilesAbsent
	}

	filter.StartTime = time.UnixMilli(req.Start)
	filter.EndTime = time.UnixMilli(req.End)
	// Read a second record to distinguish an exact window from a broader selection.
	filter.Limit = 2
	var profile *googlev1.Profile
	err = s.profileStorage.Search(ctx, filter, func(batch []*profilingstore.Document) error {
		for _, document := range batch {
			if profile != nil {
				return fmt.Errorf("%w: pprof query matched more than one window; narrow the time range", ErrInvalidQuery)
			}
			if document.ProfileData.ProfileType != req.ProfileTypeID {
				return fmt.Errorf("stored profile type %q does not match query type %q", document.ProfileData.ProfileType, req.ProfileTypeID)
			}
			profile = document.ProfileData.Profile
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("query pprof window: %w", err)
	}
	if profile == nil {
		return nil, ErrProfilesAbsent
	}
	if len(profile.Sample) > maxProfileQuerySamples {
		return nil, fmt.Errorf("%w: pprof window exceeds %d samples", ErrInvalidQuery, maxProfileQuerySamples)
	}
	if len(selector.SampleMatchers) == 0 {
		return profile, nil
	}

	selected := profile.Sample[:0]
	for _, sample := range profile.Sample {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		matched, err := matchSampleLabels(profile, sample, selector.SampleMatchers)
		if err != nil {
			return nil, err
		}
		if matched {
			selected = append(selected, sample)
		}
	}
	profile.Sample = selected
	return profile, nil
}
