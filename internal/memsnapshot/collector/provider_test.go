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

package collector

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ccfos/huatuo/internal/memsnapshot"
)

type providerFunc func(context.Context, memsnapshot.Request) (*memsnapshot.Snapshot, error)

func (f providerFunc) Snapshot(ctx context.Context, request memsnapshot.Request) (*memsnapshot.Snapshot, error) {
	return f(ctx, request)
}

func TestProvidersReturnContextErrors(t *testing.T) {
	for _, language := range []memsnapshot.Language{
		memsnapshot.LanguageGo, memsnapshot.LanguageJava, memsnapshot.LanguagePython,
	} {
		t.Run(string(language), func(t *testing.T) {
			p := newProvider(language)
			if p == nil {
				t.Fatal("runtime has no provider")
			}
			for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
				t.Run(want.Error(), func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					if errors.Is(want, context.DeadlineExceeded) {
						ctx, cancel = context.WithDeadline(t.Context(), time.Unix(1, 0))
						defer cancel()
					}
					result, err := p.Snapshot(ctx, memsnapshot.Request{})
					if result != nil || !errors.Is(err, want) {
						t.Fatalf("snapshot = %+v, %v, want no snapshot and %v", result, err, want)
					}
				})
			}
		})
	}
}

func TestSnapshotProviderResult(t *testing.T) {
	for _, test := range []struct {
		name   string
		status memsnapshot.Status
		reason string
	}{
		{name: "complete", status: memsnapshot.SnapshotStatusComplete},
		{name: "partial", status: memsnapshot.SnapshotStatusPartial},
		{name: "unsupported", status: memsnapshot.SnapshotStatusUnavailable, reason: "runtime is not supported"},
		{name: "read error", status: memsnapshot.SnapshotStatusFailed, reason: os.ErrPermission.Error()},
		{name: "panic", status: memsnapshot.SnapshotStatusFailed, reason: "runtime snapshot panic: broken reader"},
		{name: "panic with timeout", status: memsnapshot.SnapshotStatusFailed, reason: "runtime snapshot panic: broken reader"},
		{name: "timeout", status: memsnapshot.SnapshotStatusFailed, reason: context.DeadlineExceeded.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if test.name == "timeout" || test.name == "panic with timeout" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithDeadline(ctx, time.Unix(1, 0))
					defer cancel()
				}
				var p provider = providerFunc(func(context.Context, memsnapshot.Request) (*memsnapshot.Snapshot, error) {
					time.Sleep(1500 * time.Microsecond)
					switch test.name {
					case "read error":
						return nil, os.ErrPermission
					case "panic", "panic with timeout":
						panic("broken reader")
					}
					status := memsnapshot.SnapshotStatusComplete
					if test.name == "partial" {
						status = memsnapshot.SnapshotStatusPartial
					}
					return &memsnapshot.Snapshot{Status: status}, nil
				})
				if test.name == "unsupported" {
					p = nil
				}
				result := snapshotProvider(ctx, p, memsnapshot.ProcessInstanceID{}, 0)
				if result == nil || result.Status != test.status || !strings.Contains(result.StatusReason, test.reason) {
					t.Fatalf("snapshot = %+v; want status %s and reason containing %q", result, test.status, test.reason)
				}
				wantDurationMS := uint64(2)
				if test.name == "unsupported" {
					wantDurationMS = 0
				}
				if result.DurationMS != wantDurationMS {
					t.Fatalf("provider duration = %d ms, want %d ms", result.DurationMS, wantDurationMS)
				}
			})
		})
	}
}

func TestSnapshotProviderRequest(t *testing.T) {
	process := memsnapshot.ProcessInstanceID{TGID: 42, StartTimeTicks: 100}
	want := &memsnapshot.Snapshot{Status: memsnapshot.SnapshotStatusComplete}
	p := providerFunc(func(_ context.Context, request memsnapshot.Request) (*memsnapshot.Snapshot, error) {
		if request.Process != process || request.MaxMemoryObjectEntries != 7 {
			t.Fatalf("provider request = %+v; want selected identity and maximum memory object entries 7", request)
		}
		return want, nil
	})
	result := snapshotProvider(t.Context(), p, process, 7)
	if result != want {
		t.Fatalf("snapshot = %+v; want provider result", result)
	}
}

func TestSnapshotProviderDuration(t *testing.T) {
	for _, test := range []struct {
		name    string
		elapsed time.Duration
		want    uint64
	}{
		{
			name:    "zero",
			elapsed: 0,
			want:    0,
		},
		{
			name:    "sub millisecond",
			elapsed: time.Nanosecond,
			want:    1,
		},
		{
			name:    "one millisecond",
			elapsed: time.Millisecond,
			want:    1,
		},
		{
			name:    "round up",
			elapsed: time.Millisecond + time.Nanosecond,
			want:    2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := providerFunc(func(context.Context, memsnapshot.Request) (*memsnapshot.Snapshot, error) {
					time.Sleep(test.elapsed)
					// The collector owns timing even when a provider supplies a duration.
					return &memsnapshot.Snapshot{
						Status:     memsnapshot.SnapshotStatusComplete,
						DurationMS: 99,
					}, nil
				})
				snapshot := snapshotProvider(t.Context(), p, memsnapshot.ProcessInstanceID{}, 0)
				if snapshot.DurationMS != test.want {
					t.Fatalf("provider duration = %d ms, want %d ms", snapshot.DurationMS, test.want)
				}
			})
		})
	}
}
