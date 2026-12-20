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

// Init loads and initializes the Iluvatar IXML library.
func Init() error {
	if err := libixml.load(); err != nil {
		return err
	}
	return checkReturnCode("ixmlInit", ixmlInit())
}

// Shutdown shuts down the Iluvatar IXML library.
func Shutdown() error {
	if code := ixmlShutdown(); code != Success {
		return checkReturnCode("ixmlShutdown", code)
	}
	return libixml.close()
}
