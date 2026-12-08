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

# Each phase runs in a subshell to isolate daemon settings and cleanup.
set -euo pipefail

dload_start() {
	integration_huatuo_bamai_start write_config_bamai_dload_autotracing --region e2e
	wait_until 10 0.5 dload_status || fatal "dload lifecycle metrics are incorrect"
}

dload_stop() {
	assert_huatuo_bamai_shutdown_with_signal TERM
	assert_dload_logs
}

assert_dload_invalid_config() (
	local name=$1 expected=$2 status=0
	HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/invalid-${name}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	case ${name} in
	interval) dload_interval=-1 ;;
	threshold) dload_threshold=-1 ;;
	cooldown) dload_cooldown=-1 ;;
	esac
	write_config_bamai_dload_autotracing > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
	timeout 15 "${HUATUO_BAMAI_BIN}" --region e2e --disable-kubelet \
		--config-dir "${HUATUO_BAMAI_TEST_TMPDIR}" --config bamai.conf \
		> "${HUATUO_BAMAI_TEST_TMPDIR}/expected-error.log" 2>&1 || status=$?
	((status != 0 && status != 124 && status != 137)) || fatal "${name}: invalid config did not fail promptly"
	grep -Fq "${expected}" "${HUATUO_BAMAI_TEST_TMPDIR}/expected-error.log" \
		|| fatal "${name}: missing expected configuration error: ${expected}"
	log_info "dload: rejected negative ${name}"
)

dload_unsupported_logged() {
	grep -Fq 'skipping dload tracing because cgroup v2 lacks load statistics' \
		"${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
}

assert_dload_unsupported() {
	[[ ! -s ${HUATUO_BAMAI_TEST_TMPDIR}/events/dload ]] && dload_status
}

dload_run_case() (
	local name=$1 issue=none pid started_ms old_id
	HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/${name}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	dload_reference_pid=""
	trap dload_case_cleanup EXIT
	trap 'exit 143' TERM
	trap 'exit 130' INT
	dload_threshold=1 dload_cooldown=2 dload_debug=false dload_disabled=false dload_issues='[]'
	case ${name} in
	high-threshold) dload_threshold=8 ;;
	cooldown | restart | kill-recovery) dload_cooldown=60 ;;
	debug)
		dload_threshold=8 dload_cooldown=60 dload_debug=true
		dload_issues=${DLOAD_FIXTURE_ISSUES}
		;;
	classified)
		dload_threshold=0 dload_cooldown=0
		dload_issues=${DLOAD_FIXTURE_ISSUES}
		issue=e2e-dload
		;;
	disabled) dload_disabled=true ;;
	esac
	log_info "dload phase=${name} threshold=${dload_threshold} cooldown=${dload_cooldown} debug=${dload_debug}"
	dload_start
	dload_create_pod "${name}"
	# The idle shell can briefly enter D while vfork starts sleep.
	wait_until 5 0.2 dload_baseline_ready "${dload_work}/baseline.json" || {
		jq '{nr_uninterruptible: .stats.nr_uninterruptible, tasks: [.tasks[] | {tid, state}]}' \
			"${dload_work}/baseline.json" >&2
		fatal "container baseline did not settle within 5s; inspect ${dload_work}/baseline.json"
	}
	if [[ ${name} == debug ]]; then
		wait_until 30 0.5 dload_local_ready || fatal "debug mode did not save any container event"
		wait_until 30 0.5 dload_remote_ready || fatal "debug events were not uploaded while bamai was running"
		wait_until 20 0.5 dload_debug_ready \
			|| fatal "debug mode did not bypass threshold/cooldown; inspect ${dload_work}/debug-check.err"
		dload_snapshot "${dload_work}/idle-after.json"
		assert_dload_debug_idle "${dload_work}/idle-after.json"
		dload_concurrent_status
		dload_status
		dload_stop
		assert_dload_storage "${name}"
		assert_dload_events none
		dload_debug_ready || fatal "saved debug events did not bypass threshold/cooldown; inspect ${dload_work}/debug-check.err"
		return
	fi
	cpu_metrics_observe "$((dload_interval * 2))" 0.5 assert_dload_idle \
		|| fatal "idle container has D tasks, unexpected events or invalid lifecycle status"
	timeout 25 "${SYSBENCH_BIN}" --loadavg sample --cgroup "${dload_cgroup}" --duration 18s \
		> "${dload_work}/samples.jsonl" 2> "${dload_work}/reference.err" &
	dload_reference_pid=$!
	dload_delay 1000
	dmsetup table "${DLOAD_DM}" > "${dload_work}/dm-table.txt"
	date -u '+%Y-%m-%dT%H:%M:%S.%NZ' > "${dload_work}/triggered-at.txt"
	touch "${dload_work}/go"
	wait_until 8 0.5 dload_blocked || fatal "direct IO did not produce four netlink-counted D tasks"
	dload_log_reference "${name}"
	if [[ ${name} != high-threshold && ${name} != disabled ]]; then
		wait_until 20 0.5 dload_local_ready || fatal "D tasks did not trigger dload"
		wait_until 30 0.5 dload_remote_ready || fatal "dload events were not uploaded while bamai was running"
	fi
	dload_concurrent_status
	if [[ ${name} == restart || ${name} == kill-recovery ]]; then
		cp "${dload_work}/remote.json" "${dload_work}/before-restart.json"
		pid=$(< "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid")
		if [[ ${name} == kill-recovery ]]; then
			kill -KILL "${pid}"
			if wait "${pid}"; then fatal "SIGKILL did not terminate bamai"; else
				[[ $? -eq 137 ]] || fatal "bamai did not exit from SIGKILL"
			fi
			huatuo_bamai_stop
			assert_dload_logs
		else
			dload_stop
		fi
		cp "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "${HUATUO_BAMAI_TEST_TMPDIR}/before-restart.log"
		dload_start
		wait_until 20 0.5 dload_new_remote_event || fatal "restarted bamai did not resume dload uploads"
		jq -e --slurpfile before "${dload_work}/before-restart.json" \
			'($before[0] | map(.tracer_id)) - map(.tracer_id) | length == 0' \
			"${dload_work}/remote.json" > /dev/null || fatal "restart lost previously uploaded events"
	fi
	if [[ ${name} == pod-lifecycle ]]; then
		dload_reference_stop
		dload_blocked || fatal "stress-ng workers were no longer blocked before Pod deletion"
		dload_local_events > "${dload_work}/blocked-events.json"
		old_id=${dload_id}
		cp "${dload_work}/remote.json" "${dload_work}/before-delete.json"
		started_ms=$(date +%s%3N)
		kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" "${dload_pod}" --timeout=20s \
			> "${dload_work}/delete.log" 2>&1
		printf 'deletion_elapsed_ms=%s\n' "$(($(date +%s%3N) - started_ms))" | tee "${dload_work}/deletion.txt"
		dload_workers_gone || fatal "stress-ng worker survived Pod deletion"
		assert_huatuo_bamai_containers_absent 'deleted dload container' "${old_id}"
		dload_delay 0
		assert_dload_storage "${name}"
		assert_dload_events none
		dload_create_pod replacement
		[[ ${dload_id} != "${old_id}" ]] || fatal "replacement Pod reused the old container ID"
		dload_delay 1000
		touch "${dload_work}/go"
		wait_until 8 0.5 dload_blocked || fatal "replacement stress-ng workers did not block"
		dload_log_reference "${name}"
		wait_until 20 0.5 dload_local_ready || fatal "replacement container did not trigger dload"
		wait_until 30 0.5 dload_remote_ready || fatal "replacement event did not reach ES"
	fi
	if [[ -n ${dload_reference_pid} ]]; then
		wait "${dload_reference_pid}" || fatal "reference sampling failed; inspect reference.err"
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
	dload_status
	dload_stop
	assert_dload_storage "${name}"
	case ${name} in
	high-threshold | disabled)
		assert_dload_event_count "${name}" 0
		;;
	cooldown)
		assert_dload_event_count "${name}" 1
		assert_dload_events "${issue}"
		;;
	*) assert_dload_events "${issue}" ;;
	esac
)
