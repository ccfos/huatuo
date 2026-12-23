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

package profile

import (
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ccfos/huatuo/internal/profiling/oncpu"
	"github.com/ccfos/huatuo/internal/timeutil"
)

// CaptureClock records the outer bounds of native sampling. The collector
// calls Begin before the first attach attempt and End after detach. The
// recording worker reads the result only after the final batch channel closes.
type CaptureClock struct {
	start, end       uint64
	startErr, endErr error
	clocks           []oncpu.ClockSnapshot
	stop, done       chan struct{}
}

func (c *CaptureClock) Begin() {
	c.start, c.startErr = c.sample()
	c.stop, c.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(c.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_, _ = c.sample()
			case <-c.stop:
				return
			}
		}
	}()
}

func (c *CaptureClock) stopSampling() {
	if c.stop != nil {
		close(c.stop)
		<-c.done
		c.stop = nil
	}
}

func (c *CaptureClock) End() {
	c.stopSampling()
	c.end, c.endErr = c.sample()
}

// Failed wall-clock reads cannot invalidate a usable monotonic timestamp.
func (c *CaptureClock) sample() (uint64, error) {
	var before, after unix.Timespec
	beforeErr := unix.ClockGettime(unix.CLOCK_REALTIME, &before)
	ns, err := timeutil.MonotonicNowNS()
	afterErr := unix.ClockGettime(unix.CLOCK_REALTIME, &after)
	if err == nil && beforeErr == nil && afterErr == nil &&
		(len(c.clocks) == 0 || ns > c.clocks[len(c.clocks)-1].MonotonicNS) {
		c.clocks = append(c.clocks, oncpu.ClockSnapshot{
			MonotonicNS: ns, RealtimeBeforeNS: uint64(before.Nano()), RealtimeAfterNS: uint64(after.Nano()),
		})
	}
	return ns, err
}

func recordingIdentity(taskID string) (*oncpu.Metadata, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return nil, err
	}
	return &oncpu.Metadata{TaskID: taskID, HostID: host, BootID: strings.TrimSpace(string(boot))}, nil
}
