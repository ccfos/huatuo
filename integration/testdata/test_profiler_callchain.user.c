// Copyright 2026 The HuaTuo Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// The profiler runs the hot loop. Symbol tests build the same source as
// shared libraries or a process that reports exact PCs and waits for EOF.
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <time.h>
#include <unistd.h>

#if defined(FIXTURE_INLINE)
static __attribute__((always_inline)) inline int inline_leaf(int value)
{
	/* Let nm locate the same instruction independently of the loader. */
	__asm__ volatile(".globl inline_fixture_pc\ninline_fixture_pc: nop" : "+r"(value));
	return value + 1;
}

static __attribute__((always_inline)) inline int inline_middle(int value)
{
	return inline_leaf(value) + 2;
}

__attribute__((noinline)) int inline_outer(int value)
{
	return inline_middle(value) + 3;
}
#elif defined(FIXTURE_LIB)
int fixture_lib(int value)
{
	return value + 1;
}

// Reporting at load time also works with the pure Go workload.
static __attribute__((constructor)) void report_library_pc(void)
{
	printf("%p ", (void *)fixture_lib);
	fflush(stdout);
}
#else
// Prevent merge/specialization so the stack walker sees the source-level chain.
#define KEEP_FRAME __attribute__((noinline, noclone))

// Defeats dead-store elimination; without it -O2 would collapse f3 to a no-op
// and the profiler would sample only main / kernel frames.
static volatile unsigned long sink;

// Only the source-line test needs a logical frame inside the sampled f3.
#ifdef PROFILE_INLINE
static __attribute__((always_inline)) inline void hot_loop(unsigned long iters)
#else
static KEEP_FRAME void f3(unsigned long iters)
#endif
{
	unsigned long acc = 0;
	for (unsigned long i = 0; i < iters; i++) {
		acc += i * 2654435761UL;
	}
	sink += acc;
}

#ifdef PROFILE_INLINE
static KEEP_FRAME void f3(unsigned long iters)
{
	hot_loop(iters);
}
#endif

#ifdef REPORT_PCS
int main(int argc, char **argv)
{
	void *libraries[3];
	void *inline_pc;

	if (argc != 4)
		return 1;
	/* Let the parent resolve the executable before these libraries exist. */
	printf("%p\n", (void *)f3);
	fflush(stdout);
	if (getchar() == EOF)
		return 1;
	/* The first two libraries each print their own fixture_lib address. */
	for (int i = 0; i < 3; i++) {
		libraries[i] = dlopen(argv[i + 1], RTLD_NOW | RTLD_LOCAL);
		if (!libraries[i]) {
			fprintf(stderr, "%s\n", dlerror());
			return 1;
		}
	}
	inline_pc = dlsym(libraries[2], "inline_fixture_pc");
	if (!inline_pc) {
		fprintf(stderr, "%s\n", dlerror());
		return 1;
	}
	printf("%p\n", inline_pc);
	fflush(stdout);
	while (getchar() != EOF)
		;
	for (int i = 2; i >= 0; i--)
		dlclose(libraries[i]);
	return 0;
}
#else
static KEEP_FRAME void f2(unsigned long iters) {
	f3(iters);
}

static KEEP_FRAME void f1(unsigned long iters) {
	f2(iters);
}

// CLOCK_MONOTONIC avoids wall-clock jumps that could cut the run short or
// hang it past the test timeout.
static double monotonic_seconds(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return (double)ts.tv_sec + (double)ts.tv_nsec / 1e9;
}

int main(void) {
	const double duration = 30.0;
	const unsigned long iters_per_call = 200000UL;
	const double deadline = monotonic_seconds() + duration;

	while (monotonic_seconds() < deadline) {
		f1(iters_per_call);
	}

	return 0;
}
#endif /* REPORT_PCS */
#endif /* shared library or executable */
