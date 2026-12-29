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

package storage

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	_ "github.com/ccfos/huatuo/internal/storage/elasticsearch"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
)

type ElasticsearchBackend struct {
	regionPattern *regexp.Regexp
	tracing       *tracingstore.Store
	profiles      *profilingstore.Store
}

func NewElasticsearchBackend(ctx context.Context, config *ElasticsearchConfig) (*ElasticsearchBackend, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	tracing, err := tracingstore.NewFromConfig(ctx, tracingstore.Config{
		Elasticsearch: &tracingstore.ElasticsearchConfig{
			Addresses: []string{config.Address},
			Index:     config.Index,
			Username:  config.Username,
			Password:  config.Password,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create tracing query store: %w", err)
	}
	profiles, err := profilingstore.NewFromConfig(ctx, &profilingstore.Config{
		Addresses: []string{config.Address},
		Index:     config.Index,
		Username:  config.Username,
		Password:  config.Password,
	})
	if err != nil {
		return nil, errors.Join(err, tracing.Close(context.WithoutCancel(ctx)))
	}
	return &ElasticsearchBackend{
		regionPattern: regexp.MustCompile("^(?:" + config.RegionPattern + ")$"),
		tracing:       tracing,
		profiles:      profiles,
	}, nil
}

func (b *ElasticsearchBackend) MatchesRegion(region string) bool {
	return region != "" && b.regionPattern.MatchString(region)
}

func (b *ElasticsearchBackend) TracingStore(region string) (*tracingstore.Store, error) {
	if !b.MatchesRegion(region) {
		return nil, fmt.Errorf("Elasticsearch source does not match the concrete region")
	}
	return b.tracing, nil
}

func (b *ElasticsearchBackend) ProfilingStore(region string) (*profilingstore.Store, error) {
	if !b.MatchesRegion(region) {
		return nil, fmt.Errorf("Elasticsearch source does not match the concrete region")
	}
	return b.profiles, nil
}

func (b *ElasticsearchBackend) Close(ctx context.Context) error {
	return errors.Join(b.tracing.Close(ctx), b.profiles.Close(ctx))
}
