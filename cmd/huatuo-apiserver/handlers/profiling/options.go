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

package profiling

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/httpserver/auth"
	"github.com/ccfos/huatuo/internal/job"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
)

// DashboardOption retains the start time for task IDs until the UI formats it.
type DashboardOption struct {
	Value     string
	StartedAt time.Time
}

// DashboardOptions keeps distinct choices from each successful source.
// Automatic summaries may have no Job. Each recording requires a readable Job.
func (s *Service) DashboardOptions(ctx context.Context, principal auth.Principal, field string, f *profilingstore.Filter) ([]DashboardOption, error) {
	var summaries []string
	var options []DashboardOption
	var summaryErr, recordingErr error
	if f.ProfileType != profilequery.OnCPURecordingView {
		summaries, summaryErr = s.profileStore.UploadedValues(ctx, f, field)
	}
	if s.recordings != nil && (f.ProfileType == "" || f.ProfileType == profilequery.OnCPURecordingView) {
		options, recordingErr = s.recordingOptions(ctx, principal, field, f)
	}
	if summaryErr == nil {
		options = slices.Grow(options, len(summaries))
		for _, value := range summaries {
			if value != "" {
				options = append(options, DashboardOption{Value: value})
			}
		}
	}

	slices.SortFunc(options, func(a, b DashboardOption) int {
		if order := b.StartedAt.Compare(a.StartedAt); order != 0 {
			return order
		}
		return strings.Compare(a.Value, b.Value)
	})
	return slices.Compact(options), errors.Join(summaryErr, recordingErr)
}

func (s *Service) recordingOptions(
	ctx context.Context, principal auth.Principal, field string, f *profilingstore.Filter,
) ([]DashboardOption, error) {
	var options []DashboardOption
	if principal.ID == "" && !principal.IsAdmin {
		return nil, errors.New("missing recording owner")
	}
	err := s.recordings.source.SearchOnCPU(ctx, f, func(batch []profilingstore.RecordingInfo) error {
		ids := make([]string, 0, len(batch))
		publications := make(map[string]*profilingstore.RecordingInfo, len(batch))
		for i := range batch {
			ids = append(ids, batch[i].TaskID)
			publications[batch[i].TaskID] = &batch[i]
		}
		page, err := s.jobs.ListPage(ctx, &job.Query{
			IDs: ids, UserID: principal.ID, IsAdmin: principal.IsAdmin, Kinds: []job.Kind{job.KindProfiling}, ContainerID: f.ContainerID, Limit: len(ids),
		})
		if err != nil {
			return err
		}
		for _, j := range page.Items {
			if j.Spec.Profiling == nil || j.Spec.Profiling.ResultKind != profiling.ResultRecording || (f.Scope != "" && f.Scope != j.Scope) {
				continue
			}
			p := publications[j.ID]
			var option DashboardOption
			switch field {
			case "region":
				option.Value = p.Region
			case "hostname":
				option.Value = p.Hostname
			case "container_id":
				option.Value = j.ContainerID
			case "profile_type":
				option.Value = profilequery.OnCPURecordingView
			case "id":
				option.Value = j.ID
				option.StartedAt = time.Unix(0, p.TimeRange.StartUnixNS).UTC()
			}
			if option.Value != "" {
				options = append(options, option)
			}
		}
		return nil
	})
	// A page may have been delivered before the search reported a failure.
	if err != nil {
		return nil, err
	}
	return options, nil
}
