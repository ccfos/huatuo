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
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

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

func TestDaemonHTTPDrain(t *testing.T) {
	for _, slow := range []bool{false, true} {
		name := "graceful"
		if slow {
			name = "timeout"
		}
		t.Run(name, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				select {
				case <-release:
					w.WriteHeader(http.StatusNoContent)
				case <-r.Context().Done():
				}
			}))
			defer srv.Close()
			defer srv.CloseClientConnections()
			done := make(chan error, 1)
			go func() {
				resp, err := srv.Client().Get(srv.URL)
				if err == nil {
					resp.Body.Close()
					if resp.StatusCode != http.StatusNoContent {
						err = errors.New("unexpected HTTP status")
					}
				}
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("request failed to enter handler: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not start")
			}
			var cleaned bool
			daemon := &Daemon{steps: []daemonStep{
				{name: "pidfile", setup: func(context.Context, *Daemon) (func(context.Context) error, error) {
					return func(ctx context.Context) error {
						cleaned = ctx.Err() == nil
						return nil
					}, nil
				}},
				{name: "http", setup: func(context.Context, *Daemon) (func(context.Context) error, error) {
					return func(ctx context.Context) error {
						if slow {
							return drainHTTP(ctx, srv.Config, 50*time.Millisecond)
						}
						srv.Config.RegisterOnShutdown(func() { close(release) })
						return drainHTTP(ctx, srv.Config, 3*time.Second)
					}, nil
				}},
			}}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err := daemon.Run(ctx)
			if !cleaned || (slow && !errors.Is(err, context.DeadlineExceeded)) || (!slow && err != nil) {
				t.Fatalf("cleaned = %v, shutdown error = %v", cleaned, err)
			}
			select {
			case err := <-done:
				if (err != nil) != slow {
					t.Fatalf("request error = %v, slow = %v", err, slow)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("client still waiting after shutdown")
			}
		})
	}
}
