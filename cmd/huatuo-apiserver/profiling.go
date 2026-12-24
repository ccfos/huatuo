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
	"strings"

	"github.com/ccfos/huatuo/internal/log"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/strutil"
	profilingstore "github.com/ccfos/huatuo/pkg/profiling/store"
	tracingstore "github.com/ccfos/huatuo/pkg/tracing/store"
)

func setupProfileQueryService(ctx context.Context, d *Daemon) (func(context.Context) error, error) {
	if !d.opts.Config.Elasticsearch.Enabled() {
		log.Info("profile storage disabled")
		return nil, nil
	}

	elasticsearch := d.opts.Config.Elasticsearch
	addresses := strutil.SplitCommaList(elasticsearch.Address)
	cfg := profilingstore.Config{
		Addresses: addresses,
		Username:  elasticsearch.Username,
		Password:  elasticsearch.Password,
		Index:     elasticsearch.Index,
	}
	profileStorage, err := profilingstore.NewFromConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("initialize profile storage: %w", err)
	}
	profileQueryService, err := profilequery.NewProfileQueryService(profileStorage)
	if err != nil {
		_ = profileStorage.Close(ctx)
		return nil, err
	}
	tracingStorage, err := tracingstore.NewFromConfig(ctx, tracingstore.Config{
		Elasticsearch: &tracingstore.ElasticsearchConfig{
			Addresses: addresses,
			Username:  elasticsearch.Username,
			Password:  elasticsearch.Password,
			Index:     elasticsearch.Index,
		},
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("initialize autotracing view storage: %w", err), profileStorage.Close(ctx))
	}

	if index := strings.TrimSpace(elasticsearch.FineGrainedRecordingIndex); index != "" {
		d.recordingStorage, err = profilingstore.NewRecordingStore(ctx, cfg, index)
		if err != nil {
			log.WithError(err).Warn("profiling recording reads disabled")
		}
	}

	d.profileStorage = profileStorage
	d.profileQueryService = profileQueryService
	d.tracingStorage = tracingStorage

	return func(ctx context.Context) error {
		var recordingErr error
		if d.recordingStorage != nil {
			recordingErr = d.recordingStorage.Close(ctx)
		}
		return errors.Join(profileStorage.Close(ctx), tracingStorage.Close(ctx), recordingErr)
	}, nil
}
