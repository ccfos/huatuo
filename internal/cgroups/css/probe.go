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

package css

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/bpf"
	"github.com/ccfos/huatuo/internal/bpf/abi"
	"github.com/ccfos/huatuo/internal/cgroups"
	"github.com/ccfos/huatuo/internal/utils/bytesutil"
)

// ErrControllerUnavailable indicates that the leaf has no local state for this controller.
var ErrControllerUnavailable = errors.New("cgroup controller unavailable")

type Options struct {
	ObjectPath string
	OnRead     func(*abi.CgroupCSSEvent) error
}

// Probe owns a temporary object and one synchronous CSS request at a time.
type Probe struct {
	mu         sync.Mutex
	object     bpf.BPF
	reader     bpf.PerfEventRawReader
	subsystems map[int]string
	notifyFile string
	onRead     func(*abi.CgroupCSSEvent) error
}

func New(opts *Options) (*Probe, error) {
	ids, err := Subsystems()
	if err != nil {
		return nil, err
	}
	file, symbol := "cgroup.clone_children", "cgroup_clone_children_read"
	switch cgroups.CgroupMode() {
	case cgroups.Unified:
		file, symbol = "memory.current", "memory_current_read"
	case cgroups.Legacy, cgroups.Hybrid:
	default:
		return nil, errors.New("cannot resolve CSS on an unknown cgroup hierarchy")
	}
	source := bpf.FromFile("cgroup_css_sync.o")
	p := &Probe{subsystems: ids, notifyFile: file}
	if opts != nil {
		if opts.ObjectPath != "" {
			source = bpf.FromPath("cgroup_css_sync.o", opts.ObjectPath)
		}
		p.onRead = opts.OnRead
	}
	obj, err := bpf.LoadWithOptions(bpf.LoadOptions{ObjectSource: source})
	if err != nil {
		return nil, fmt.Errorf("load CSS sync probe: %w", err)
	}
	p.reader, err = obj.RawEventPipeByName(context.Background(), "cgroup_perf_events", bpf.PerfEventReaderOptions{
		PerCPUBufferBytes: bpf.DefaultPerfEventBufferBytes, WatermarkBytes: 1,
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open CSS perf reader: %w", err), obj.Close())
	}
	if err = obj.AttachWithOptions([]bpf.AttachOption{{ProgramName: "bpf_cgroup_subsys_state_prog", Symbol: symbol}}); err != nil {
		return nil, errors.Join(fmt.Errorf("attach CSS sync to %s: %w", symbol, err), p.reader.Close(), obj.Close())
	}
	p.object = obj
	return p, nil
}

func (p *Probe) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.object == nil {
		return nil
	}
	err := errors.Join(p.reader.Close(), p.object.Close())
	p.object = nil
	return err
}

// Path reads the requested controller state from the pinned cgroup directory.
func (p *Probe) Path(ctx context.Context, path, subsystem string) (ref cgroups.CSSRef, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err = ctx.Err(); err != nil {
		return ref, err
	}
	if p.object == nil {
		return ref, bpf.ErrClosed
	}
	dir, err := os.Open(path)
	if err != nil {
		return ref, err
	}
	defer dir.Close()
	id, err := cgroups.DirectoryID(dir)
	if err != nil {
		return ref, err
	}
	if p.notifyFile == "memory.current" {
		if err := checkController(dir, subsystem); err != nil {
			return ref, err
		}
	}
	// The opened file and the handle belong to the same directory even after a rename.
	fd, err := unix.Openat(int(dir.Fd()), p.notifyFile, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ref, fmt.Errorf("open %s for %s CSS in %q: %w", p.notifyFile, subsystem, path, err)
	}
	defer unix.Close(fd)
	var buf [32]byte
	if _, err = unix.Read(fd, buf[:]); err != nil {
		return ref, fmt.Errorf("read %s in %q: %w", p.notifyFile, path, err)
	}
	// The synchronous read has returned from the kprobe. Flush snapshots pending
	// records, including samples below the watermark on other CPUs.
	if err := p.reader.Flush(); err != nil {
		return ref, err
	}
	event, err := readUpdate(ctx, p.reader, filepath.Base(path), id)
	if err != nil {
		return ref, fmt.Errorf("read CSS for %q: %w", path, err)
	}
	for i, name := range p.subsystems {
		if name == subsystem && event.CSS[i] != 0 {
			ref = cgroups.CSSRef{CSSAddr: event.CSS[i], CgroupID: event.CgroupID}
			if p.onRead != nil {
				// Publish only the controller verified on this hierarchy.
				clear(event.CSS[:])
				event.CSS[i] = ref.CSSAddr
				if err := p.onRead(&event); err != nil {
					return cgroups.CSSRef{}, err
				}
			}
			return ref, nil
		}
	}
	return ref, fmt.Errorf("%s in %q: %w", subsystem, path, ErrControllerUnavailable)
}

func checkController(dir *os.File, subsystem string) error {
	fd, err := unix.Openat(int(dir.Fd()), "cgroup.controllers", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open cgroup.controllers in %q: %w", dir.Name(), err)
	}
	f := os.NewFile(uintptr(fd), "cgroup.controllers")
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if subsystem == "blkio" {
		subsystem = "io"
	}
	if !slices.Contains(strings.Fields(string(data)), subsystem) {
		return fmt.Errorf("%s in %q: %w", subsystem, dir.Name(), ErrControllerUnavailable)
	}
	return nil
}

func readUpdate(ctx context.Context, reader bpf.PerfEventRawReader, name string, id uint64) (abi.CgroupCSSEvent, error) {
	var matched abi.CgroupCSSEvent
	var rec bpf.PerfEventRawRecord
	var lost uint64
	for {
		err := reader.ReadRawInto(&rec)
		if errors.Is(err, bpf.ErrPerfEventReaderFlushed) {
			break
		}
		if err != nil {
			return matched, err
		}
		if rec.LostSamples != 0 {
			lost += rec.LostSamples
			continue
		}
		var event abi.CgroupCSSEvent
		if _, err := binary.Decode(rec.RawSample, binary.NativeEndian, &event); err != nil {
			return matched, err
		}
		if event.Operation == abi.CgroupCSSOperationUpdate && event.CgroupID == id && bytesutil.ToStr(event.KnodeName[:]) == name {
			matched = event
		}
	}
	if err := ctx.Err(); err != nil {
		return matched, err
	}
	if lost != 0 {
		return matched, &bpf.PerfEventSamplesLostError{Count: lost}
	}
	if matched.CgroupID == 0 {
		return matched, fmt.Errorf("no update for cgroup ID %#x and leaf %q", id, name)
	}
	return matched, nil
}
