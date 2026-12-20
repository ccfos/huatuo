// Copyright 2026 The HuaTuo Authors
// Copyright 2026 The Iluvatar CoreX Authors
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

package ixml

import (
	"errors"
	"fmt"
)

// ErrNotReady reports that IXML is not initialized and native calls are unsafe.
var ErrNotReady = errors.New("ixml library is not initialized")

// Error wraps a failing IXML symbol together with its return code.
// The message is snapshotted while the library is still loaded so later
// formatting cannot call into an unloaded shared object.
type Error struct {
	symbol  string
	code    Return
	message string
}

func (e *Error) Error() string {
	if e.message != "" {
		return fmt.Sprintf("%s failed: %s", e.symbol, e.message)
	}
	return fmt.Sprintf("%s failed: ixml return code %d", e.symbol, e.code)
}

// IsNotSupported reports whether err represents an unsupported operation.
func IsNotSupported(err error) bool {
	var ixmlErr *Error
	return errors.As(err, &ixmlErr) &&
		ixmlErr.code == ErrorNotSupported
}

// IsRecoverable reports whether err is an IXML failure that may succeed
// after a paired Shutdown and Init.
func IsRecoverable(err error) bool {
	var ixmlErr *Error
	return errors.As(err, &ixmlErr) && ixmlErr.code != ErrorNotSupported
}

// checkReturnCode converts a return code to an error.
func checkReturnCode(symbol string, code Return) error {
	if code == Success {
		return nil
	}

	return &Error{
		symbol:  symbol,
		code:    code,
		message: code.String(),
	}
}

func notSupportedError(symbol string) error {
	return &Error{
		symbol:  symbol,
		code:    ErrorNotSupported,
		message: "operation not supported",
	}
}
