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
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/ccfos/huatuo/core/metrics/iluvatar/dl"

	"github.com/ebitengine/purego"
)

const libraryPathEnv = "HUATUO_ILUVATAR_IXML_LIB"

// library tracks the loaded IXML shared library and whether the SDK
// session is ready for native calls.
type library struct {
	sync.Mutex
	handle     uintptr
	loadedAs   string
	ready      bool
	candidates []string
}

// global singleton instance
var libixml = newLibrary()

func newLibrary() *library {
	return &library{candidates: defaultIxmlLibraryCandidates()}
}

func defaultIxmlLibraryCandidates() []string {
	if runtime.GOOS != "linux" {
		return nil
	}

	var candidates []string
	if override := strings.TrimSpace(os.Getenv(libraryPathEnv)); override != "" {
		candidates = append(candidates, override)
	}
	return append(candidates,
		"/usr/local/corex/lib64/libixml.so",
		"/usr/local/corex/lib/libixml.so",
		"libixml.so",
	)
}

// loadLocked opens the first usable IXML library and registers symbols.
// Caller must hold l.Mutex.
func (l *library) loadLocked() error {
	if l.loadedAs != "" {
		return nil
	}

	candidates := l.candidates
	if override := strings.TrimSpace(os.Getenv(libraryPathEnv)); override != "" {
		candidates = append([]string{override}, candidates...)
	}
	if len(candidates) == 0 {
		candidates = defaultIxmlLibraryCandidates()
	}
	if len(candidates) == 0 {
		return fmt.Errorf("no IXML library candidates configured for %s", runtime.GOOS)
	}

	var errs []string
	for _, name := range candidates {
		d := dl.New(name, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err := d.Open(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if err := registerIxmlLibSymbols(d.Handle()); err != nil {
			_ = d.Close()
			clearSymbols()
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		l.handle = d.Handle()
		l.loadedAs = name
		return nil
	}

	return fmt.Errorf("failed to load IXML library (tried %s):\n  %s",
		strings.Join(candidates, ", "),
		strings.Join(errs, "\n  "))
}

// unloadLocked closes the shared library mapping.
// Caller must hold l.Mutex.
func (l *library) unloadLocked() error {
	if l.handle == 0 {
		l.loadedAs = ""
		l.ready = false
		clearSymbols()
		return nil
	}

	closer := &loadedLibrary{handle: l.handle, path: l.loadedAs}
	err := closer.Close()
	l.handle = 0
	l.loadedAs = ""
	l.ready = false
	clearSymbols()
	return err
}

func clearSymbols() {
	ixmlInit = nil
	ixmlShutdown = nil
	ixmlErrorString = nil
	ixmlSystemGetDriverVersion = nil
	ixmlSystemGetIXMLVersion = nil
	ixmlDeviceGetCount = nil
	ixmlDeviceGetHandleByIndex = nil
	ixmlDeviceGetName = nil
	ixmlDeviceGetUUID = nil
	ixmlDeviceGetSerial = nil
	ixmlDeviceGetPciInfo = nil
	pciInfoSymbol = ""
	ixmlDeviceGetPowerUsage = nil
	ixmlDeviceGetCurrPcieLinkGeneration = nil
	ixmlDeviceGetCurrPcieLinkWidth = nil
	ixmlDeviceGetPcieThroughput = nil
	ixmlDeviceGetTemperature = nil
	ixmlDeviceGetFanSpeed = nil
	ixmlDeviceGetUtilizationRates = nil
	ixmlDeviceGetMemoryInfo = nil
	ixmlDeviceGetClockInfo = nil
	ixmlDeviceGetTotalEccErrors = nil
}

// loadedLibrary closes an already opened handle without reopening it.
type loadedLibrary struct {
	path   string
	handle uintptr
}

func (l *loadedLibrary) Close() error {
	if l.handle == 0 {
		return nil
	}
	if err := purego.Dlclose(l.handle); err != nil {
		return fmt.Errorf("dlclose %s failed: %w", l.path, err)
	}
	l.handle = 0
	return nil
}

func lookupSymbol(handle uintptr, names ...string) (uintptr, string, error) {
	for _, name := range names {
		sym, err := purego.Dlsym(handle, name)
		if err == nil {
			return sym, name, nil
		}
	}
	return 0, "", fmt.Errorf("required symbol not found (tried %s)", strings.Join(names, ", "))
}

func bindSymbol[T any](dst *T, handle uintptr, names ...string) error {
	sym, _, err := lookupSymbol(handle, names...)
	if err != nil {
		return err
	}
	purego.RegisterFunc(dst, sym)
	return nil
}

func bindOptionalSymbol[T any](dst *T, handle uintptr, names ...string) string {
	sym, name, err := lookupSymbol(handle, names...)
	if err != nil {
		var zero T
		*dst = zero
		return ""
	}
	purego.RegisterFunc(dst, sym)
	return name
}

func pciInfoUsesLegacyBusID(symbol string) bool {
	return symbol == "ixmlDeviceGetPciInfo" || symbol == "nvmlDeviceGetPciInfo"
}

// registerIxmlLibSymbols resolves required IXML symbols. CoreX libraries
// export either the native ixml* names, the NVML-compatible nvml* aliases,
// or both.
func registerIxmlLibSymbols(handle uintptr) error {
	bindings := []struct {
		bind  func() error
		names []string
	}{
		{func() error {
			return bindSymbol(&ixmlInit, handle, "ixmlInit", "ixmlInit_v2", "nvmlInit_v2", "nvmlInit")
		}, nil},
		{func() error { return bindSymbol(&ixmlShutdown, handle, "ixmlShutdown", "nvmlShutdown") }, nil},
		{func() error { return bindSymbol(&ixmlErrorString, handle, "ixmlErrorString", "nvmlErrorString") }, nil},
		{func() error {
			return bindSymbol(&ixmlDeviceGetCount, handle, "ixmlDeviceGetCount", "ixmlDeviceGetCount_v2", "nvmlDeviceGetCount_v2", "nvmlDeviceGetCount")
		}, nil},
		{func() error {
			return bindSymbol(&ixmlDeviceGetHandleByIndex, handle, "ixmlDeviceGetHandleByIndex", "ixmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex")
		}, nil},
		{func() error { return bindSymbol(&ixmlDeviceGetName, handle, "ixmlDeviceGetName", "nvmlDeviceGetName") }, nil},
		{func() error { return bindSymbol(&ixmlDeviceGetUUID, handle, "ixmlDeviceGetUUID", "nvmlDeviceGetUUID") }, nil},
	}

	for _, binding := range bindings {
		if err := binding.bind(); err != nil {
			clearSymbols()
			return err
		}
	}

	bindOptionalSymbol(&ixmlSystemGetDriverVersion, handle, "ixmlSystemGetDriverVersion", "nvmlSystemGetDriverVersion")
	bindOptionalSymbol(&ixmlSystemGetIXMLVersion, handle, "ixmlSystemGetIXMLVersion", "nvmlSystemGetNVMLVersion")
	bindOptionalSymbol(&ixmlDeviceGetSerial, handle, "ixmlDeviceGetSerial", "nvmlDeviceGetSerial")
	pciInfoSymbol = bindOptionalSymbol(&ixmlDeviceGetPciInfo, handle, "ixmlDeviceGetPciInfo_v3", "nvmlDeviceGetPciInfo_v3", "ixmlDeviceGetPciInfo_v2", "nvmlDeviceGetPciInfo_v2", "ixmlDeviceGetPciInfo", "nvmlDeviceGetPciInfo")
	bindOptionalSymbol(&ixmlDeviceGetPowerUsage, handle, "ixmlDeviceGetPowerUsage", "nvmlDeviceGetPowerUsage")
	bindOptionalSymbol(&ixmlDeviceGetCurrPcieLinkGeneration, handle, "ixmlDeviceGetCurrPcieLinkGeneration", "nvmlDeviceGetCurrPcieLinkGeneration")
	bindOptionalSymbol(&ixmlDeviceGetCurrPcieLinkWidth, handle, "ixmlDeviceGetCurrPcieLinkWidth", "nvmlDeviceGetCurrPcieLinkWidth")
	bindOptionalSymbol(&ixmlDeviceGetPcieThroughput, handle, "ixmlDeviceGetPcieThroughput", "nvmlDeviceGetPcieThroughput")
	bindOptionalSymbol(&ixmlDeviceGetTemperature, handle, "ixmlDeviceGetTemperature", "nvmlDeviceGetTemperature")
	bindOptionalSymbol(&ixmlDeviceGetFanSpeed, handle, "ixmlDeviceGetFanSpeed", "nvmlDeviceGetFanSpeed")
	bindOptionalSymbol(&ixmlDeviceGetUtilizationRates, handle, "ixmlDeviceGetUtilizationRates", "nvmlDeviceGetUtilizationRates")
	bindOptionalSymbol(&ixmlDeviceGetMemoryInfo, handle, "ixmlDeviceGetMemoryInfo", "nvmlDeviceGetMemoryInfo")
	bindOptionalSymbol(&ixmlDeviceGetClockInfo, handle, "ixmlDeviceGetClockInfo", "nvmlDeviceGetClockInfo")
	bindOptionalSymbol(&ixmlDeviceGetTotalEccErrors, handle, "ixmlDeviceGetTotalEccErrors", "nvmlDeviceGetTotalEccErrors")
	return nil
}
