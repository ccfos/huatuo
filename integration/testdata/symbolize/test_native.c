/* SPDX-License-Identifier: Apache-2.0 */
/* Copyright 2026 The HuaTuo Authors */

#ifdef FIXTURE_INLINE
static __attribute__((always_inline)) inline int inline_leaf(int value)
{
	/* A symbol at this instruction lets nm select the same PC independently. */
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
#else
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>

__attribute__((noinline)) int native_anchor(int value)
{
	return value + 2;
}

int main(int argc, char **argv)
{
	void *libraries[3], *entries[3];
	if (argc != 3 && argc != 4)
		return 1;
	for (int i = 0; i < argc - 1; ++i) {
		libraries[i] = dlopen(argv[i + 1], RTLD_NOW | RTLD_LOCAL);
		if (!libraries[i] || !(entries[i] = dlsym(libraries[i], i == 2 ? "inline_fixture_pc" : "fixture_lib"))) {
			fprintf(stderr, "%s\n", dlerror());
			return 1;
		}
	}
	printf("%p %p %p", (void *)&native_anchor, entries[0], entries[1]);
	if (argc == 4)
		printf(" %p", entries[2]);
	putchar('\n');
	fflush(stdout);
	while (getchar() != EOF) {}
	for (int i = argc - 2; i >= 0; --i)
		dlclose(libraries[i]);
	return 0;
}
#endif
