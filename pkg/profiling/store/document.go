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

// Package store defines the persisted profiling result and its storage access.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"

	profilev1 "github.com/grafana/pyroscope/api/gen/proto/go/google/v1"
)

// Document is one persisted profiling aggregation window.
type Document struct {
	types.Document

	ProfileData *ProfileData `json:"profile_data,omitempty"`
}

// Metrics contains diagnostics captured for one aggregation window.
type Metrics struct {
	DroppedSamples map[string]uint64 `json:"dropped_samples,omitempty"`
}

// ProfileTypes lists the views indexed for one stored pprof. Single-metric
// documents retain their original JSON string and Elasticsearch field.
type ProfileTypes []string

// HasCPUTime reports whether the profile exposes the OnCPU time metric.
func (ids ProfileTypes) HasCPUTime() bool {
	return slices.Contains(ids, profiling.ProfileTypeID(profiling.ProfileNameCPU, profiling.CPUTime))
}

func (ids ProfileTypes) fieldValue() any {
	if len(ids) == 1 {
		return ids[0]
	}
	return []string(ids)
}

func (ids ProfileTypes) MarshalJSON() ([]byte, error) {
	return json.Marshal(ids.fieldValue())
}

func (ids *ProfileTypes) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var id string
		if err := json.Unmarshal(data, &id); err != nil {
			return err
		}
		*ids = ProfileTypes{id}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(ids))
}

// ProfileData contains one Pyroscope-compatible profile and its diagnostics.
type ProfileData struct {
	FirstMS      int64              `json:"first_ms,omitempty"`
	LastMS       int64              `json:"last_ms,omitempty"`
	ProfileTypes ProfileTypes       `json:"profile_type"`
	Profile      *profilev1.Profile `json:"profile"`
	Metrics      *Metrics           `json:"metrics,omitempty"`
}

func (d *Document) validate() error {
	if d == nil {
		return errors.New("profiling document is required")
	}
	if d.TracerRunType != types.TracerRunTypeProfiling {
		return fmt.Errorf("profiling document requires tracer_type %q, got %q", types.TracerRunTypeProfiling, d.TracerRunType)
	}
	if err := d.Document.Validate(); err != nil {
		return err
	}
	if d.ProfileData == nil {
		return errors.New("profiling document profile data is required")
	}
	if len(d.ProfileData.ProfileTypes) == 0 || d.ProfileData.ProfileTypes[0] == "" {
		return errors.New("profiling document profile type is required")
	}
	if d.ProfileData.Profile == nil {
		return errors.New("profiling document profile is required")
	}
	return nil
}

// Windows can contain out-of-order hits. Index actual extrema, not drain times.
// JVM and Python profiles share the CPU type but only have upload time.
func (p *ProfileData) setSampleBounds(uploadMS int64) error {
	p.FirstMS, p.LastMS = 0, 0
	timed := 0
	for _, sample := range p.Profile.Sample {
		if sample == nil {
			return errors.New("nil CPU sample")
		}
		found := false
		for _, label := range sample.Label {
			if label == nil || label.Key < 0 || label.Key >= int64(len(p.Profile.StringTable)) {
				return errors.New("invalid CPU sample label")
			}
			if p.Profile.StringTable[label.Key] != types.ProfileLabelTimestampMS {
				continue
			}
			if found || label.Num <= 0 || label.Str != 0 {
				return errors.New("invalid CPU sample timestamp")
			}
			found = true
			if timed == 0 || label.Num < p.FirstMS {
				p.FirstMS = label.Num
			}
			p.LastMS = max(p.LastMS, label.Num)
			timed++
		}
	}
	if timed == 0 {
		p.FirstMS, p.LastMS = uploadMS, uploadMS
	} else if timed != len(p.Profile.Sample) {
		return errors.New("incomplete CPU sample timestamps")
	}
	return nil
}
