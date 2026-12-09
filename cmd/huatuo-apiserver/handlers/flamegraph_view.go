// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package handlers

import (
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/ccfos/huatuo/internal/httpserver"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
)

const grafanaFlamegraphsPath = "/v1/profiling/flamegraph/autotracing-views"

func grafanaFlamegraphViews(traces *tracingstore.Store) httpserver.ErrHandlerContextFunc {
	return func(ctx *httpserver.Context) error {
		input := ctx.Request().URL.Query()
		from, fromErr := strconv.ParseInt(input.Get("from"), 10, 64)
		to, toErr := strconv.ParseInt(input.Get("to"), 10, 64)
		if fromErr != nil || toErr != nil || from > to || to == math.MaxInt64 {
			ctx.JSON(http.StatusBadRequest, map[string]string{"message": "from and to must be an ordered range of Unix milliseconds"})
			return nil
		}
		rows, err := profilequery.ListAutotracingViewURLs(ctx.Request().Context(), traces, &profilequery.AutotracingViewFilter{
			TracerName: input.Get("tracer_name"),
			Regions:    grafanaSelectedValues(input["var-region"]),
			Hostnames:  grafanaSelectedValues(input["var-hostname"]),
			Window: observation.TimeRange{
				Start: time.UnixMilli(from),
				End:   time.UnixMilli(to + 1),
			},
		})
		switch {
		case err == nil:
			ctx.JSON(http.StatusOK, map[string]any{"rows": rows})
		case errors.Is(err, profilequery.ErrInvalidQuery):
			ctx.JSON(http.StatusBadRequest, map[string]string{"message": err.Error()})
		default:
			ctx.JSON(http.StatusBadGateway, map[string]string{"message": "could not read autotracing flame graph documents"})
		}
		return nil
	}
}

func grafanaSelectedValues(values []string) []string {
	if slices.Contains(values, "*") || slices.Contains(values, "$__all") {
		return nil
	}
	return slices.DeleteFunc(values, func(value string) bool { return value == "" })
}
