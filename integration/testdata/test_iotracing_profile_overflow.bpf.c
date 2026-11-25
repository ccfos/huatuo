// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

/* Restrict admission to one fixture so real IO overflow counters are exact. */
#include "vmlinux.h"
#include "bpf_common.h"
#include "io_profile.h"

static __always_inline int
fixture_file_read_write_profile(struct kiocb *iocb, bool is_write, u64 start_ns,
				int device_match)
{
	if ((bpf_get_current_pid_tgid() >> 32) != IO_FIXTURE_TGID)
		return 0;
	return bpf_file_read_write_profile(iocb, is_write, start_ns, device_match);
}

#define bpf_file_read_write_profile fixture_file_read_write_profile
#include "../../bpf/iotracing.c"
