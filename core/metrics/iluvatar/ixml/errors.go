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

// IsNotSupported reports whether every IXML error in err is unsupported.
func IsNotSupported(err error) bool {
	saw := false
	allUnsupported := true
	walkIXMLErrors(err, func(ixmlErr *Error) {
		saw = true
		if ixmlErr.code != ErrorNotSupported {
			allUnsupported = false
		}
	})
	return saw && allUnsupported
}

// IsRecoverable reports whether err, or any nested error, is a session-level
// IXML failure that a Shutdown and Init cycle may fix. Per-device permission,
// argument, and unsupported-query errors stay isolated.
func IsRecoverable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotReady) {
		return true
	}
	found := false
	walkIXMLErrors(err, func(ixmlErr *Error) {
		switch ixmlErr.code {
		case ErrorUninitialized, ErrorDriverNotLoaded, ErrorTimeout,
			ErrorGPULost, ErrorResetRequired:
			found = true
		}
	})
	return found
}

func walkIXMLErrors(err error, visit func(*Error)) {
	if err == nil {
		return
	}
	if ixmlErr, ok := err.(*Error); ok {
		visit(ixmlErr)
		return
	}
	if joiner, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joiner.Unwrap() {
			walkIXMLErrors(child, visit)
		}
		return
	}
	walkIXMLErrors(errors.Unwrap(err), visit)
}

// MakeError constructs an *Error for tests that need a recognizable IXML code.
func MakeError(symbol string, code Return) error {
	return &Error{
		symbol:  symbol,
		code:    code,
		message: "injected",
	}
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
