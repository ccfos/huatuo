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

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/config"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/tracing"
	"github.com/ccfos/huatuo/internal/httpserver"
)

func startHandlers(_ context.Context, d *Daemon) (func(context.Context) error, error) {
	cfg := d.opts.Config
	profilingService, err := profiling.NewService(d.jobManager, d.profileStorage, cfg.ProfilingConfig())
	if err != nil {
		return nil, err
	}

	tracingService, err := tracing.NewService(d.jobManager, d.tracingStorage, cfg.Tracing)
	if err != nil {
		return nil, err
	}

	runningServer, err := handlers.Start(&handlers.ServerOptions{
		Addr:                cfg.APIServer.ListenAddress,
		Queries:             d.queries,
		QueryTimeout:        time.Duration(cfg.MCP.ToolTimeout),
		PromReg:             d.metrics,
		ProfilingService:    profilingService,
		TracingService:      tracingService,
		ProfileStorage:      d.profileStorage,
		TracingStorage:      d.tracingStorage,
		ProfileQueryService: d.profileQueryService,
		AuthUsers:           authUsers(cfg.Auth.Users),
		EnablePProf:         d.opts.EnablePProf,
		VersionInfo:         &d.opts.VersionInfo,
		RequestRateLimit: &httpserver.RequestRateLimitConfig{
			RequestsPerSecond: cfg.APIServer.RequestRateLimit.RequestsPerSecond,
			Burst:             cfg.APIServer.RequestRateLimit.Burst,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("start api server: %w", err)
	}

	d.apiServer = runningServer

	return func(ctx context.Context) error {
		// The default 30s query timeout fits inside the 60s shutdown budget.
		// Reserve its final five seconds for cancellation, jobs and PID cleanup.
		return drainHTTP(ctx, runningServer, 5*time.Second)
	}, nil
}

func drainHTTP(ctx context.Context, srv *httpserver.Server, cleanupReserve time.Duration) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return srv.Shutdown(ctx)
	}
	drainCtx, cancel := context.WithDeadline(ctx, deadline.Add(-cleanupReserve))
	defer cancel()
	err := srv.Shutdown(drainCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// When the outer deadline expires Daemon.Run skips remaining cleanup.
	return errors.Join(err, srv.CloseAndWait(ctx))
}

func authUsers(users []config.UserConfig) []httpserver.UserConfig {
	result := make([]httpserver.UserConfig, 0, len(users))
	for _, user := range users {
		result = append(result, httpserver.UserConfig{
			ID:          user.ID,
			BearerToken: user.BearerToken,
			Permissions: user.Permissions,
			IsAdmin:     user.Admin,
		})
	}
	return result
}
