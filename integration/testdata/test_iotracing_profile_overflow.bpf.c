// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

/* Restrict admission to one fixture so real IO overflow counters are exact. */
#include "vmlinux.h"
#include "bpf_common.h"
#include "io_profile.h"

static __always_inline int
fixture_file_read_write_profile(struct kiocb *iocb, bool is_write, u64 start_ns,
				int device_match,
				struct iotracing_profile_inflight_key *key)
{
	if ((key->pid_tgid >> 32) != IO_FIXTURE_TGID)
		return 0;
	return bpf_file_read_write_profile(iocb, is_write, start_ns, device_match, key);
}

#define bpf_file_read_write_profile fixture_file_read_write_profile

#ifdef IO_FIXTURE_SKIP_FIRST_RETURN
struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__type(key, u32);
	__type(value, u32);
	__uint(max_entries, 1);
} fixture_return_seen SEC(".maps");

static __always_inline s64 fixture_regs_return_value(struct pt_regs *ctx)
{
	return PT_REGS_RC(ctx);
}

static __always_inline bool fixture_skip_first_return(void)
{
	u64 target = ((u64)IO_FIXTURE_TGID << 32) | IO_FIXTURE_TGID;
	u32 key = 0;
	u32 *seen;

	if (bpf_get_current_pid_tgid() != target)
		return false;
	seen = bpf_map_lookup_elem(&fixture_return_seen, &key);
	if (!seen || *seen)
		return false;
	*seen = 1;
	return true;
}

/* Only io_profile_return reads this register in the included program. */
#undef PT_REGS_RC
#define PT_REGS_RC(ctx) ({ \
	if (fixture_skip_first_return()) \
		return 0; \
	fixture_regs_return_value((ctx)); \
})
#endif

#include "../../bpf/iotracing.c"
