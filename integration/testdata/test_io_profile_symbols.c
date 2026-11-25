// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

/* Issue one write, then exit while the capture window is still open. */
#include <fcntl.h>
#include <unistd.h>

static __attribute__((noinline)) ssize_t io_symbol_fixture_pwrite(int fd)
{
	static const char data[19];

	return pwrite(fd, data, sizeof(data), 0);
}

/* The libc syscall wrapper may not maintain its own frame pointer. */
static __attribute__((noinline)) ssize_t io_symbol_fixture_write(int fd)
{
	return io_symbol_fixture_pwrite(fd);
}

int main(int argc, char **argv)
{
	int fd;
	ssize_t written;

	if (argc != 2)
		return 1;

	fd = open(argv[1], O_CREAT | O_WRONLY | O_TRUNC, 0600);
	if (fd < 0)
		return 1;

	written = io_symbol_fixture_write(fd);
	if (close(fd) < 0 || written != 19)
		return 1;

	sleep(1);
	return 0;
}
