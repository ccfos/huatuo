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
	Success           Return = 0 // IXML_SUCCESS.
	ErrorNotSupported Return = 3 // IXML_ERROR_NOT_SUPPORTED.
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
