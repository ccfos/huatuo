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

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ccfos/huatuo/cmd/huatuo-bamai/config"
	"github.com/ccfos/huatuo/core/autotracing"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/httpserver"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/nodeagent/operation"
	nodeprofiling "github.com/ccfos/huatuo/internal/nodeagent/profiling"
	nodetracing "github.com/ccfos/huatuo/internal/nodeagent/tracing"
	"github.com/ccfos/huatuo/internal/pidfile"
	"github.com/ccfos/huatuo/internal/version"
	"github.com/ccfos/huatuo/pkg/observation"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"

	"github.com/prometheus/client_golang/prometheus"

	_ "github.com/ccfos/huatuo/core/events"
	_ "github.com/ccfos/huatuo/core/metrics"
)

const (
	appName  = "huatuo-bamai"
	appUsage = "Node agent for Linux kernel observability"

	defaultShutdownTimeout = 60 * time.Second
)

var (
	// AppGitCommit is the source revision the binary was built from, set by Makefile.
	AppGitCommit string
	// AppBuildTime is the build timestamp, set by Makefile.
	AppBuildTime string
	// AppVersion is the release version read from the VERSION file, set by Makefile.
	AppVersion string
)

func main() {
	app := buildCommand(version.Seed{
		Name:      appName,
		Version:   AppVersion,
		GitCommit: AppGitCommit,
		BuildTime: AppBuildTime,
	})

	if err := app.Run(os.Args); err != nil {
		log.Errorf("app run: %v", err)
		os.Exit(1)
	}
}

func mainAction(opts *Options) error {
	daemon, err := NewDaemon(opts)
	if err != nil {
		return err
	}

	return daemon.Run(context.Background())
}

// Daemon owns handles that earlier setup steps write and later ones read
// (e.g. cgr produced by setupCgroup, consumed by applyCgroupCPUQuota).
type Daemon struct {
	metadata observation.Metadata
	opts     *Options

	cgr                 cgroups.Cgroup
	metrics             *prometheus.Registry
	operationManager    *operation.Manager
	profilingService    *nodeprofiling.Service
	tracingService      *nodetracing.Service
	tracingStore        *tracingstore.Store
	hasProfilingStorage bool
	apiServer           *httpserver.Server
}

func NewDaemon(opts *Options) (*Daemon, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("initialize observation metadata: read hostname: %w", err)
	}

	return &Daemon{
		opts: opts,
		metadata: observation.Metadata{
			Region:   opts.Region,
			Hostname: hostname,
		},
	}, nil
}

// Run brings the daemon up by calling each module's setup function in
// order, recording its cleanup on a stack, then blocks until a termination
// signal arrives and runs the stack in reverse. A setup failure tears
// down whatever already came up before returning the original error.
func (d *Daemon) Run(ctx context.Context) error {
	d.hasProfilingStorage = !d.opts.DisableStorage && config.Get().Storage.Elasticsearch.Enabled()
	// Metrics initializes the shared tracer registry before Toolstream starts.
	autotracing.RegisterDload(d.hasProfilingStorage)

	var cleanups []func(context.Context) error

	shutdown := func() error {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()

		var errs []error
		for i := len(cleanups) - 1; i >= 0; i-- {
			if err := shutdownCtx.Err(); err != nil {
				errs = append(errs, fmt.Errorf(
					"shutdown deadline reached with %d cleanup stages remaining: %w",
					i+1,
					err,
				))
				break
			}
			if err := cleanups[i](shutdownCtx); err != nil {
				errs = append(errs, err)
			}
		}

		return errors.Join(errs...)
	}

	run := func(name string, setup func(*Daemon) (func(context.Context) error, error)) error {
		cleanup, err := setup(d)
		if err != nil {
			_ = shutdown()
			return fmt.Errorf("%s: %w", name, err)
		}
		if cleanup != nil {
			cleanups = append(cleanups, cleanup)
		}

		return nil
	}

	steps := []struct {
		name  string
		setup func(*Daemon) (func(context.Context) error, error)
	}{
		{"pidfile", lockPidfile},
		{"cgroup", setupCgroup},
		{"bpf", setupBPF},
		{"storage", setupStorage},
		{"pod", setupPodManager},
		{"metrics", setupMetrics},
		{"toolstream", startToolstream},
		{"tracing", startTracing},
		{"operations", startOperations},
		{"handlers", startHandlers},
		{"cgroup-cpu-quota", applyCgroupCPUQuota},
	}
	for _, s := range steps {
		if err := run(s.name, s.setup); err != nil {
			return err
		}
	}

	log.Infof("huatuo-bamai started successfully")
	s, serveErr := d.waitForSignal(ctx)
	if serveErr == nil && s != nil {
		log.Infof("huatuo-bamai received signal %v, shutting down", s)
	}
	return errors.Join(serveErr, shutdown())
}

func (d *Daemon) waitForSignal(ctx context.Context) (os.Signal, error) {
	waitCh := make(chan os.Signal, 1)
	signal.Notify(waitCh, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGINT, syscall.SIGTERM)

	if d.opts.DryRun {
		time.Sleep(2 * time.Second)
		log.Infof("dry-run complete, sending SIGTERM to self")
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	}

	if d.apiServer == nil {
		select {
		case <-ctx.Done():
			return nil, nil
		case s := <-waitCh:
			return s, nil
		}
	}

	select {
	case <-ctx.Done():
		return nil, nil
	case s := <-waitCh:
		return s, nil
	case <-d.apiServer.Done():
		return nil, d.apiServer.Wait(context.WithoutCancel(ctx))
	}
}

func lockPidfile(_ *Daemon) (func(context.Context) error, error) {
	lk, err := pidfile.Lock(appName)
	if err != nil {
		return nil, fmt.Errorf("lock pid file: %w", err)
	}

	return func(context.Context) error {
		lk.Unlock()
		return nil
	}, nil
}
