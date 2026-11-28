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

package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
)

// Queries is shared by MCP, API consumers, and in-process agents.
// Its constructor owns the configured read backends and Close waits for calls.
type Queries struct {
	profileViewBaseURL string
	config             MCPConfig
	storage            *StorageRouter
	esBackends         map[*mcpstorage.ElasticsearchConfig]*mcpstorage.ElasticsearchBackend
	promBackends       map[*mcpstorage.PrometheusConfig]*mcpstorage.PrometheusBackend
	cursors            *PageCursorCodec
	changePolicy       metricChangePolicy
	shutdown           context.Context
	cancel             context.CancelFunc
	mu                 sync.Mutex
	isClosed           bool
	tasks              sync.WaitGroup
}

func NewQueries(
	ctx context.Context,
	config *MCPConfig,
	client *http.Client,
	profileViewBaseURL string,
) (_ *Queries, returnedErr error) {
	if config == nil {
		return nil, invalid("MCP config is required")
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	policy := defaultMetricChangePolicy()
	if err := policy.validate(); err != nil {
		return nil, err
	}
	router, err := NewStorageRouter(config.Storage)
	if err != nil {
		return nil, err
	}
	cursors, err := NewPageCursorCodec(config.Storage)
	if err != nil {
		return nil, err
	}
	shutdown, cancel := context.WithCancel(ctx)
	s := &Queries{
		profileViewBaseURL: profileViewBaseURL,
		config:             *config,
		changePolicy:       policy,
		storage:            router,
		esBackends:         make(map[*mcpstorage.ElasticsearchConfig]*mcpstorage.ElasticsearchBackend),
		promBackends:       make(map[*mcpstorage.PrometheusConfig]*mcpstorage.PrometheusBackend),
		cursors:            cursors,
		shutdown:           shutdown,
		cancel:             cancel,
	}
	defer func() {
		if returnedErr != nil {
			returnedErr = errors.Join(returnedErr, s.Close(context.WithoutCancel(ctx)))
		}
	}()
	for _, rule := range router.rules[StorageKindPrometheus] {
		backend, err := mcpstorage.NewPrometheusBackend(*rule.prometheus, client)
		if err != nil {
			return nil, fmt.Errorf("initialize Prometheus query backend: %w", err)
		}
		s.promBackends[rule.prometheus] = backend
	}
	for _, rule := range router.rules[StorageKindElasticsearch] {
		backend, err := mcpstorage.NewElasticsearchBackend(ctx, rule.elasticsearch)
		if err != nil {
			return nil, fmt.Errorf("initialize Elasticsearch query backend: %w", err)
		}
		s.esBackends[rule.elasticsearch] = backend
	}
	return s, nil
}

func (s *Queries) begin(ctx context.Context) (context.Context, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(s.config.ToolTimeout))
	s.mu.Lock()
	if s.isClosed || s.shutdown.Err() != nil {
		s.mu.Unlock()
		cancel()
		return nil, nil, &QueryError{
			Reason:  QueryReasonCanceled,
			Message: "query service is shutting down",
		}
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		cancel()
		return nil, nil, err
	}
	s.tasks.Add(1)
	s.mu.Unlock()
	stop := context.AfterFunc(s.shutdown, cancel)
	return ctx, func() {
		stop()
		cancel()
		s.tasks.Done()
	}, nil
}

func (s *Queries) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.isClosed {
		s.mu.Unlock()
		return nil
	}
	s.isClosed = true
	s.cancel()
	s.mu.Unlock()
	s.tasks.Wait()
	var errs []error
	for _, backend := range s.esBackends {
		if err := backend.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
