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

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

static uintptr_t libraryPC(const char *path) {
	void *lib = dlopen(path, RTLD_NOW | RTLD_LOCAL);
	if (lib == NULL) {
		fprintf(stderr, "dlopen %s: %s\n", path, dlerror());
		return 0;
	}
	dlerror();
	void *pc = dlsym(lib, "fixture_lib");
	const char *error = dlerror();
	if (error != NULL) {
		fprintf(stderr, "dlsym fixture_lib: %s\n", error);
		return 0;
	}
	// Keep the DSO mapped while the parent resolves this PC.
	return (uintptr_t)pc;
}
*/
import "C"

import (
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"unsafe"
)

//go:noinline
func anchor(value int) int {
	return value + 1
}

func main() {
	pc := reflect.ValueOf(anchor).Pointer()
	fn := runtime.FuncForPC(pc)
	file, line := fn.FileLine(pc)
	_, nextLine := fn.FileLine(pc + 1)
	fmt.Printf("%#x %s %s %d %d", pc, fn.Name(), file, line, nextLine)
	if len(os.Args) > 1 {
		path := C.CString(os.Args[1])
		libPC := C.libraryPC(path)
		C.free(unsafe.Pointer(path))
		if libPC == 0 {
			os.Exit(1)
		}
		fmt.Printf(" %#x", uint64(libPC))
	}
	fmt.Println()

	// Keep the sampled image alive until its parent has resolved both PCs.
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
