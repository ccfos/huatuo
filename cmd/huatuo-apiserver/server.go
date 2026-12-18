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
	"github.com/ccfos/huatuo/internal/httpserver"
)

func startHandlers(_ context.Context, d *Daemon) (func(context.Context) error, error) {
	runningServer, err := handlers.Start(&handlers.ServerOptions{
		Addr:                d.opts.Config.APIServer.ListenAddress,
		Queries:             d.queries,
		QueryTimeout:        time.Duration(d.opts.Config.MCP.ToolTimeout),
		PromReg:             d.metrics,
		JobManager:          d.jobManager,
		ProfileStorage:      d.profileStorage,
		TracingStorage:      d.tracingStorage,
		ProfileQueryService: d.profileQueryService,
		ProfilingConfig: profiling.Config{
			DashboardBaseURL: d.opts.Config.Grafana.DashboardBaseURL,
		},
		AuthUsers:   authUsers(d.opts.Config.Auth.Users),
		EnablePProf: d.opts.EnablePProf,
		VersionInfo: &d.opts.VersionInfo,
		RequestRateLimit: &httpserver.RequestRateLimitConfig{
			RequestsPerSecond: d.opts.Config.APIServer.RequestRateLimit.RequestsPerSecond,
			Burst:             d.opts.Config.APIServer.RequestRateLimit.Burst,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("start api server: %w", err)
	}

	d.apiServer = runningServer

	// Leave time for jobs, storage and the PID file in the shared shutdown budget.
	return func(ctx context.Context) error {
		return drainHTTP(ctx, runningServer, 5*time.Second)
	}, nil
}

func drainHTTP(ctx context.Context, srv interface {
	Shutdown(ctx context.Context) error
	Close() error
}, timeout time.Duration) error {
	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := srv.Shutdown(drainCtx); err != nil {
		return errors.Join(fmt.Errorf("drain HTTP requests: %w", err), srv.Close())
	}
	return nil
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
