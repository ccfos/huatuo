// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

#include <sys/syscall.h>
#include <unistd.h>

/* glibc can share one syscall instruction across read, write and pwrite.
 * Use syscall() for a distinct user IP even without frame pointers.
 */
int io_profile_write(int fd, const char *data, int size)
{
	return syscall(SYS_write, fd, data, size);
}

int io_profile_read(int fd, char *data, int size)
{
	return syscall(SYS_read, fd, data, size);
}
