#include "vmlinux.h"

#include <bpf/bpf_core_read.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>

#include "abi/runqueue_lat_types.h"
#include "bpf_common.h"
#include "bpf_sched.h"

/* Group counters by task_group address in the default build. */
#define RUNQLAT_USE_TASK_GROUP

#define TASK_RUNNING 0

char __license[] SEC("license") = "Dual MIT/GPL";

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__type(key, u32);
	__type(value, u64);
	/* The loader adds a running-task slot per possible CPU. */
	__uint(max_entries, 10000);
} runnable_at_ns SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_HASH);
#ifdef RUNQLAT_USE_TASK_GROUP
	__type(key, u64);
#else
	__type(key, u32);
#endif
	__type(value, struct runqueue_lat_counters);
	__uint(max_entries, 10000);
} runqlat_groups SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__type(key, u32);
	__type(value, struct runqueue_lat_counters);
	/* Index zero holds the host counters for each CPU. */
	__uint(max_entries, 1);
} runqlat_host SEC(".maps");

static __always_inline void record_runnable_switch_out(u32 tid, u64 now_ns)
{
	u64 *runnable_slot = bpf_map_lookup_elem(&runnable_at_ns, &tid);

	if (runnable_slot)
		*runnable_slot = now_ns;
	else
		bpf_map_update_elem(&runnable_at_ns, &tid, &now_ns,
				    COMPAT_BPF_ANY);
}

static int record_wakeup(u32 tid)
{
	u64 now_ns;

	if (tid == 0)
		return 0;

	now_ns = bpf_ktime_get_ns();
	bpf_map_update_elem(&runnable_at_ns, &tid, &now_ns, COMPAT_BPF_ANY);

	return 0;
}

SEC("tracepoint/sched/sched_wakeup_new")
int sched_wakeup_new_entry(struct trace_event_raw_sched_wakeup_template *ctx)
{
	return record_wakeup(ctx->pid);
}

SEC("tracepoint/sched/sched_wakeup")
int sched_wakeup_entry(struct trace_event_raw_sched_wakeup_template *ctx)
{
	return record_wakeup(ctx->pid);
}

SEC("raw_tracepoint/sched_switch")
int sched_switch_entry(struct bpf_raw_tracepoint_args *ctx)
{
	u32 prev_tid, next_tid, host_index = 0;
	u64 *runnable_slot, wait_ns;
	bool is_voluntary;
	long state;
	struct runqueue_lat_counters *group_counters = NULL;
	struct runqueue_lat_counters *host_counters;

	// TP_PROTO(bool preempt, struct task_struct *prev, struct task_struct
	// *next)
	struct task_struct *prev = (struct task_struct *)ctx->args[1];
	struct task_struct *next = (struct task_struct *)ctx->args[2];

	u64 now_ns = bpf_ktime_get_ns();
#ifdef RUNQLAT_USE_TASK_GROUP
	u64 prev_group_key = (u64)BPF_CORE_READ(prev, sched_task_group);
#else
	u32 prev_group_key = BPF_CORE_READ(prev, nsproxy, pid_ns_for_children,
					   ns.inum);
#endif

	state = task_state(prev);

	/* sched_switch runs in the outgoing task before the context switch. */
	prev_tid = (u32)bpf_get_current_pid_tgid();
	if (state == TASK_RUNNING) {
		if (prev_tid != 0) {
			record_runnable_switch_out(prev_tid, now_ns);
		}
		is_voluntary = false;
	} else {
		/* Only a running task needs an empty reusable slot. */
		if (prev_tid) {
			runnable_slot = bpf_map_lookup_elem(&runnable_at_ns,
							    &prev_tid);
			if (runnable_slot && !*runnable_slot)
				bpf_map_delete_elem(&runnable_at_ns, &prev_tid);
		}
		is_voluntary = true;
	}

	/* A per-CPU array provides the host counters at index zero. */
	host_counters = bpf_map_lookup_elem(&runqlat_host, &host_index);
	if (!host_counters)
		return 0;

	/* An exiting task can have a zero group key after losing its nsproxy.
	 */
	if (prev_group_key && prev_tid) {
		group_counters = bpf_map_lookup_elem(&runqlat_groups,
						     &prev_group_key);
		if (!group_counters) {
			struct runqueue_lat_counters zero_counters = {};
			bpf_map_update_elem(&runqlat_groups, &prev_group_key,
					    &zero_counters, COMPAT_BPF_NOEXIST);
			group_counters = bpf_map_lookup_elem(&runqlat_groups,
							     &prev_group_key);
			if (!group_counters)
				return 0;
		}

		if (is_voluntary) {
			group_counters->voluntary_switches++;
			host_counters->voluntary_switches++;
		} else {
			group_counters->involuntary_switches++;
			host_counters->involuntary_switches++;
		}
	}

	next_tid = BPF_CORE_READ(next, pid);
	// ignore idle
	if (next_tid == 0)
		return 0;

	runnable_slot = bpf_map_lookup_elem(&runnable_at_ns, &next_tid);
	if (!runnable_slot || !*runnable_slot)
		return 0;

	wait_ns = now_ns - *runnable_slot;
	/* Keep the slot for the next runnable switch-out on any CPU. */
	*runnable_slot = 0;

#ifdef RUNQLAT_USE_TASK_GROUP
	u64 next_group_key = (u64)BPF_CORE_READ(next, sched_task_group);
#else
	u32 next_group_key = BPF_CORE_READ(next, nsproxy, pid_ns_for_children,
					   ns.inum);
#endif

	if (next_group_key) {
		/* A same-group switch can reuse the per-CPU counters. */
		if (!group_counters || next_group_key != prev_group_key)
			group_counters = bpf_map_lookup_elem(&runqlat_groups,
							     &next_group_key);
		if (!group_counters) {
			struct runqueue_lat_counters zero_counters = {};
			bpf_map_update_elem(&runqlat_groups, &next_group_key,
					    &zero_counters, COMPAT_BPF_NOEXIST);
			group_counters = bpf_map_lookup_elem(&runqlat_groups,
							     &next_group_key);
			if (!group_counters)
				return 0;
		}

		if (wait_ns < 10 * NSEC_PER_MSEC) {
			group_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_LT_10_MS]++;
			host_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_LT_10_MS]++;
		} else if (wait_ns < 20 * NSEC_PER_MSEC) {
			group_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_10_TO_20_MS]++;
			host_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_10_TO_20_MS]++;
		} else if (wait_ns < 50 * NSEC_PER_MSEC) {
			group_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_20_TO_50_MS]++;
			host_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_20_TO_50_MS]++;
		} else {
			group_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_GE_50_MS]++;
			host_counters->wait_buckets
				[RUNQUEUE_LAT_WAIT_GE_50_MS]++;
		}
	}

	return 0;
}

SEC("raw_tracepoint/sched_process_exit")
int sched_process_exit_entry(struct bpf_raw_tracepoint_args *ctx)
{
	u32 tid;

	// TP_PROTO(struct task_struct *tsk)
	struct task_struct *task = (struct task_struct *)ctx->args[0];

	tid = BPF_CORE_READ(task, pid);
	/* A woken task can exit before it is scheduled again. */
	if (bpf_map_lookup_elem(&runnable_at_ns, &tid)) {
		bpf_map_delete_elem(&runnable_at_ns, &tid);
	}

	return 0;
}

#ifdef RUNQLAT_USE_TASK_GROUP
// When cgroup is removed, the record should be deleted.
SEC("kprobe/free_fair_sched_group")
int free_fair_sched_group_entry(struct pt_regs *ctx)
{
	struct task_group *tg = (void *)PT_REGS_PARM1(ctx);
	struct runqueue_lat_counters *group_counters;

	group_counters = bpf_map_lookup_elem(&runqlat_groups, &tg);
	if (group_counters)
		bpf_map_delete_elem(&runqlat_groups, &tg);

	return 0;
}
#else
// When PID namespace is destroyed, the record should be deleted.
SEC("kprobe/destroy_pid_namespace")
int destroy_pid_namespace_entry(struct pt_regs *ctx)
{
	struct pid_namespace *ns = (void *)PT_REGS_PARM1(ctx);
	struct runqueue_lat_counters *group_counters;

	// ns->ns.inum
	u32 pidns_inum = BPF_CORE_READ(ns, ns.inum);
	group_counters = bpf_map_lookup_elem(&runqlat_groups, &pidns_inum);
	if (group_counters)
		bpf_map_delete_elem(&runqlat_groups, &pidns_inum);

	return 0;
}
#endif
