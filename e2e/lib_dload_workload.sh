#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Manage one isolated bamai instance and its D-state workload.
set -euo pipefail

dload_blocked() {
	dload_snapshot "${dload_work}/blocked.json" || return 1
	jq -e '.stats.nr_uninterruptible == 4
		and ([.tasks[] | select(.state == "D")] | length == 4 and all(.[]; .stack | length > 0))' \
		"${dload_work}/blocked.json" > /dev/null
}

dload_complete() {
	kubectl --request-timeout=5s logs -n "${DLOAD_NS}" "${dload_pod}" > "${dload_work}/pod.log" || return 1
	grep -Fxq 'complete' "${dload_work}/pod.log"
}

dload_workers_gone() {
	local tid
	while read -r tid; do
		[[ ! -d /proc/${tid} ]] || return 1
	done < <(jq -r '.tasks[] | select(.state == "D") | .tid' "${dload_work}/blocked.json")
}

dload_reference_stop() {
	if [[ -n ${dload_reference_pid} ]]; then
		kill -TERM "${dload_reference_pid}" 2> /dev/null || true
		wait "${dload_reference_pid}" 2> /dev/null || true
		dload_reference_pid=""
	fi
}

dload_start() {
	integration_huatuo_bamai_start write_config_bamai_dload_autotracing --region e2e
	wait_until 10 0.5 assert_dload_status || fatal "dload lifecycle metrics are incorrect"
}

assert_dload_status() {
	local enabled=1
	[[ ${dload_disabled} != true ]] || enabled=0
	assert_cpu_tracing_status dload "${enabled}"
}

assert_dload_query() {
	local enabled=1
	[[ ${dload_disabled} != true ]] || enabled=0
	assert_cpu_tracing_metrics dload "${enabled}" "$1"
}

dload_concurrent_status() {
	cpu_metrics_query_batch "${dload_work}" 3 3 assert_dload_query \
		|| fatal "concurrent dload metrics queries failed; inspect ${dload_work}"
	cpu_metrics_read "${dload_work}/metrics.json"
}

assert_dload_logs() {
	local log_file="${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
	local expected='creation is not yet reflected by kubelet|msg="lost BPF perf event samples".*func="internal/pod[.]cgroupCssEventSyncHandler[.]func1"'
	assert_huatuo_bamai_log_clean || return 1

	# Shutdown can cancel a snapshot before it reaches storage.
	expected+='|msg="dload profile publication failed".*profile_error="context canceled"'
	local reject_index=""
	if [[ -n ${DLOAD_REJECTING_INDEX:-} && ${dload_index} == "${DLOAD_REJECTING_INDEX}" ]]; then
		reject_index=${DLOAD_REJECTING_INDEX}
		expected+='|msg="dload profile publication failed"|profiling_store_service: handler:.*(mapper_parsing_exception|document_parsing_exception)'
	fi

	# Toolstream reports failed commits with the service and task ID.
	# Only the deliberate profile_data mapping rejection is expected.
	scan_bamai_test_warnings filter "${log_file}" | awk -v expected="$expected" -v reject="$reject_index" '
		reject != "" && /msg="service=profiling_store_service task_id=[^ ]+:/ &&
			index($0, ": elasticsearch save document " reject ": status 400:") &&
			/(mapper_parsing_exception|document_parsing_exception)/ && index($0, "field [profile_data]") { next }
		/level="?warn|"level":"warn"/ && $0 !~ expected {
			print > "/dev/stderr"
			unexpected = 1
		}
		END { exit unexpected ? 1 : 0 }
	' || return 1
}

dload_stop() {
	assert_huatuo_bamai_shutdown_with_signal "${1:-TERM}"
	assert_dload_logs || fatal "dload daemon logged an unexpected failure"
}

dload_case_cleanup() {
	local status=$1
	trap - EXIT
	if [[ ${status} -ne 0 ]]; then
		# Preserve blocked tasks before releasing IO or deleting the Pod.
		if [[ -n ${dload_cgroup:-} ]]; then
			timeout 5 "${SYSBENCH_BIN}" --loadavg sample --cgroup "${dload_cgroup}" \
				> "${HUATUO_BAMAI_TEST_TMPDIR}/tasks-failure.json" \
				2> "${HUATUO_BAMAI_TEST_TMPDIR}/tasks-failure.err" || true
		fi
		if [[ -n ${dload_pod:-} ]]; then
			kubectl --request-timeout=5s logs -n "${DLOAD_NS}" "${dload_pod}" \
				> "${HUATUO_BAMAI_TEST_TMPDIR}/pod-failure.log" 2>&1 || true
		fi
		kubectl --request-timeout=10s describe pod -n "${DLOAD_NS}" -l "${DLOAD_LABEL}" \
			> "${HUATUO_BAMAI_TEST_TMPDIR}/pods-failure.txt" 2>&1 || true
	fi
	cpu_metrics_stop_queries
	dload_delay 0 || status=1
	dload_reference_stop
	dload_delete_pods || status=1
	huatuo_bamai_stop || status=1
	if [[ ${status} -eq 0 && -f ${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log ]]; then
		assert_dload_logs || status=1
	fi
	exit "${status}"
}

dload_case_start() {
	local name=$1
	HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/${name}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	dload_reference_pid=""
	trap 'dload_case_cleanup "$?"' EXIT
	trap 'exit 143' TERM
	trap 'exit 130' INT
	log_info "dload case=${name} threshold=${dload_threshold} cooldown=${dload_cooldown} debug=${dload_debug}"
	dload_start
	dload_create_pod "${name}"
	# The idle shell can briefly enter D while vfork starts sleep.
	wait_until 5 0.2 dload_baseline_ready "${dload_work}/baseline.json" || {
		jq '{nr_uninterruptible: .stats.nr_uninterruptible, tasks: [.tasks[] | {tid, state}]}' \
			"${dload_work}/baseline.json" >&2
		fatal "container baseline did not settle within 5s; inspect ${dload_work}/baseline.json"
	}
}

assert_dload_idle() {
	dload_snapshot "${dload_work}/idle-sample.json" || return 1
	jq -e '.stats.nr_uninterruptible == 0' "${dload_work}/idle-sample.json" > /dev/null || return 1
	dload_local_events > "${dload_work}/baseline-events.json" || return 1
	jq -e 'length == 0' "${dload_work}/baseline-events.json" > /dev/null || return 1
	assert_dload_status
}

dload_observe_idle() {
	cpu_metrics_observe "$((dload_interval * 2))" 0.5 assert_dload_idle \
		|| fatal "idle container has D tasks, unexpected events or invalid lifecycle status"
}

dload_sample_workload() {
	timeout 25 "${SYSBENCH_BIN}" --loadavg sample --cgroup "${dload_cgroup}" --duration 18s \
		> "${dload_work}/samples.jsonl" 2> "${dload_work}/reference.err" &
	dload_reference_pid=$!
}

dload_block_workload() {
	dload_delay 1000
	dmsetup table "${DLOAD_DM}" > "${dload_work}/dm-table.txt"
	date -u '+%Y-%m-%dT%H:%M:%S.%NZ' > "${dload_work}/triggered-at.txt"
	touch "${dload_work}/go"
	wait_until 8 0.5 dload_blocked || fatal "direct IO did not produce four netlink-counted D tasks"
	dload_log_reference "${dload_work##*/}"
}

dload_finish_workload() {
	if [[ -n ${dload_reference_pid} ]]; then
		wait "${dload_reference_pid}" || fatal "reference sampling failed; inspect ${dload_work}/reference.err"
		dload_reference_pid=""
		jq -se 'any(.[]; .stats.nr_uninterruptible == 4 and ([.tasks[] | select(.state == "D")] | length == 4))' \
			"${dload_work}/samples.jsonl" > /dev/null || fatal "reference never observed four D tasks"
	fi
	# EMA can stay above the threshold after delayed reads are released.
	dload_local_events > "${dload_work}/blocked-events.json"
	dload_delay 0
	touch "${dload_work}/stop"
	wait_until 10 0.5 dload_complete \
		|| fatal "stress-ng workload did not stop successfully; inspect ${dload_work}/pod.log and ${HUATUO_BAMAI_TEST_TMPDIR}/tasks-failure.json"
	dload_workers_gone || fatal "stress-ng worker remains after workload completion"
	assert_dload_status || fatal "dload lifecycle metrics changed after workload completion"
	dload_stop
}
