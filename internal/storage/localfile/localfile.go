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

// Package localfile implements a storage backend that appends records to local
// files with rotation support.
//
// Writers are opened lazily, one per tracer name, and shared by every
// concurrent Save for that name.
package localfile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sync"

	"github.com/ccfos/huatuo/internal/filerotate"
	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/driver"
)

// Storage appends records to local files. It is bound to one collection by Init.
type Storage struct {
	// lifecycle keeps writers open until all in-flight saves have finished.
	lifecycle sync.RWMutex
	mu        sync.RWMutex
	writers   map[string]io.WriteCloser

	path     string
	rotation Rotation
}

var _ driver.Backend = (*Storage)(nil)

// init registers the localfile backend driver so it is available via
// side-effect import.
func init() {
	driver.RegisterBackend("localfile", func(cfg *driver.Config) (driver.Backend, error) {
		return NewBackend(cfg.LocalFilePath, cfg.LocalFileRotationSize, cfg.LocalFileMaxRotation), nil
	})
}

// NewBackend creates a local file backend.
func NewBackend(path string, rotationSize, maxRotation int) *Storage {
	return &Storage{
		path:     path,
		rotation: Rotation{SizeMiB: rotationSize, MaxFiles: maxRotation},
		writers:  make(map[string]io.WriteCloser),
	}
}

func (b *Storage) Init(_ context.Context, _ string, _ []driver.Index) error {
	return nil
}

func (b *Storage) Save(
	_ context.Context,
	rec driver.Record,
	options driver.SaveOptions,
) error {
	if options.Mode != driver.SaveModeUpsert || len(options.Conditions) != 0 {
		return driver.ErrUnsupportedOp
	}
	filename := tracerFilename(rec)
	if filename == "" {
		return driver.ErrInvalidField
	}

	data, err := formatDocumentJSON(rec.Data)
	if err != nil {
		log.Warnf("localfile: failed to format JSON for record, writing raw data: %v", err)
		data = rec.Data
	}
	b.lifecycle.RLock()
	defer b.lifecycle.RUnlock()
	if b.writers == nil {
		return os.ErrClosed
	}
	w, err := b.writer(filename)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// writer only publishes one rotator per tracer. Filesystem calls can block
// independently of cache reads and writes for other tracers.
func (b *Storage) writer(filename string) (io.WriteCloser, error) {
	b.mu.RLock()
	w := b.writers[filename]
	b.mu.RUnlock()
	if w != nil {
		return w, nil
	}
	candidate, err := Open(path.Join(b.path, filename), Append, &b.rotation)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	w = b.writers[filename]
	if w == nil {
		b.writers[filename] = candidate
	}
	b.mu.Unlock()
	if w == nil {
		return candidate, nil
	}
	if err := candidate.Close(); err != nil {
		return nil, err
	}
	return w, nil
}

func (b *Storage) Get(context.Context, string) (driver.Record, error) {
	return driver.Record{}, driver.ErrUnsupported
}

func (b *Storage) Delete(context.Context, string) error {
	return driver.ErrUnsupported
}

func (b *Storage) DeleteByQuery(context.Context, driver.DeleteQuery) (int64, error) {
	return 0, driver.ErrUnsupported
}

func (b *Storage) Query(context.Context, driver.Query, func([]driver.Record) error) error {
	return driver.ErrUnsupported
}

func (b *Storage) Count(context.Context, driver.Query) (int64, error) {
	return 0, driver.ErrUnsupported
}

func (b *Storage) Values(context.Context, string, driver.Query, int) ([]string, error) {
	return nil, driver.ErrUnsupported
}

// Close waits for active writes before releasing the cached files.
func (b *Storage) Close(_ context.Context) error {
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	var err error
	for name, w := range b.writers {
		if closeErr := w.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", name, closeErr))
		}
	}
	b.writers = nil
	return err
}

// Open opens a named output file. Rotation applies only to appended records.
func Open(filename string, mode WriteMode, rotation *Rotation) (io.WriteCloser, error) {
	if mode != Append && mode != AppendLines && mode != Replace {
		return nil, fmt.Errorf("invalid file write mode %d", mode)
	}
	if dir, _ := splitOutputPath(filename); dir != "" {
		if err := makeOutputDirectory(dir); err != nil {
			return nil, err
		}
	}
	if rotation == nil {
		return openRegular(filename, mode, nil)
	}
	if mode != Append || rotation.SizeMiB < 0 || rotation.MaxFiles < 0 {
		return nil, errors.New("rotation requires append mode and nonnegative size and retention")
	}
	return filerotate.NewFileRotator(filename, rotation.MaxFiles, rotation.SizeMiB), nil
}

func tracerFilename(rec driver.Record) string {
	if rec.Fields != nil {
		if name, ok := rec.Fields["tracer_name"].(string); ok {
			return name
		}
	}
	return ""
}

func formatDocumentJSON(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Indent(&buf, data, "", "	"); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
