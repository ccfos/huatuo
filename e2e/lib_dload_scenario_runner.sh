#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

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

dload_change_profile_refresh() {
	local interval=$1 result="${dload_work}/profile-refresh.json"
	storage_request "$result" -X PUT "${STORAGE_ADDR}/${dload_index}/_settings" \
		-H 'Content-Type: application/json' --data "{\"index\":{\"refresh_interval\":$interval}}" || return 1
	jq -e '.acknowledged == true' "$result" > /dev/null || return 1
}

dload_profile_index_count() {
	local result=$1
	storage_request "$result" "${STORAGE_ADDR}/${dload_index}/_stats/indexing" || return 1
	jq -er '._all.primaries.indexing.index_total | select(type == "number")' "$result"
}

dload_profile_waiting_for_refresh() {
	local baseline=$1 current
	# The single sampler must have selected this Pod before the index write counts.
	awk -v id="$dload_id" '
		index($0, "msg=\"dload threshold exceeded\"") &&
			index($0, "container_id=\"" id "\"") { found = 1; exit }
		END { exit !found }
	' "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" || return 1
	current=$(dload_profile_index_count "${dload_work}/pending-profile-index.json") || return 1
	((current > baseline)) || return 1
	dload_local_events > "${dload_work}/before-profile-ack.json" || return 1
	jq -e 'length == 0' "${dload_work}/before-profile-ack.json" > /dev/null
}

dload_case_cleanup() {
	local status=$?
	trap - EXIT
	if [[ $dload_refresh_paused == true ]]; then
		dload_change_profile_refresh null || status=1
	fi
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
	kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" -l "${DLOAD_LABEL}" \
		--ignore-not-found --timeout=30s || status=1
	huatuo_bamai_stop || status=1
	if [[ ${status} -eq 0 ]]; then
		assert_dload_logs || status=1
	fi
	exit "${status}"
}

dload_new_remote_event() {
	dload_remote_events || return 1
	jq -e --slurpfile before "${dload_work}/before-restart.json" '
		map(.tracer_id) - ($before[0] | map(.tracer_id)) | length > 0
	' "${dload_work}/remote.json" > /dev/null
}

assert_dload_idle() {
	dload_snapshot "${dload_work}/idle-sample.json" || return 1
	jq -e '.stats.nr_uninterruptible == 0' "${dload_work}/idle-sample.json" > /dev/null || return 1
	dload_local_events > "${dload_work}/baseline-events.json" || return 1
	jq -e 'length == 0' "${dload_work}/baseline-events.json" > /dev/null || return 1
	dload_remote_events || return 1
	jq -e 'length == 0' "${dload_work}/remote.json" > /dev/null || return 1
	dload_status
}

dload_run_case() (
	local name=$1 issue=none pid started_ms old_id profile_index_count
	HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/${name}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	dload_reference_pid=""
	dload_refresh_paused=false
	trap dload_case_cleanup EXIT
	trap 'exit 143' TERM
	trap 'exit 130' INT
	dload_threshold=1 dload_cooldown=2 dload_debug=false dload_disabled=false dload_profiling=true dload_issues='[]'
	dload_index=$DLOAD_INDEX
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
	profile-disabled) dload_profiling=false ;;
	publish-failure) dload_index=$DLOAD_REJECTING_INDEX ;;
	esac
	log_info "dload phase=${name} threshold=${dload_threshold} cooldown=${dload_cooldown} debug=${dload_debug}"
	if [[ $name == local-file ]]; then
		STORAGE_ADDR= dload_start
	else
		dload_start
	fi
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
		dload_verify_storage "${name}"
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
	if [[ $name == pod-lifecycle ]]; then
		# Hold the profiling visibility barrier until the captured Pod is gone.
		dload_refresh_paused=true
		dload_change_profile_refresh '"-1"' || fatal "cannot pause profile index refresh"
		profile_index_count=$(dload_profile_index_count "${dload_work}/profile-index-baseline.json") \
			|| fatal "cannot read the profile index baseline"
	fi
	touch "${dload_work}/go"
	wait_until 8 0.5 dload_blocked || fatal "direct IO did not produce four netlink-counted D tasks"
	dload_log_reference "${name}"
	if [[ $name == pod-lifecycle ]]; then
		wait_until 8 0.25 dload_profile_waiting_for_refresh "$profile_index_count" \
			|| fatal "profile did not reach storage before the ACK; inspect pending-profile-index.json"
	elif [[ ${name} != high-threshold && ${name} != disabled ]]; then
		local expected_events=1
		[[ $name != publish-failure ]] || expected_events=2
		wait_until 20 0.5 dload_local_ready "$expected_events" || fatal "D tasks did not trigger $expected_events dload events"
		if [[ $name != local-file ]]; then
			wait_until 30 0.5 dload_remote_ready || fatal "dload events were not uploaded while bamai was running"
		fi
	fi
	if [[ $name != pod-lifecycle ]]; then
		dload_concurrent_status
	fi
	if [[ ${name} == restart || ${name} == kill-recovery ]]; then
		cp "${dload_work}/remote.json" "${dload_work}/before-restart.json"
		pid=$(< "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid")
		if [[ ${name} == kill-recovery ]]; then
			kill -KILL "${pid}"
			if wait "${pid}"; then fatal "SIGKILL did not terminate bamai"; else
				[[ $? -eq 137 ]] || fatal "bamai did not exit from SIGKILL"
			fi
			huatuo_bamai_stop
			assert_dload_logs || fatal "dload daemon logged an unexpected failure"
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
		old_id=${dload_id}
		started_ms=$(date +%s%3N)
		kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" "${dload_pod}" --timeout=20s \
			> "${dload_work}/delete.log" 2>&1
		printf 'deletion_elapsed_ms=%s\n' "$(($(date +%s%3N) - started_ms))" | tee "${dload_work}/deletion.txt"
		dload_workers_gone || fatal "stress-ng worker survived Pod deletion"
		assert_huatuo_bamai_containers_absent 'deleted dload container' "${old_id}"
		dload_change_profile_refresh null || fatal "cannot resume profile index refresh"
		dload_refresh_paused=false
		dload_delay 0
		wait_until 15 0.5 dload_local_ready || fatal "captured text event was lost after Pod deletion"
		dload_concurrent_status
		dload_local_events > "${dload_work}/blocked-events.json"
		dload_verify_storage "${name}"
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
	dload_verify_storage "${name}"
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
	if [[ $name == positive ]]; then
		dload_verify_flamegraph
	fi
)
