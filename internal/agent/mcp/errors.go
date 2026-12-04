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

	"github.com/ccfos/huatuo/internal/log"
)

var (
	// ErrInvalidArgument indicates invalid caller-supplied query parameters.
	ErrInvalidArgument = errors.New("invalid query argument")
	// ErrUnsupported indicates a query capability that is not available.
	ErrUnsupported = errors.New("query operation is unsupported")
	// ErrOutputLimitExceeded indicates that the encoded response exceeds its limit.
	ErrOutputLimitExceeded = errors.New("query output limit exceeded")
	// ErrEvaluationLimitExceeded indicates an exhausted series, point, or evaluation budget.
	ErrEvaluationLimitExceeded = errors.New("query evaluation limit exceeded")
	// ErrResultWindowExceeded requires a narrower query before pagination can continue.
	ErrResultWindowExceeded = errors.New("query result window exceeded")
	// ErrQueryTimeout indicates a query or backend deadline was exceeded.
	ErrQueryTimeout = errors.New("query timed out")
	// ErrShardFailure indicates an incomplete query caused by failed storage shards.
	ErrShardFailure = errors.New("query shard failed")
	// ErrBackendAccessDenied indicates a server-side data access configuration failure.
	ErrBackendAccessDenied = errors.New("query backend access denied")
	// ErrQueryFailed indicates a query failed without a more specific public category.
	ErrQueryFailed = errors.New("query failed")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidArgument, fmt.Sprintf(format, args...))
}

func unsupported(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsupported, fmt.Sprintf(format, args...))
}

// Query entry points also sanitize failures from local decoding and computation.
func normalizeQueryError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrQueryTimeout, context.DeadlineExceeded)
	}
	for _, public := range []error{
		ErrInvalidArgument, ErrUnsupported, ErrOutputLimitExceeded,
		ErrEvaluationLimitExceeded, ErrResultWindowExceeded, ErrQueryTimeout,
		ErrShardFailure, ErrBackendAccessDenied, ErrQueryFailed,
	} {
		if errors.Is(err, public) {
			return err
		}
	}
	log.WithError(err).Warn("query processing failed")
	return ErrQueryFailed
}
