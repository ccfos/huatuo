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

package bpf

import "context"

// BPF is safe for concurrent use. Close waits for in-flight operations.
// Resource access and attach methods started after Close return ErrClosed;
// Close and Detach remain idempotent.
type BPF interface {
	// Name returns the bpf name.
	Name() string

	// MapIDByName gets mapID by Name.
	MapIDByName(name string) uint32

	// ProgramIDByName returns the program ID for name.
	ProgramIDByName(name string) uint32

	// String returns the bpf string.
	String() string

	// Info gets bpf information.
	Info() (*Info, error)

	// Close the bpf bpf.
	Close() error

	// AttachWithOptions attaches programs with options.
	AttachWithOptions(opts []AttachOption) error

	// Attach the default programs.
	Attach() error

	// Detach all programs.
	Detach() error

	// DetachOnContextDone starts a watcher that detaches on cancellation.
	// Call once after attaching, only if consumers permit stopping production.
	// The returned cleanup triggers detachment, waits, and returns its result;
	// callers must invoke it before closing the object. Cleanup is safe to repeat
	// or call concurrently. Context cancellation alone does not imply completion.
	DetachOnContextDone(ctx context.Context) func() error

	// IsLoaded reports whether the BPF object is still loaded.
	IsLoaded() (bool, error)

	// EventPipe gets event-pipe and returns a PerfEventReader.
	EventPipe(ctx context.Context, mapID, perCPUBufSize uint32) (PerfEventReader, error)

	// EventPipeByName gets event-pipe by the mapName and returns a PerfEventReader.
	EventPipeByName(ctx context.Context, mapName string, perCPUBufSize uint32) (PerfEventReader, error)

	// RawEventPipe gets an optioned event-pipe for variable-size raw records.
	RawEventPipe(ctx context.Context, mapID uint32, opts PerfEventReaderOptions) (PerfEventRawReader, error)

	// RawEventPipeByName gets an optioned raw event-pipe by map name.
	RawEventPipeByName(ctx context.Context, mapName string, opts PerfEventReaderOptions) (PerfEventRawReader, error)

	// AttachAndEventPipe attaches and event-pipe and returns a PerfEventReader.
	AttachAndEventPipe(ctx context.Context, mapName string, perCPUBufSize uint32) (PerfEventReader, error)

	// ReadMap read the value content corresponding to a key from a map
	//
	// NOTICE: The content of the key needs to be converted to byte type, and the
	// obtained value is of byte type, which also needs to be converted to the
	// corresponding type.
	ReadMap(mapID uint32, key []byte) ([]byte, error)

	// WriteMapItems writes the value content corresponding to a key to a map.
	WriteMapItems(mapID uint32, items []MapItem) error

	// DeleteMapItems deletes multiple items from a BPF map by keys.
	DeleteMapItems(mapID uint32, keys [][]byte) error

	// DumpMap dump all the context of the map
	DumpMap(mapID uint32) ([]MapItem, error)

	// DumpMapByName dump all the context of the map.
	DumpMapByName(mapName string) ([]MapItem, error)
}

// SampledStack limits a fixed BPF stack array to the bytes returned by bpf_get_stack.
// Negative results are kernel error codes.
func SampledStack(pcs []uint64, byteCount int64) []uint64 {
	if byteCount <= 0 {
		return nil
	}
	return pcs[:min(int64(len(pcs)), byteCount/8)]
}
