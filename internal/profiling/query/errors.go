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

package query

import (
	"context"
	"errors"
	"fmt"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/internal/storage/driver"
)

var (
	// ErrInvalidQuery indicates invalid caller-supplied profile parameters.
	ErrInvalidQuery = errors.New("invalid profile query")
	// ErrProfilesAbsent indicates that the selection contains no stored profiles.
	ErrProfilesAbsent = errors.New("profiles not found")

	// ErrResultWindowExceeded requires a narrower profile selection.
	ErrResultWindowExceeded = errors.New("profile query result window exceeded")
	// ErrQueryTimeout indicates a profile query or backend deadline was exceeded.
	ErrQueryTimeout = errors.New("profile query timed out")
	// ErrShardFailure indicates the selected profiles could not be read completely.
	ErrShardFailure = errors.New("profile query shard failed")
	// ErrBackendAccessDenied indicates that server credentials cannot read profiles.
	ErrBackendAccessDenied = errors.New("profile query backend access denied")
	// ErrUnsupported indicates that profile storage cannot serve the operation.
	ErrUnsupported = errors.New("profile query operation is unsupported")
	// ErrBackendUnavailable indicates profile retrieval or processing failed.
	ErrBackendUnavailable = errors.New("profile query backend unavailable")
)

func normalizeQueryError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var failures []error
	for _, mapping := range []struct{ backend, public error }{
		{
			backend: driver.ErrResultWindowExceeded,
			public:  ErrResultWindowExceeded,
		},
		{
			backend: driver.ErrQueryTimeout,
			public:  ErrQueryTimeout,
		},
		{
			backend: driver.ErrShardFailure,
			public:  ErrShardFailure,
		},
		{
			backend: driver.ErrAccessDenied,
			public:  ErrBackendAccessDenied,
		},
		{
			backend: driver.ErrUnsupported,
			public:  ErrUnsupported,
		},
	} {
		if errors.Is(err, mapping.backend) {
			failures = append(failures, mapping.public)
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		failures = append(failures, ErrQueryTimeout)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			failures = append(failures, context.DeadlineExceeded)
		}
	}
	if len(failures) > 0 {
		if ctx.Err() == nil {
			log.WithError(err).Warn("profile query failed")
		}
		return errors.Join(failures...)
	}
	for _, public := range []error{
		ErrInvalidQuery, ErrProfilesAbsent, ErrResultWindowExceeded,
		ErrQueryTimeout, ErrShardFailure, ErrBackendAccessDenied,
		ErrUnsupported, ErrBackendUnavailable,
	} {
		if errors.Is(err, public) {
			return err
		}
	}
	log.WithError(err).Warn("profile query processing failed")
	return fmt.Errorf("%w: check server diagnostics", ErrBackendUnavailable)
}
