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
	"fmt"
	"runtime"
	"sync"

	"github.com/ccfos/huatuo/core/metrics/iluvatar/dl"

	"github.com/ebitengine/purego"
)

// dynamicLibrary abstracts a dynamically loaded shared library.
// It is responsible only for managing the dlopen/dlclose lifecycle.
type dynamicLibrary interface {
	Open() error
	Close() error
	Handle() uintptr
}

// library represents the IXML shared library. It coordinates reference
// counting and symbol registration, while delegating loading/unloading
// to dynamicLibrary.
type library struct {
	sync.Mutex
	refcount refcount
	dl       dynamicLibrary
}

// global singleton instance
var libixml = newLibrary()

func newLibrary() *library {
	path := defaultIxmlLibraryPath()
	return &library{
		dl: dl.New(path, purego.RTLD_NOW|purego.RTLD_GLOBAL),
	}
}

func defaultIxmlLibraryPath() string {
	switch runtime.GOOS {
	case "linux":
		return "/usr/local/corex/lib64/libixml.so"
	default:
		return ""
	}
}

// load initializes the shared library and registers all required symbols.
// Multiple calls are reference-counted and idempotent.
func (l *library) load() (rerr error) {
	l.Lock()
	defer l.Unlock()
	defer func() { l.refcount.IncOnNoError(rerr) }()

	if l.refcount > 0 {
		return nil
	}

	if err := l.dl.Open(); err != nil {
		return err
	}

	if err := l.registerIxmlLibSymbols(l.dl.Handle()); err != nil {
		// Roll back the dlopen so a partially bound library is not retained.
		_ = l.dl.Close()
		return err
	}

	return nil
}

// close decrements the reference count and unloads the library
// when the last reference is released.
func (l *library) close() (rerr error) {
	l.Lock()
	defer l.Unlock()
	defer func() { l.refcount.DecOnNoError(rerr) }()

	if l.refcount != 1 {
		return nil
	}

	return l.dl.Close()
}

// registerIxmlLibSymbols resolves and registers all required IXML symbols
// from the loaded shared library. A missing symbol disables the collector
// instead of panicking the agent.
func (l *library) registerIxmlLibSymbols(handle uintptr) (rerr error) {
	defer func() {
		if r := recover(); r != nil {
			rerr = fmt.Errorf("register ixml symbols: %v", r)
		}
	}()

	purego.RegisterLibFunc(&ixmlInit, handle, "ixmlInit")
	purego.RegisterLibFunc(&ixmlShutdown, handle, "ixmlShutdown")
	purego.RegisterLibFunc(&ixmlErrorString, handle, "ixmlErrorString")
	purego.RegisterLibFunc(&ixmlSystemGetDriverVersion, handle, "ixmlSystemGetDriverVersion")
	purego.RegisterLibFunc(&ixmlSystemGetIXMLVersion, handle, "ixmlSystemGetIXMLVersion")
	purego.RegisterLibFunc(&ixmlDeviceGetCount, handle, "ixmlDeviceGetCount")
	purego.RegisterLibFunc(&ixmlDeviceGetHandleByIndex, handle, "ixmlDeviceGetHandleByIndex")
	purego.RegisterLibFunc(&ixmlDeviceGetName, handle, "ixmlDeviceGetName")
	purego.RegisterLibFunc(&ixmlDeviceGetUUID, handle, "ixmlDeviceGetUUID")
	purego.RegisterLibFunc(&ixmlDeviceGetSerial, handle, "ixmlDeviceGetSerial")
	purego.RegisterLibFunc(&ixmlDeviceGetPciInfo, handle, "ixmlDeviceGetPciInfo")
	purego.RegisterLibFunc(&ixmlDeviceGetPowerUsage, handle, "ixmlDeviceGetPowerUsage")
	purego.RegisterLibFunc(&ixmlDeviceGetCurrPcieLinkGeneration, handle, "ixmlDeviceGetCurrPcieLinkGeneration")
	purego.RegisterLibFunc(&ixmlDeviceGetCurrPcieLinkWidth, handle, "ixmlDeviceGetCurrPcieLinkWidth")
	purego.RegisterLibFunc(&ixmlDeviceGetPcieThroughput, handle, "ixmlDeviceGetPcieThroughput")
	purego.RegisterLibFunc(&ixmlDeviceGetTemperature, handle, "ixmlDeviceGetTemperature")
	purego.RegisterLibFunc(&ixmlDeviceGetFanSpeed, handle, "ixmlDeviceGetFanSpeed")
	purego.RegisterLibFunc(&ixmlDeviceGetUtilizationRates, handle, "ixmlDeviceGetUtilizationRates")
	purego.RegisterLibFunc(&ixmlDeviceGetMemoryInfo, handle, "ixmlDeviceGetMemoryInfo")
	purego.RegisterLibFunc(&ixmlDeviceGetClockInfo, handle, "ixmlDeviceGetClockInfo")
	purego.RegisterLibFunc(&ixmlDeviceGetTotalEccErrors, handle, "ixmlDeviceGetTotalEccErrors")

	return nil
}
