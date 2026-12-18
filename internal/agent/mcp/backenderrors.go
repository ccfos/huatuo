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
	"net"

	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"

	mcpstorage "github.com/ccfos/huatuo/internal/agent/mcp/storage"
	"github.com/ccfos/huatuo/internal/log"
	profilequery "github.com/ccfos/huatuo/internal/profiling/query"
	"github.com/ccfos/huatuo/internal/storage/driver"
)

func normalizeStorageError(ctx context.Context, operation, region string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return normalizeQueryError(ctx.Err())
	}
	var failures []error
	for _, mapping := range []struct{ backend, public error }{
		{
			backend: driver.ErrUnsupported,
			public:  ErrUnsupported,
		},
		{
			backend: driver.ErrResultWindowExceeded,
			public:  ErrResultWindowExceeded,
		},
		{
			backend: driver.ErrQueryTimeout,
			public:  ErrQueryTimeout,
		},
		{
			backend: context.DeadlineExceeded,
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
	} {
		if errors.Is(err, mapping.backend) {
			failures = append(failures, mapping.public)
		}
	}
	if len(failures) == 0 {
		// A full page is successful control flow unless storage also reported failure.
		if errors.Is(err, errPageFull) {
			return errPageFull
		}
		return normalizeQueryError(err)
	}
	log.WithError(err).WithField("operation", operation).WithField("region", region).Warn("storage query failed")
	return errors.Join(failures...)
}

func normalizePrometheusError(ctx context.Context, operation, region string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return normalizeQueryError(ctx.Err())
	}
	public := ErrQueryFailed
	var apiErr *prometheusv1.Error
	var networkErr net.Error
	switch {
	case errors.Is(err, mcpstorage.ErrEvaluationLimitExceeded):
		public = ErrEvaluationLimitExceeded
	case errors.Is(err, driver.ErrAccessDenied):
		public = ErrBackendAccessDenied
	case errors.Is(err, context.DeadlineExceeded):
		public = ErrQueryTimeout
	case errors.As(err, &networkErr) && networkErr.Timeout():
		public = ErrQueryTimeout
	case errors.As(err, &apiErr) && apiErr.Type == prometheusv1.ErrTimeout:
		public = ErrQueryTimeout
	}
	log.WithError(err).WithField("operation", operation).WithField("region", region).Warn("metric backend query failed")
	return public
}

func normalizeProfileQueryError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, profilequery.ErrInvalidQuery) {
		return invalid("%v", err)
	}
	var failures []error
	for _, mapping := range []struct{ backend, public error }{
		{
			backend: profilequery.ErrResultWindowExceeded,
			public:  ErrResultWindowExceeded,
		},
		{
			backend: profilequery.ErrQueryTimeout,
			public:  ErrQueryTimeout,
		},
		{
			backend: profilequery.ErrShardFailure,
			public:  ErrShardFailure,
		},
		{
			backend: profilequery.ErrBackendAccessDenied,
			public:  ErrBackendAccessDenied,
		},
		{
			backend: profilequery.ErrBackendUnavailable,
			public:  ErrQueryFailed,
		},
		{
			backend: profilequery.ErrUnsupported,
			public:  ErrUnsupported,
		},
	} {
		if errors.Is(err, mapping.backend) {
			failures = append(failures, mapping.public)
		}
	}
	if len(failures) == 0 {
		return normalizeQueryError(err)
	}
	// Only standard cancellation semantics cross the service boundary unchanged.
	if errors.Is(err, context.DeadlineExceeded) {
		failures = append(failures, context.DeadlineExceeded)
	}
	return errors.Join(failures...)
}
