// Copyright 2025, 2026 The HuaTuo Authors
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
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/ccfos/huatuo/internal/agent/mcp"

	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/trace"
	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/job"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/version"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"

	httpGin "github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

// ServerOptions groups the dependencies required to start the API server.
type ServerOptions struct {
	Queries             *mcp.Queries
	QueryTimeout        time.Duration
	Addr                string
	PromReg             *prometheus.Registry
	JobManager          *job.Manager
	ProfileStorage      *profilingstore.Store
	RecordingStorage    *profilingstore.RecordingStore
	TracingStorage      *tracingstore.Store
	ProfileQueryService *profilequery.ProfileQueryService
	ProfilingConfig     profiling.Config
	AuthUsers           []httpserver.UserConfig
	EnablePProf         bool
	VersionInfo         *version.Info
	RequestRateLimit    *httpserver.RequestRateLimitConfig
}

// Start starts the API service with generated business routes.
func Start(opts *ServerOptions) (*httpserver.Server, error) {
	if opts == nil {
		return nil, errors.New("start API server: options are required")
	}
	if opts.JobManager == nil {
		return nil, errors.New("start API server: Job Manager is required")
	}
	if len(opts.AuthUsers) == 0 {
		return nil, errors.New("start API server: at least one auth user is required")
	}

	profilingService, err := profiling.NewService(
		opts.JobManager,
		opts.ProfileStorage,
		opts.RecordingStorage,
		opts.ProfilingConfig,
	)
	if err != nil {
		return nil, err
	}
	tracingService, err := trace.NewService(opts.JobManager)
	if err != nil {
		return nil, err
	}
	apiHandler, err := NewAPIHandler(
		profilingService,
		tracingService,
		opts.ProfileQueryService,
	)
	if err != nil {
		return nil, err
	}

	writeTimeout := time.Duration(math.MaxInt64)
	if opts.QueryTimeout <= time.Duration(math.MaxInt64)-5*time.Second {
		writeTimeout = max(60*time.Second, opts.QueryTimeout+5*time.Second)
	}
	httpServer := httpserver.NewServer(&httpserver.Config{
		EnablePProf:      opts.EnablePProf,
		WriteTimeout:     writeTimeout,
		RequestRateLimit: opts.RequestRateLimit,
		AuthUsers:        opts.AuthUsers,
		PublicPaths:      []string{"/openapi.json", "/readyz"},
		AdminPaths: []string{
			"/v1/profiling/flamegraph/**",
		},
		PromReg:           opts.PromReg,
		VersionInfo:       opts.VersionInfo,
		ErrorStatusMapper: serverapi.HTTPStatusForErrorCode,
	})

	errorHandlers := httpServer.StrictErrorHandlers()
	strictHandler := serverapi.NewStrictHandlerWithOptions(
		apiHandler,
		nil,
		serverapi.StrictGinServerOptions{
			RequestErrorHandlerFunc:  errorHandlers.RequestError,
			HandlerErrorFunc:         errorHandlers.HandlerError,
			ResponseErrorHandlerFunc: errorHandlers.ResponseError,
		},
	)
	if err := httpServer.RegisterOpenAPIHandlers(
		serverapi.OpenAPIJSON(),
		func(router httpGin.IRouter) {
			serverapi.RegisterHandlers(router, strictHandler)
		},
	); err != nil {
		return nil, fmt.Errorf("register Server API handlers: %w", err)
	}

	if opts.Queries != nil {
		registerMCPHandler(httpServer, mcp.NewHandler(opts.Queries))
		metrics := mcp.NewGrafanaMetricsHandler(opts.Queries)
		httpServer.MustRegisterRoutes("", []httpserver.Route{{
			Method: http.MethodPost,
			Path:   mcp.GrafanaMetricsPath,
			Handler: func(ctx *httpserver.Context) error {
				metrics.ServeHTTP(ctx.Writer(), ctx.Request())
				return nil
			},
		}})
	}
	httpServer.MustRegisterRoutes("", []httpserver.Route{{
		Method: http.MethodGet, Path: "/v1/profiling/recordings/labels", Handler: apiHandler.recordingLabels,
	}})
	if opts.ProfileStorage != nil {
		httpServer.MustRegisterRoutes("", []httpserver.Route{{Method: http.MethodGet, Path: "/v1/grafana/profiling/options", Handler: apiHandler.profileOptions}})
	}
	if opts.TracingStorage != nil && opts.ProfileStorage != nil {
		httpServer.MustRegisterRoutes("", []httpserver.Route{{
			Method:  http.MethodGet,
			Path:    grafanaFlamegraphsPath,
			Handler: grafanaFlamegraphViews(opts.TracingStorage),
		}})
	}

	if err := httpServer.Start(opts.Addr); err != nil {
		return nil, err
	}
	return httpServer, nil
}

func registerMCPHandler(server *httpserver.Server, handler http.Handler) {
	server.MustRegisterRoutes("", []httpserver.Route{{
		Method: httpserver.MethodAny,
		Path:   "/v1/mcp",
		Handler: func(ctx *httpserver.Context) error {
			handler.ServeHTTP(ctx.Writer(), ctx.Request())
			return nil
		},
	}})
}
