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

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage"
	"github.com/ccfos/huatuo/internal/storage/driver"
	"github.com/ccfos/huatuo/internal/timeutil"
	"github.com/ccfos/huatuo/internal/watch"
	"github.com/ccfos/huatuo/pkg/types"
)

// Store fans tracing events out to configured persistence backends and watchers.
type Store struct {
	backends   []*storage.Store[*Document]
	queryStore *storage.Store[*Document]
	hub        *watch.Hub[*Document]
}

// Config contains optional persistence backend settings.
type Config struct {
	Elasticsearch *ElasticsearchConfig
	LocalFile     *LocalFileConfig
}

// ElasticsearchConfig contains Elasticsearch backend settings.
type ElasticsearchConfig struct {
	Addresses []string
	Username  string
	Password  string
	Index     string
}

// LocalFileConfig contains local file backend settings.
type LocalFileConfig struct {
	Path            string
	RotationSizeMiB int
	MaxRotatedFiles int
}

func (c Config) validate() error {
	if c.Elasticsearch != nil && len(c.Elasticsearch.Addresses) == 0 {
		return errors.New("tracing store: Elasticsearch addresses are required")
	}
	if c.LocalFile == nil {
		return nil
	}
	if c.LocalFile.Path == "" {
		return errors.New("tracing store: local file path is required")
	}
	if c.LocalFile.RotationSizeMiB <= 0 {
		return errors.New("tracing store: local file rotation size must be greater than zero MiB")
	}
	if c.LocalFile.MaxRotatedFiles <= 0 {
		return errors.New("tracing store: maximum rotated local files must be greater than zero")
	}
	return nil
}

// NewFromConfig creates a tracing store and its configured persistence backends.
func NewFromConfig(
	ctx context.Context,
	config Config,
) (_ *Store, returnedErr error) {
	if err := config.validate(); err != nil {
		return nil, err
	}

	backends := make([]*storage.Store[*Document], 0, 2)
	var queryStore *storage.Store[*Document]
	defer func() {
		if returnedErr != nil {
			returnedErr = errors.Join(returnedErr, closeBackends(context.Background(), backends))
		}
	}()

	if config.Elasticsearch != nil {
		backendConfig := config.Elasticsearch
		backend, err := storage.NewFromConfig[*Document](ctx, &driver.Config{
			Driver:      "elasticsearch",
			ESAddresses: backendConfig.Addresses,
			ESUsername:  backendConfig.Username,
			ESPassword:  backendConfig.Password,
			ESIndex:     backendConfig.Index,
		}, Collection, mapper{})
		if err != nil {
			return nil, fmt.Errorf("new tracing document store (elasticsearch): %w", err)
		}
		backends = append(backends, backend)
		queryStore = backend
	}

	if config.LocalFile != nil {
		backendConfig := config.LocalFile
		backend, err := storage.NewFromConfig[*Document](ctx, &driver.Config{
			Driver:                "localfile",
			LocalFilePath:         backendConfig.Path,
			LocalFileRotationSize: backendConfig.RotationSizeMiB,
			LocalFileMaxRotation:  backendConfig.MaxRotatedFiles,
		}, Collection, mapper{})
		if err != nil {
			return nil, fmt.Errorf("new tracing document store (localfile): %w", err)
		}
		backends = append(backends, backend)
	}

	return &Store{
		backends:   backends,
		queryStore: queryStore,
		hub:        watch.NewHub[*Document](),
	}, nil
}

func closeBackends(ctx context.Context, backends []*storage.Store[*Document]) error {
	var errs []error
	for _, backend := range backends {
		if err := backend.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("close tracing store %q: %w", backend.Name, err))
		}
	}
	return errors.Join(errs...)
}

// Save publishes and asynchronously persists one tracing document.
func (s *Store) Save(document *Document) error {
	return s.SaveContext(context.Background(), document)
}

// SaveContext publishes and asynchronously persists one tracing document.
func (s *Store) SaveContext(ctx context.Context, document *Document) error {
	return s.save(ctx, document, driver.SaveOptions{})
}

// RequireBackend checks that synchronous output has a persistence destination,
// including when the producer commits a stream with no observations.
func (s *Store) RequireBackend() error {
	if s == nil || len(s.backends) == 0 {
		return errors.New("tracing result storage is not configured")
	}
	return nil
}

// SaveSync confirms one document on every configured backend before publishing it.
func (s *Store) SaveSync(ctx context.Context, document *Document) error {
	if err := s.RequireBackend(); err != nil {
		return err
	}
	return s.save(ctx, document, driver.SaveOptions{WaitForVisibility: true})
}

func (s *Store) save(ctx context.Context, document *Document, options driver.SaveOptions) error {
	if s == nil {
		return errors.New("tracing store is required")
	}
	if document == nil {
		return errors.New("tracing document is required")
	}
	// Validate the timestamped copy so a rejected document is left untouched.
	candidate := *document
	candidate.UploadedTimestamp = timeutil.Now()
	payload, err := json.Marshal(candidate.TracerData)
	if err != nil {
		return fmt.Errorf("encode tracer_data for %q: %w", candidate.TracerName, err)
	}
	candidate.TracerData = json.RawMessage(payload)
	if err := candidate.validate(payload); err != nil {
		return err
	}
	if options.WaitForVisibility {
		encoded, err := (mapper{}).Encode(&candidate)
		if err != nil {
			return fmt.Errorf("encode tracing document: %w", err)
		}
		if len(encoded) > types.MaxDocumentBytes {
			return fmt.Errorf("tracing document exceeds %d bytes", types.MaxDocumentBytes)
		}
	}
	document.UploadedTimestamp = candidate.UploadedTimestamp
	if !options.WaitForVisibility {
		s.hub.Notify(document)
	}
	var errs []error
	for _, backend := range s.backends {
		if options.WaitForVisibility && ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		err := backend.Save(ctx, &candidate, options)
		log.Debugf("save tracing document backend=%s tracer_id=%s tracer_name=%s hostname=%s "+
			"uploaded_timestamp=%v tracer_data=%+v error=%v",
			backend.Name, document.TracerID, document.TracerName, document.Hostname,
			document.UploadedTimestamp, document.TracerData, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("save tracing document to %q: %w", backend.Name, err))
		}
	}
	if len(errs) != 0 {
		return errors.Join(errs...)
	}
	if options.WaitForVisibility {
		s.hub.Notify(document)
	}
	return nil
}

// Subscribe registers a watcher for tracing documents.
func (s *Store) Subscribe() (<-chan *Document, func()) {
	return s.hub.Subscribe()
}

// Close flushes and releases every configured backend once.
func (s *Store) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return closeBackends(ctx, s.backends)
}
