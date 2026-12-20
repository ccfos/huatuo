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
// Repeated calls are idempotent while the SDK session is ready.
func Init() error {
	libixml.Lock()
	defer libixml.Unlock()

	if libixml.ready {
		return nil
	}

	if err := libixml.loadLocked(); err != nil {
		return err
	}

	if err := checkReturnCode("ixmlInit", ixmlInit()); err != nil {
		_ = libixml.unloadLocked()
		return err
	}

	libixml.ready = true
	return nil
}

// Shutdown shuts down the Iluvatar IXML library and releases the mapping.
func Shutdown() error {
	libixml.Lock()
	defer libixml.Unlock()

	if libixml.loadedAs == "" && !libixml.ready {
		return nil
	}

	var shutdownErr error
	if libixml.ready {
		shutdownErr = checkReturnCode("ixmlShutdown", ixmlShutdown())
		libixml.ready = false
	}

	if err := libixml.unloadLocked(); err != nil {
		if shutdownErr != nil {
			return shutdownErr
		}
		return err
	}
	return shutdownErr
}

// IsReady reports whether IXML is initialized and safe to call.
func IsReady() bool {
	libixml.Lock()
	defer libixml.Unlock()
	return libixml.ready
}

// LoadedPath returns the shared-library path or name that was loaded.
func LoadedPath() string {
	libixml.Lock()
	defer libixml.Unlock()
	return libixml.loadedAs
}
