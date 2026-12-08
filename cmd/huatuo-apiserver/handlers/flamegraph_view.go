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
	"net/http"

	"github.com/ccfos/huatuo/internal/httpserver"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/storage/driver"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
)

const grafanaFlamegraphPath = "/v1/profiling/flamegraph/autotracing-view"

func grafanaFlamegraphView(traces *tracingstore.Store, profiles *profilingstore.Store) httpserver.ErrHandlerContextFunc {
	return func(ctx *httpserver.Context) error {
		input := ctx.Request().URL.Query()
		kind, region, id := input.Get("kind"), input.Get("region"), input.Get("id")
		if (kind != "autotracing" && kind != "irq") || region == "" || id == "" {
			ctx.JSON(http.StatusBadRequest, map[string]string{"message": "flame graph requires kind (autotracing or irq), region and document id"})
			return nil
		}
		viewURL, err := profilequery.ResolveAutotracingViewURL(ctx.Request().Context(), traces, profiles, kind, region, id)
		if err != nil && !errors.Is(err, driver.ErrNotFound) && !errors.Is(err, profilequery.ErrInvalidQuery) {
			ctx.JSON(http.StatusBadGateway, map[string]string{"message": "could not read flame graph document"})
			return nil
		}
		ctx.JSON(http.StatusOK, map[string]any{
			"rows": []map[string]string{{"view_url": viewURL}},
		})
		return nil
	}
}
