// Copyright 2026 The HuaTuo Authors.
// SPDX-License-Identifier: Apache-2.0

#include "vmlinux.h"

#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>

#include "bpf_common.h"

#ifdef IO_FIXTURE_SKIP_FIRST_RETURN
/* Syscall stack offsets can vary between writes. Model reuse of one slot
 * so the next entry can distinguish a missed return from a nested call.
 * On x86 the return probe observes SP after ret popped the return address.
 */
#if defined(__TARGET_ARCH_x86)
#define fixture_stack_pointer(ctx) \
	(__builtin_strcmp(__func__, "io_profile_return") == 0 ? sizeof(u64) : 0)
#else
#define fixture_stack_pointer(ctx) 0ULL
#endif
#else
static __always_inline u64 fixture_stack_pointer(struct pt_regs *ctx)
{
	return PT_REGS_SP(ctx);
}
#endif

/* Filter both sides of the file probes before they change the counters. */
#undef PT_REGS_SP
#define PT_REGS_SP(ctx) ({ \
	if ((bpf_get_current_pid_tgid() >> 32) != IO_FIXTURE_TGID) \
		return 0; \
	fixture_stack_pointer((ctx)); \
})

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
