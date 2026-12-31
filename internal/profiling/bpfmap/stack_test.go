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

package bpfmap

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf"
)

type stackMapStub struct {
	bpf.BPF
	raw     []byte
	err     error
	mapID   uint32
	stackID uint32
}

func (s *stackMapStub) ReadMap(mapID uint32, key []byte) ([]byte, error) {
	s.mapID = mapID
	s.stackID = binary.LittleEndian.Uint32(key)
	return s.raw, s.err
}

func TestReadStackTrace(t *testing.T) {
	t.Parallel()
	raw := make([]byte, unix.PERF_MAX_STACK_DEPTH*8)
	var want [unix.PERF_MAX_STACK_DEPTH]uint64
	for i := range want {
		want[i] = uint64(i+1)<<32 | uint64(i)
		binary.LittleEndian.PutUint64(raw[i*8:], want[i])
	}
	readErr := errors.New("map read denied")
	for _, tt := range []struct {
		name    string
		id      uint32
		raw     []byte
		err     error
		wantErr error
	}{
		{
			name: "zero ID",
			raw:  raw,
		},
		{
			name: "positive ID",
			id:   42,
			raw:  raw,
		},
		{
			name:    "missing ID",
			wantErr: ErrStackNotFound,
		},
		{
			name:    "missing map",
			err:     bpf.ErrMapNotFound,
			wantErr: bpf.ErrMapNotFound,
		},
		{
			name:    "backend failure",
			err:     readErr,
			wantErr: readErr,
		},
		{
			name:    "wrapped backend failure",
			err:     fmt.Errorf("lookup: %w", readErr),
			wantErr: readErr,
		},
		{
			name:    "empty value",
			raw:     []byte{},
			wantErr: ErrInvalidStackData,
		},
		{
			name:    "short value",
			raw:     raw[:len(raw)-1],
			wantErr: ErrInvalidStackData,
		},
		{
			name:    "oversized value",
			raw:     make([]byte, len(raw)+8),
			wantErr: ErrInvalidStackData,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			obj := &stackMapStub{
				raw: tt.raw,
				err: tt.err,
			}
			got, err := ReadStackTrace(obj, 7, tt.id)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if obj.mapID != 7 || obj.stackID != tt.id {
				t.Fatalf("lookup = (%d, %d), want (7, %d)", obj.mapID, obj.stackID, tt.id)
			}
			if tt.wantErr != nil {
				if got != ([unix.PERF_MAX_STACK_DEPTH]uint64{}) {
					t.Fatal("failed read returned partial stack")
				}
				return
			}
			if got != want {
				t.Fatalf("stack = %v, want %v", got, want)
			}
			// Returned frames must not alias a backend buffer reused on the next read.
			got[0] = 0
			if binary.LittleEndian.Uint64(raw) != want[0] {
				t.Fatal("stack aliases backend data")
			}
		})
	}
}

func TestStackFrames(t *testing.T) {
	t.Parallel()
	check := func(addresses []uint64, names, want []string) {
		t.Helper()
		got := []string{}
		for _, frame := range StackFrames(addresses, names) {
			got = append(got, frame.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("StackFrames(%x, %q) = %q, want %q", addresses, names, got, want)
		}
	}

	stack := []uint64{0x10, 0x20, 0, 0x40}
	check(stack, []string{"root", "unknown elf-load-fail"}, []string{"root", "0x10"})
	check(stack, nil, []string{"0x20", "0x10"})
	check(stack[:2], nil, []string{"0x20", "0x10"})
	check(stack[2:], nil, nil)
	check(
		[]uint64{1, 2, 3, 4},
		[]string{"", "unknown", "[unknown]/lib.so", "leaf"},
		[]string{"0x4", "0x3", "0x2", "leaf"},
	)
}

func TestReadUint64(t *testing.T) {
	t.Parallel()
	raw := make([]byte, 8)
	binary.LittleEndian.PutUint64(raw, 42)
	readErr := errors.New("map read denied")
	for _, tt := range []struct {
		name    string
		raw     []byte
		err     error
		want    uint64
		wantErr error
	}{
		{
			name: "present value",
			raw:  raw,
			want: 42,
		},
		{
			name: "missing key",
		},
		{
			name:    "missing map",
			err:     bpf.ErrMapNotFound,
			wantErr: bpf.ErrMapNotFound,
		},
		{
			name:    "backend failure",
			err:     readErr,
			wantErr: readErr,
		},
		{
			name:    "wrapped backend failure",
			err:     fmt.Errorf("lookup: %w", readErr),
			wantErr: readErr,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			obj := &stackMapStub{
				raw: tt.raw,
				err: tt.err,
			}
			got, err := ReadUint64(obj, 7, 1)
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Fatalf("ReadUint64() = (%d, %v), want (%d, %v)", got, err, tt.want, tt.wantErr)
			}
			if obj.mapID != 7 || obj.stackID != 1 {
				t.Fatalf("lookup = (%d, %d), want (7, 1)", obj.mapID, obj.stackID)
			}
		})
	}
}

func BenchmarkReadStackTrace(b *testing.B) {
	raw := make([]byte, unix.PERF_MAX_STACK_DEPTH*8)
	raw[0] = 1
	obj := &stackMapStub{raw: raw}
	b.ReportAllocs()
	for b.Loop() {
		stack, err := ReadStackTrace(obj, 7, 42)
		if err != nil || stack[0] != 1 {
			b.Fatalf("stack[0] = %d, error = %v", stack[0], err)
		}
	}
}
