// Copyright 2025, 2026 The HuaTuo Authors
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

package tracing

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/ccfos/huatuo/internal/log"
	"github.com/ccfos/huatuo/pkg/types"
)

const (
	FlagMetric uint32 = 1 << iota
	FlagTracing
)

type EventTracingAttr struct {
	Interval    int
	Flag        uint32
	TracingData any
}

const (
	statusDisabled  = "disabled"
	statusActive    = "active"
	statusInactive  = "inactive"
	statusInitError = "initError"
)

type registerOptions struct {
	blacklist      []string
	enabledModules []string
}

// Option configures module selection before registration.
type Option func(*registerOptions)

// WithBlacklist excludes modules when no explicit enabled list is configured.
func WithBlacklist(names []string) Option {
	names = slices.Clone(names)
	return func(options *registerOptions) { options.blacklist = names }
}

// WithEnabledModules restricts registration to the named modules when nonempty.
func WithEnabledModules(names []string) Option {
	names = slices.Clone(names)
	return func(options *registerOptions) { options.enabledModules = names }
}

// ValidateEnabledModules checks names without initializing module factories.
func ValidateEnabledModules(names []string) error {
	for _, name := range names {
		if name == "" {
			return errors.New("module name must not be empty")
		}
		if _, ok := factories[name]; !ok {
			return fmt.Errorf("unknown module %q; use a registered module name", name)
		}
	}
	return nil
}

var (
	factories             = make(map[string]func() (*EventTracingAttr, error))
	tracingEventAttrCache = make(map[string]*EventTracingAttr)
	tracingStatusCache    = make(map[string]string)
	registrationOnce      sync.Once
	errRegistration       error
	registrationSelection registerOptions
)

func RegisterEventTracing(name string, factory func() (*EventTracingAttr, error)) {
	factories[name] = factory
}

func NewRegister(opts ...Option) (map[string]*EventTracingAttr, error) {
	var selection registerOptions
	for _, opt := range opts {
		if opt == nil {
			return nil, fmt.Errorf("%w: registration option must not be nil", ErrInvalidTracer)
		}
		opt(&selection)
	}
	if err := ValidateEnabledModules(selection.enabledModules); err != nil {
		return nil, fmt.Errorf("%w: EnabledModules: %w", ErrInvalidTracer, err)
	}
	if len(selection.enabledModules) > 0 {
		selection.enabledModules = slices.Clone(selection.enabledModules)
		slices.Sort(selection.enabledModules)
		selection.enabledModules = slices.Compact(selection.enabledModules)
		selection.blacklist = nil
	} else {
		selection.blacklist = slices.Clone(selection.blacklist)
		slices.Sort(selection.blacklist)
		selection.blacklist = slices.Compact(selection.blacklist)
	}

	registrationOnce.Do(func() {
		registrationSelection = selection
		registrations := make(map[string]*EventTracingAttr)
		for name, factory := range factories {
			isEnabled := !slices.Contains(selection.blacklist, name)
			if len(selection.enabledModules) > 0 {
				isEnabled = slices.Contains(selection.enabledModules, name)
			}
			if !isEnabled {
				tracingStatusCache[name] = statusDisabled
				continue
			}
			if factory == nil {
				tracingStatusCache[name] = statusInitError
				errRegistration = fmt.Errorf("%w: %q factory is nil", ErrInvalidTracer, name)
				return
			}
			attr, err := factory()
			if err != nil {
				if errors.Is(err, types.ErrNotSupported) {
					tracingStatusCache[name] = statusInactive
					continue
				}
				tracingStatusCache[name] = statusInitError
				errRegistration = fmt.Errorf("initialize tracer %q: %w", name, err)
				return
			}
			if attr == nil {
				tracingStatusCache[name] = statusInitError
				errRegistration = fmt.Errorf("%w: %q factory returned nil", ErrInvalidTracer, name)
				return
			}
			if attr.Flag&(FlagTracing|FlagMetric) == 0 {
				tracingStatusCache[name] = statusInitError
				errRegistration = fmt.Errorf("%w: %q has no role", ErrInvalidTracer, name)
				return
			}
			tracingStatusCache[name] = statusActive
			registrations[name] = attr
			log.WithField("tracer", name).Info("tracer registered")
		}
		tracingEventAttrCache = registrations
	})

	if errRegistration != nil {
		return nil, errRegistration
	}
	if !slices.Equal(selection.blacklist, registrationSelection.blacklist) ||
		!slices.Equal(selection.enabledModules, registrationSelection.enabledModules) {
		return nil, fmt.Errorf("%w: module selection differs from the initialized registry; restart required", ErrInvalidTracer)
	}
	return cloneEventTracingAttrs(tracingEventAttrCache), nil
}

func EventTracingStatus() map[string]string {
	return maps.Clone(tracingStatusCache)
}

func cloneEventTracingAttrs(attrs map[string]*EventTracingAttr) map[string]*EventTracingAttr {
	cloned := make(map[string]*EventTracingAttr, len(attrs))
	for name, attr := range attrs {
		attrCopy := *attr
		cloned[name] = &attrCopy
	}
	return cloned
}
