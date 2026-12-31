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
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	serverapi "github.com/ccfos/huatuo/apis/v1/server"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/config"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/profiling"
	"github.com/ccfos/huatuo/cmd/huatuo-apiserver/handlers/tracing"
	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/version"
)

func TestDaemonRunCleansUpInReverseOrder(t *testing.T) {
	var calls []string
	daemon := &Daemon{
		steps: []daemonStep{
			newTestStep("first", &calls),
			newTestStep("second", &calls),
			newTestStep("third", &calls),
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := daemon.Run(ctx); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	want := []string{
		"setup first",
		"setup second",
		"setup third",
		"cleanup third",
		"cleanup second",
		"cleanup first",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func TestDaemonRunRollsBackInitializedSteps(t *testing.T) {
	var calls []string
	daemon := &Daemon{
		steps: []daemonStep{
			newTestStep("first", &calls),
			newTestStep("second", &calls),
			{
				name: "failed",
				setup: func(context.Context, *Daemon) (func(context.Context) error, error) {
					calls = append(calls, "setup failed")
					return nil, errors.New("setup failed")
				},
			},
		},
	}

	err := daemon.Run(t.Context())
	if err == nil || err.Error() != "failed: setup failed" {
		t.Fatalf("Run error = %v, want %q", err, "failed: setup failed")
	}

	want := []string{
		"setup first",
		"setup second",
		"setup failed",
		"cleanup second",
		"cleanup first",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func TestSetupMetricsObservesAgentRequests(t *testing.T) {
	daemon := &Daemon{
		opts: &Options{
			VersionInfo: version.Resolve(version.Seed{
				Name:    "huatuo-apiserver",
				Version: "1.2.3",
			}),
		},
	}
	if _, err := setupMetrics(t.Context(), daemon); err != nil {
		t.Fatalf("setupMetrics() error = %v", err)
	}
	daemon.agentObserver("start", time.Second, nil)

	families, err := daemon.metrics.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	want := map[string]bool{
		"huatuo_apiserver_agent_requests_total":           false,
		"huatuo_apiserver_agent_request_duration_seconds": false,
	}
	for _, family := range families {
		if _, ok := want[family.GetName()]; ok {
			want[family.GetName()] = true
		}
	}

	for name, found := range want {
		if !found {
			t.Errorf("metric %q was not gathered", name)
		}
	}
}

func TestSetupMetricsBuildInfo(t *testing.T) {
	daemon := &Daemon{
		opts: &Options{
			VersionInfo: version.Resolve(version.Seed{
				Name:    "huatuo-apiserver",
				Version: "1.2.3",
			}),
		},
	}
	if _, err := setupMetrics(t.Context(), daemon); err != nil {
		t.Fatalf("setupMetrics() error = %v", err)
	}

	families, err := daemon.metrics.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}

	for _, family := range families {
		if family.GetName() != "huatuo_apiserver_build_info" {
			continue
		}

		if len(family.Metric) != 1 || family.Metric[0].GetGauge().GetValue() != 1 {
			t.Fatalf("expected one build-info gauge fixed at 1, got %v", family)
		}

		labels := make(map[string]string)
		for _, label := range family.Metric[0].Label {
			labels[label.GetName()] = label.GetValue()
		}

		for name, value := range daemon.opts.VersionInfo.Labels() {
			if labels[name] != value {
				t.Errorf("build-info label %s = %q, want %q", name, labels[name], value)
			}
		}

		return
	}

	t.Fatal("huatuo_apiserver_build_info was not gathered")
}

func newTestStep(name string, calls *[]string) daemonStep {
	return daemonStep{
		name: name,
		setup: func(context.Context, *Daemon) (func(context.Context) error, error) {
			*calls = append(*calls, "setup "+name)
			return func(context.Context) error {
				*calls = append(*calls, "cleanup "+name)
				return nil
			}, nil
		},
	}
}

func TestDaemonDrainsProfilingBeforeClosingJobStore(t *testing.T) {
	for _, forced := range []bool{false, true} {
		name := "graceful"
		if forced {
			name = "forced"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "apiserver.conf")
			if err := os.WriteFile(path, []byte(`[Agent.Auth]
BearerToken = "integration-node"
[[Auth.Users]]
ID = "admin"
BearerToken = "integration-admin"
Admin = true
`), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Jobs.StoreDSN = filepath.Join(dir, "jobs.db")
			d := NewDaemon(&Options{Config: cfg})
			d.metrics = prometheus.NewRegistry()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			queryResult := make(chan error, 1)
			clientDone := make(chan error, 1)
			start := func(_ context.Context, d *Daemon) (func(context.Context) error, error) {
				service, err := profiling.NewService(d.jobManager, nil, cfg.ProfilingConfig())
				if err != nil {
					return nil, err
				}
				traces, err := tracing.NewService(d.jobManager, nil, cfg.Tracing)
				if err != nil {
					return nil, err
				}
				api, err := handlers.NewAPIHandler(service, traces, nil)
				if err != nil {
					return nil, err
				}
				srv := httpserver.NewServer(&httpserver.Config{AuthUsers: authUsers(cfg.Auth.Users), PromReg: d.metrics})
				// Pause after authentication and request binding, just before the real
				// list handler queries the job manager. No storage calls are mocked.
				pause := func(next serverapi.StrictHandlerFunc, operation string) serverapi.StrictHandlerFunc {
					if operation != "ListProfilingJobs" {
						return next
					}
					return func(c *gin.Context, request any) (any, error) {
						cancel()
						<-srv.Done()
						if forced {
							<-c.Request.Context().Done()
							// A final store access must work even after the connection is gone.
							c.Request = c.Request.WithContext(context.WithoutCancel(c.Request.Context()))
						}
						result, err := next(c, request)
						queryResult <- err
						return result, err
					}
				}
				strict := serverapi.NewStrictHandler(api, []serverapi.StrictMiddlewareFunc{pause})
				if err := srv.RegisterOpenAPIHandlers(serverapi.OpenAPIJSON(), func(router gin.IRouter) {
					serverapi.RegisterHandlers(router, strict)
				}); err != nil {
					return nil, err
				}
				if err := srv.Start("127.0.0.1:0"); err != nil {
					return nil, err
				}
				addr := srv.Addr()
				d.apiServer = srv
				go func() {
					defer cancel()
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/v1/profiling", nil)
					if err != nil {
						clientDone <- err
						return
					}
					req.Header.Set("Authorization", "Bearer integration-admin")
					resp, err := http.DefaultClient.Do(req)
					if err == nil {
						err = resp.Body.Close()
						if resp.StatusCode != http.StatusOK {
							err = fmt.Errorf("profiling list status = %d", resp.StatusCode)
						}
					}
					clientDone <- err
				}()
				return func(ctx context.Context) error {
					return drainHTTP(ctx, srv, defaultShutdownTimeout-time.Second)
				}, nil
			}
			d.steps = []daemonStep{{name: "jobs", setup: setupJobManagers}, {name: "http", setup: start}}
			err = d.Run(ctx)
			if forced {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("forced drain = %v, want deadline exceeded", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if err := <-clientDone; (err != nil) != forced {
				t.Fatalf("client error = %v, forced = %t", err, forced)
			}
			select {
			case err := <-queryResult:
				if err != nil {
					t.Fatalf("profiling list while draining: %v", err)
				}
			default:
				t.Fatal("daemon returned before profiling finished")
			}
			if err := d.jobManager.Ready(t.Context()); err == nil {
				t.Fatal("job store still open after daemon shutdown")
			}
		})
	}
}
