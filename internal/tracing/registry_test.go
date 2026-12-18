// Copyright 2026 The HuaTuo Authors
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
	"sync"
	"testing"

	pkgtypes "github.com/ccfos/huatuo/pkg/types"
)

func resetRegisterState() {
	factories = make(map[string]func() (*EventTracingAttr, error))
	tracingEventAttrCache = make(map[string]*EventTracingAttr)
	tracingStatusCache = make(map[string]string)
	registrationOnce = sync.Once{}
	errRegistration = nil
	registrationSelection = registerOptions{}
}

func TestNewRegister(t *testing.T) {
	tests := []struct {
		name        string
		blackListed []string
		setup       func()
		validate    func(*testing.T, map[string]*EventTracingAttr, error)
	}{
		{
			name:        "valid event",
			blackListed: nil,
			setup: func() {
				RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
					return &EventTracingAttr{Flag: FlagTracing, Interval: 1, TracingData: nil}, nil
				})
			},
			validate: func(t *testing.T, got map[string]*EventTracingAttr, err error) {
				if err != nil {
					t.Errorf("NewRegister() error=%v, want nil", err)
				}
				if len(got) != 1 {
					t.Errorf("NewRegister() len=%d, want 1", len(got))
				}
			},
		},
		{
			name:        "blacklisted event",
			blackListed: []string{"trace-2026"},
			setup: func() {
				RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
					return &EventTracingAttr{Flag: FlagTracing, Interval: 1, TracingData: nil}, nil
				})
			},
			validate: func(t *testing.T, got map[string]*EventTracingAttr, err error) {
				if err != nil {
					t.Errorf("NewRegister() error=%v, want nil", err)
				}
				if len(got) != 0 {
					t.Errorf("NewRegister() len=%d, want 0", len(got))
				}
			},
		},
		{
			name:        "not supported event skipped",
			blackListed: nil,
			setup: func() {
				RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
					return nil, pkgtypes.ErrNotSupported
				})
			},
			validate: func(t *testing.T, got map[string]*EventTracingAttr, err error) {
				if err != nil {
					t.Errorf("NewRegister() error=%v, want nil", err)
				}
				if len(got) != 0 {
					t.Errorf("NewRegister() len=%d, want 0", len(got))
				}
			},
		},
		{
			name:        "factory returns normal error",
			blackListed: nil,
			setup: func() {
				RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
					return nil, errors.New("factory failed")
				})
			},
			validate: func(t *testing.T, got map[string]*EventTracingAttr, err error) {
				if err == nil {
					t.Errorf("NewRegister() error=nil, want non-nil")
				}
				if len(got) != 0 {
					t.Errorf("NewRegister() len=%d, want 0", len(got))
				}
			},
		},
		{
			name:        "nil event",
			blackListed: nil,
			setup: func() {
				RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
					return nil, nil
				})
			},
			validate: func(t *testing.T, got map[string]*EventTracingAttr, err error) {
				if !errors.Is(err, ErrInvalidTracer) {
					t.Errorf("NewRegister() error = %v, want ErrInvalidTracer", err)
				}
				if len(got) != 0 {
					t.Errorf("len(NewRegister()) = %d, want 0", len(got))
				}
			},
		},
		{
			name:        "nil factory",
			blackListed: nil,
			setup: func() {
				RegisterEventTracing("trace-2026", nil)
			},
			validate: func(t *testing.T, got map[string]*EventTracingAttr, err error) {
				if !errors.Is(err, ErrInvalidTracer) {
					t.Errorf("NewRegister() error = %v, want ErrInvalidTracer", err)
				}
				if len(got) != 0 {
					t.Errorf("len(NewRegister()) = %d, want 0", len(got))
				}
			},
		},
		{
			name:        "invalid flag",
			blackListed: nil,
			setup: func() {
				RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
					return &EventTracingAttr{Flag: 0, Interval: 1, TracingData: nil}, nil
				})
			},
			validate: func(t *testing.T, got map[string]*EventTracingAttr, err error) {
				if err == nil {
					t.Errorf("NewRegister() error=nil, want non-nil")
				}
				if len(got) != 0 {
					t.Errorf("NewRegister() len=%d, want 0", len(got))
				}
			},
		},
	}

	for i := range tests {
		t.Run(tests[i].name, func(t *testing.T) {
			resetRegisterState()
			tests[i].setup()

			got, err := NewRegister(WithBlacklist(tests[i].blackListed))
			tests[i].validate(t, got, err)
		})
	}
}

func TestNewRegisterSyncOnce(t *testing.T) {
	resetRegisterState()
	t.Cleanup(resetRegisterState)

	RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
		return &EventTracingAttr{Flag: FlagTracing, Interval: 1, TracingData: nil}, nil
	})
	first, err := NewRegister()
	if err != nil {
		t.Errorf("first NewRegister() error=%v", err)
	}
	if len(first) != 1 {
		t.Errorf("first NewRegister() len=%d, want 1", len(first))
	}

	RegisterEventTracing("trace-2027", func() (*EventTracingAttr, error) {
		return &EventTracingAttr{Flag: FlagTracing, Interval: 1, TracingData: nil}, nil
	})
	second, err := NewRegister()
	if err != nil {
		t.Errorf("second NewRegister() error=%v", err)
	}
	if len(second) != 1 {
		t.Errorf("second NewRegister() len=%d, want 1 due to sync.Once", len(second))
	}
	if _, ok := second["trace-2027"]; ok {
		t.Errorf("second NewRegister() should not include trace-2027 because map is initialized only once")
	}
}

func TestNewRegisterCachesInitializationError(t *testing.T) {
	resetRegisterState()
	t.Cleanup(resetRegisterState)

	callCount := 0
	RegisterEventTracing("failed", func() (*EventTracingAttr, error) {
		callCount++
		return nil, errors.New("factory failed")
	})

	_, firstErr := NewRegister(WithEnabledModules([]string{"failed"}))
	_, secondErr := NewRegister(WithEnabledModules([]string{"failed"}))
	if firstErr == nil || secondErr == nil {
		t.Fatalf(
			"NewRegister() errors = (%v, %v), want both non-nil",
			firstErr,
			secondErr,
		)
	}
	if firstErr.Error() != secondErr.Error() {
		t.Errorf(
			"NewRegister() second error = %q, want %q",
			secondErr,
			firstErr,
		)
	}
	if callCount != 1 {
		t.Errorf("registration factory calls = %d, want 1", callCount)
	}
}

func TestNewRegisterRejectsDifferentBlacklist(t *testing.T) {
	resetRegisterState()
	t.Cleanup(resetRegisterState)

	RegisterEventTracing("trace-2026", func() (*EventTracingAttr, error) {
		return &EventTracingAttr{
			Flag:        FlagMetric,
			TracingData: struct{}{},
		}, nil
	})

	if _, err := NewRegister(); err != nil {
		t.Fatalf("first NewRegister() error = %v, want nil", err)
	}
	if _, err := NewRegister(WithBlacklist([]string{"trace-2026"})); !errors.Is(err, ErrInvalidTracer) {
		t.Errorf("second NewRegister() error = %v, want ErrInvalidTracer", err)
	}
}

func TestEnabledModuleSelection(t *testing.T) {
	for _, enabled := range [][]string{nil, {}, {"first"}, {"first", "first"}} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			resetRegisterState()
			t.Cleanup(resetRegisterState)
			calls := map[string]int{}
			for _, name := range []string{"first", "second"} {
				RegisterEventTracing(name, func() (*EventTracingAttr, error) {
					calls[name]++
					return &EventTracingAttr{Flag: FlagMetric | FlagTracing}, nil
				})
			}
			got, err := NewRegister(WithBlacklist([]string{"first"}), WithEnabledModules(enabled))
			if err != nil {
				t.Fatal(err)
			}
			want := "second"
			if len(enabled) > 0 {
				want = "first"
			}
			if len(got) != 1 || got[want] == nil || calls[want] != 1 || len(calls) != 1 {
				t.Fatalf("registrations = %v, calls = %v, want only %s", got, calls, want)
			}
			for name, status := range EventTracingStatus() {
				if (status == statusActive) != (name == want) {
					t.Errorf("status[%s] = %s", name, status)
				}
			}
		})
	}
}

func TestEnabledModulesRejectUnknownBeforeInitialization(t *testing.T) {
	for _, unknown := range []string{"", "missing", "FIRST", "first ", "*"} {
		t.Run(unknown, func(t *testing.T) {
			resetRegisterState()
			t.Cleanup(resetRegisterState)
			calls := 0
			RegisterEventTracing("first", func() (*EventTracingAttr, error) {
				calls++
				return &EventTracingAttr{Flag: FlagMetric}, nil
			})
			_, err := NewRegister(WithEnabledModules([]string{"first", unknown}))
			if !errors.Is(err, ErrInvalidTracer) || calls != 0 {
				t.Fatalf("error = %v, factory calls = %d, want invalid selection before initialization", err, calls)
			}
			if _, err := NewRegister(WithEnabledModules([]string{"first"})); err != nil || calls != 1 {
				t.Fatalf("corrected selection: error = %v, calls = %d", err, calls)
			}
		})
	}
}

func TestEnabledModulesReuseImmutableSelection(t *testing.T) {
	resetRegisterState()
	t.Cleanup(resetRegisterState)
	calls := 0
	for _, name := range []string{"first", "second"} {
		RegisterEventTracing(name, func() (*EventTracingAttr, error) {
			calls++
			return &EventTracingAttr{
				Flag:        FlagMetric,
				TracingData: new(int),
			}, nil
		})
	}
	names := []string{"second", "first", "first"}
	option := WithEnabledModules(names)
	names[0] = "missing"
	first, err := NewRegister(option, WithBlacklist([]string{"first"}))
	if err != nil || len(first) != 2 {
		t.Fatalf("first registration = %v, error = %v", first, err)
	}
	instance := first["first"].TracingData
	first["first"].Flag = 0
	for _, opts := range [][]Option{
		{option},
		{WithBlacklist([]string{"second"}), WithEnabledModules([]string{"first", "second"})},
		{WithEnabledModules([]string{"second"}), WithEnabledModules([]string{"second", "first"})},
	} {
		got, err := NewRegister(opts...)
		if err != nil || len(got) != 2 || got["first"].Flag != FlagMetric || got["first"].TracingData != instance || calls != 2 {
			t.Fatalf("cached registration = %v, error = %v, factory calls = %d", got, err, calls)
		}
	}
	if _, err := NewRegister(WithEnabledModules([]string{"first"})); !errors.Is(err, ErrInvalidTracer) {
		t.Fatalf("different selection error = %v", err)
	}
	if _, err := NewRegister(); !errors.Is(err, ErrInvalidTracer) {
		t.Fatalf("different mode error = %v", err)
	}
}

func TestBlacklistOptionCopiesAndOverrides(t *testing.T) {
	resetRegisterState()
	t.Cleanup(resetRegisterState)
	RegisterEventTracing("first", nil)
	names := []string{"first"}
	option := WithBlacklist(names)
	names[0] = "missing"
	got, err := NewRegister(WithBlacklist([]string{"missing"}), option)
	if err != nil || len(got) != 0 {
		t.Fatalf("registration = %v, error = %v, want first factory excluded", got, err)
	}
}
