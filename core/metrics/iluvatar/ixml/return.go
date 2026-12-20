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

import "fmt"

// Return represents an IXML return code (ixmlReturn_t).
type Return int32

//nolint:errname
const (
	Success              Return = 0   // IXML_SUCCESS.
	ErrorUninitialized   Return = 1   // IXML_ERROR_UNINITIALIZED.
	ErrorInvalidArgument Return = 2   // IXML_ERROR_INVALID_ARGUMENT.
	ErrorNotSupported    Return = 3   // IXML_ERROR_NOT_SUPPORTED.
	ErrorNoPermission    Return = 4   // IXML_ERROR_NO_PERMISSION.
	ErrorNotFound        Return = 6   // IXML_ERROR_NOT_FOUND.
	ErrorDriverNotLoaded Return = 9   // IXML_ERROR_DRIVER_NOT_LOADED.
	ErrorTimeout         Return = 10  // IXML_ERROR_TIMEOUT.
	ErrorGPULost         Return = 15  // IXML_ERROR_GPU_IS_LOST.
	ErrorResetRequired   Return = 16  // IXML_ERROR_RESET_REQUIRED.
	ErrorUnknown         Return = 999 // IXML_ERROR_UNKNOWN.
)

// String returns the string representation of a Return.
func (r Return) String() string {
	return errorStringFunc(r)
}

// errorStringFunc resolves a Return to a human readable string.
var errorStringFunc = defaultErrorStringFunc

// defaultErrorStringFunc delegates to the loaded IXML library.
var defaultErrorStringFunc = func(r Return) string {
	if ixmlErrorString == nil {
		return fmt.Sprintf("ixml return code %d", r)
	}
	return ixmlErrorString(r)
}
