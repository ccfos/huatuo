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

// Package ioprofile represents one bounded file IO capture. Its three measured
// values travel together, independently of the scalar CPU/memory pipeline.
package ioprofile

import (
	"time"

	"github.com/ccfos/huatuo/internal/profiling/window"
	"github.com/ccfos/huatuo/pkg/profiling"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	DirectionRead  = "read"
	DirectionWrite = "write"
	ScopeHost      = "host"
	ScopeContainer = "container"
	ScopeOther     = "other"
	ProfileType    = profiling.ProfileTypeFilesystemIO

	DefaultStackEvery    = uint64(100)
	DefaultStackInterval = time.Millisecond
)

// Stats contains measured totals, never sampling-scaled estimates.
type Stats struct {
	Bytes      int64
	Count      int64
	DurationNS int64
}

func (s Stats) MeanDurationNS() float64 {
	if s.Count == 0 {
		return 0
	}

	return float64(s.DurationNS) / float64(s.Count)
}

func (s Stats) MeanSizeBytes() float64 {
	if s.Count == 0 {
		return 0
	}

	return float64(s.Bytes) / float64(s.Count)
}

func (s *Stats) add(other Stats) error {
	bytes, err := window.AddValues(s.Bytes, other.Bytes)
	if err != nil {
		return err
	}
	count, err := window.AddValues(s.Count, other.Count)
	if err != nil {
		return err
	}
	duration, err := window.AddValues(s.DurationNS, other.DurationNS)
	if err != nil {
		return err
	}

	s.Bytes, s.Count, s.DurationNS = bytes, count, duration

	return nil
}

// Node totals include descendants.
type Node struct {
	Frame    types.ProfileFrame
	Stats    Stats
	Children []*Node
}

// Group owns one direction's byte-width tree.
type Group struct {
	Root             *Node
	FailedOperations int64
}

// Profile holds the host trees used by standalone SVG export.
type Profile struct {
	Groups          map[string]*Group
	NumericComplete bool
}
