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

package handlers

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/log"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/observation"
	"github.com/ccfos/huatuo/pkg/profiling"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
)

type profileOption struct {
	Text  string `json:"text"`
	Value string `json:"value"`
}

func (h *APIHandler) profileOptions(c *httpserver.Context) error {
	q := c.Request().URL.Query()
	from, e1 := strconv.ParseInt(q.Get("from"), 10, 64)
	to, e2 := strconv.ParseInt(q.Get("to"), 10, 64)
	field := q.Get("field")
	scope := observation.Scope(q.Get("scope"))
	if e1 != nil || e2 != nil || from < 0 || from >= to || to > math.MaxInt64/int64(time.Millisecond) ||
		!slices.Contains([]string{"region", "hostname", "container_id", "profile_type", "id"}, field) ||
		(scope != "" && scope != observation.ScopeTypeHost && scope != observation.ScopeTypeContainer) {
		c.JSON(http.StatusBadRequest, map[string]string{"message": "invalid profile field, scope, type or time range"})
		return nil
	}
	f := &profilingstore.Filter{
		StartTime: time.UnixMilli(from), EndTime: time.UnixMilli(to), Region: q.Get("region"), Hostname: q.Get("hostname"),
		Scope: scope, ContainerID: q.Get("container_id"), ProfileType: q.Get("type"), Limit: profilingstore.MaxValuesSize,
	}
	if f.ContainerID == "*" {
		f.ContainerID = ""
	}
	// Grafana refreshes dependent variables even when a parent is empty.
	// Missing matches must not turn into an unfiltered cluster query.
	if (field == "id" && f.ProfileType == "") || (field == "container_id" && scope == observation.ScopeTypeHost) ||
		(q.Has("region") && f.Region == "") || (q.Has("hostname") && f.Hostname == "") {
		c.JSON(http.StatusOK, []profileOption{})
		return nil
	}
	ctx, principal := jobRequestContext(c.Request().Context())
	options, err := h.profiling.DashboardOptions(ctx, principal, field, f)
	// A healthy source remains discoverable during an outage of the other.
	if err != nil {
		log.WithError(err).Warn("list profiling options")
		if len(options) == 0 {
			c.JSON(http.StatusBadGateway, map[string]string{"message": "cannot list profiling options"})
			return nil
		}
	}
	rows := make([]profileOption, 0, len(options))
	for _, option := range options {
		value := option.Value
		text := value
		if !option.StartedAt.IsZero() {
			text = option.StartedAt.Format("2006-01-02 15:04:05Z") + " · " + value
		}
		if field == "profile_type" {
			switch value {
			case profiling.ProfileTypeCpuSample:
				text = "OnCPU · Summary"
			case profiling.ProfileTypeOffCpuSample:
				text = "OffCPU · Summary"
			case profilequery.OnCPURecordingView:
				text = "OnCPU · Recording"
			}
		}
		rows = append(rows, profileOption{Text: text, Value: value})
	}
	if field == "profile_type" {
		slices.SortFunc(rows, func(a, b profileOption) int { return strings.Compare(a.Text, b.Text) })
	}
	c.JSON(http.StatusOK, rows)
	return nil
}
