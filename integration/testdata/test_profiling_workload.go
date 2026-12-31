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

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"syscall"
	"time"
)

var sink uint64

//go:noinline
func hotLoop() {
	for i := uint64(0); i < 1000000; i++ {
		sink += i * 2654435761
	}
	// Keep the sampled computation live without adding work to each iteration.
	runtime.KeepAlive(sink)
}

func main() {
	cpuWorker := flag.Bool("cpu-worker", false, "keep a CPU worker busy while pacing memory allocations")
	reportPC := flag.Bool("report-pc", false, "report the hot loop's address and source lines, then wait for EOF")
	flag.Parse()

	if *reportPC {
		pc := reflect.ValueOf(hotLoop).Pointer()
		fn := runtime.FuncForPC(pc)
		file, line := fn.FileLine(pc)
		_, nextLine := fn.FileLine(pc + 1)
		fmt.Printf("%#x %s %q %d %d\n", pc, fn.Name(), file, line, nextLine)
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			panic(err)
		}
		return
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if *cpuWorker {
		ready := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			hotLoop()
			close(ready)
			for ctx.Err() == nil {
				hotLoop()
			}
		}()
		defer func() { cancel(); <-done }()
		<-ready
	}
	fmt.Println("ready")

	// Keep live mappings so retained-memory snapshots have a stable target.
	var retained [16][]byte
	next := 0
	for ctx.Err() == nil {
		// Only the worker writes sink when enabled; memory pacing stays unchanged.
		if !*cpuWorker {
			hotLoop()
		}
		data, err := syscall.Mmap(
			-1,
			0,
			64*1024,
			syscall.PROT_READ|syscall.PROT_WRITE,
			syscall.MAP_PRIVATE|syscall.MAP_ANON,
		)
		if err != nil {
			panic(err)
		}
		// Pace page faults to keep functional sampling within CI capacity.
		for i := 0; i < len(data); i += 4096 {
			data[i] = 1
			time.Sleep(time.Millisecond)
		}
		if retained[next] != nil {
			if err := syscall.Munmap(retained[next]); err != nil {
				panic(err)
			}
		}
		retained[next] = data
		next = (next + 1) % len(retained)
	}
}
