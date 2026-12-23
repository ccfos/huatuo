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
// The shared library mapping is retained after the first successful load so
// registered function pointers remain valid across Shutdown and re-Init.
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
		if ixmlShutdown != nil {
			_ = ixmlShutdown()
		}
		libixml.ready = false
		return err
	}

	libixml.ready = true
	return nil
}

// Shutdown shuts down the IXML session. The shared library stays mapped so
// later Init calls can recreate the session without dangling pointers.
func Shutdown() error {
	libixml.Lock()
	defer libixml.Unlock()

	if !libixml.ready {
		return nil
	}

	err := checkReturnCode("ixmlShutdown", ixmlShutdown())
	libixml.ready = false
	return err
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

// Close shuts down IXML and unloads the shared library mapping.
// Production collectors keep the mapping across Shutdown so later Init
// calls can recreate the session without dangling function pointers.
func Close() error {
	_ = Shutdown()
	libixml.Lock()
	defer libixml.Unlock()
	return libixml.unloadLocked()
}

func requireReady() error {
	if !libixml.ready {
		return ErrNotReady
	}
	return nil
}
