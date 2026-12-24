#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

source "${ROOT_DIR}/integration/lib_runner_report.sh"
source "${ROOT_DIR}/integration/lib_runner_metadata.sh"
source "${ROOT_DIR}/integration/lib_runner_schedule.sh"

# Own worker processes and preserve their execution and cleanup status.

runner_start_execution() {
	local -a command=(unshare --mount)
	local script=$1 slot=$2 group=$3 workspace name port_dir port_base
	name=${script##*/}
	local namespaces=${runner_test_namespaces["${runner_suite}/${name}"]:-mount}
	local bamai_startup=${runner_test_bamai_startup["${runner_suite}/${name}"]:-runner}
	case $namespaces in
	"mount net") command+=(--net) ;;
	"mount pid")
		command -v python3 > /dev/null \
			|| fatal "PID namespace workers require python3 to restore INT and TERM signal handling"
		# Keep the reset after unshare --fork and before Bash: Bash cannot trap
		# signals inherited as ignored. Resetting them inside runner_worker.sh
		# is too late; cancellation can otherwise skip EXIT cleanup and leave
		# execution.log missing when the runner forcibly kills the worker.
		local -a signal_reset_launcher
		runner_build_signal_reset_launcher signal_reset_launcher
		command+=(--pid --fork --kill-child=TERM --mount-proc "${signal_reset_launcher[@]}")
		;;
	esac
	command+=(bash "${ROOT_DIR}/integration/runner_worker.sh" "$runner_suite" "$namespaces" "$script" "$bamai_startup")
	workspace=$(mktemp -d "${RUNNER_OUTPUT_DIR}/${name%.sh}.${runner_run_index}.XXXXXX")
	runner_pids[slot]=""
	runner_scripts[slot]=${name}
	runner_workspaces[slot]=${workspace}
	runner_groups[slot]=${group}
	runner_started[slot]=$(report_clock)
	runner_cancelled[slot]=""
	: > "${workspace}/stdout.log"
	: > "${workspace}/stderr.log"
	if ! report_execution_start "${name}" "${runner_run_index}" "${workspace}"; then
		runner_failed=1 runner_report_failed=1
		return 1
	fi
	log_info "🚀🚀 start: ${name} (${runner_run_index}/${runner_runs_per_test})"
	port_dir="${RUNNER_OUTPUT_DIR}/ports/${slot}"
	port_base=$((20000 + slot * 1000))
	unset RUNNER_REASON_DIR RUNNER_REASON_OWNER
	# Job control gives each case its own process group and preserves SIGINT.
	set -m
	HUATUO_BAMAI_TEST_TMPDIR="${workspace}" RUNNER_REASON_DIR="${workspace}" INTEGRATION_PORT_DIR="${port_dir}" INTEGRATION_PORT_BASE="${port_base}" \
		"${command[@]}" >> "${workspace}/stdout.log" 2>> "${workspace}/stderr.log" &
	runner_pids[slot]=$!
	set +m
}

runner_read_execution_result() {
	local path=$1/execution.log code cleanup header reason
	[[ -f $path ]] || {
		log_error "worker result is missing: $path"
		return 1
	}
	# Only the fixed headers are parsed; the remaining bytes are the raw reason.
	if ! {
		IFS= read -r code && IFS= read -r cleanup && IFS= read -r header \
			&& reason=$(cat && printf '.')
	} < "$path"; then
		log_error "worker result has incomplete headers: $path"
		return 1
	fi
	if [[ ! $code =~ ^exit_code=(null|0|[1-9][0-9]{0,2})$ ||
		! $cleanup =~ ^cleanup_status=[01]$ || $header != cleanup_reason: ]]; then
		log_error "worker result has invalid headers: $path"
		return 1
	fi
	code=${code#exit_code=}
	cleanup=${cleanup#cleanup_status=}
	if [[ $code != null ]] && ((code > 255)); then
		log_error "worker exit code exceeds 255: $path"
		return 1
	fi
	if [[ $cleanup == 1 && $reason == . ]]; then
		log_error "worker cleanup failure has no reason: $path"
		return 1
	fi
	# The marker preserves trailing newlines through the caller's substitution.
	printf '%s\n%s\n%s' "$code" "$cleanup" "$reason"
}

runner_finalize_execution() {
	local slot=$1 test_exit_code=null worker_exit_code=0 status=0 result=passed reason="" workspace=${runner_workspaces[$1]}
	local cleanup_status=0 cleanup_reason="" payload="" result_valid=false
	if [[ -n ${runner_pids[slot]} ]]; then
		wait "${runner_pids[slot]}" || worker_exit_code=$?
		status=$worker_exit_code
	else
		status=1 reason="test preparation failed before the test process started"
	fi
	if [[ -n ${runner_pids[slot]} ]] && payload=$(runner_read_execution_result "$workspace"); then
		result_valid=true
		test_exit_code=${payload%%$'\n'*}
		payload=${payload#*$'\n'}
		cleanup_status=${payload%%$'\n'*}
		cleanup_reason=${payload#*$'\n'}
		cleanup_reason=${cleanup_reason%.}
		if [[ $test_exit_code != null ]]; then status=$test_exit_code; fi
	elif [[ -n ${runner_pids[slot]} ]]; then
		# Namespace-local PIDs must not be used for fallback cleanup on the host.
		local namespaces=${runner_test_namespaces["${runner_suite}/${runner_scripts[slot]}"]:-mount}
		RUNNER_CLEANUP_REASON=""
		if [[ $namespaces != "mount pid" ]]; then
			integration_test_cleanup "$workspace" || cleanup_status=$?
		fi
		cleanup_reason=$RUNNER_CLEANUP_REASON
		result=failed
		if [[ -f $workspace/execution.log ]]; then
			reason="worker result is invalid: $workspace/execution.log"
		else
			reason="worker result is missing: $workspace/execution.log"
		fi
	fi
	if [[ $result_valid == true ]]; then
		if [[ $status == 77 ]]; then
			result=skipped reason="test exited with code 77 without a skip reason"
		elif [[ $status != 0 ]]; then
			result=failed reason="test exited with code $status; see stdout.log and stderr.log"
		elif [[ $test_exit_code == null || $worker_exit_code != 0 ]]; then
			result=failed reason="worker exit status $worker_exit_code disagrees with its result; see stderr.log"
		fi
		if [[ -f $workspace/reason.$status.log && $status != 0 ]]; then reason=$(< "$workspace/reason.$status.log"); fi
	elif [[ -z ${runner_pids[slot]} ]]; then
		result=failed
	fi
	if [[ -n ${runner_cancelled[slot]:-} ]] && [[ $status == 0 || $status == 77 || $status == 130 || $status == 137 || $status == 143 ]] \
		&& { [[ $result_valid == true ]] || { [[ ! -e $workspace/execution.log ]] && [[ $worker_exit_code == 130 || $worker_exit_code == 137 || $worker_exit_code == 143 ]]; }; }; then
		result=skipped reason="execution interrupted: ${runner_cancelled[slot]}"
	fi
	# This runs in the runner even if the case group was forcibly killed.
	if [[ -f $workspace/docker-cleanup.pending ]] && ! (
		source "${ROOT_DIR}/integration/lib_iotracing_profile_container.sh"
		cleanup_test_docker_containers "$workspace"
	); then
		cleanup_status=1
		cleanup_reason="${cleanup_reason:+${cleanup_reason}; }failed to remove test Docker containers; see docker-cleanup.log"
	fi
	find "$workspace" -type f -name timings.log -exec cat {} + || true
	if ((cleanup_status)); then
		result=failed
		reason="${reason:+${reason}; }${cleanup_reason:-test cleanup failed; see service diagnostics}"
	fi
	if [[ $result == failed ]]; then
		runner_failed=1
	fi
	if ! report_execution_finish "${runner_scripts[slot]}" "$runner_run_index" "$result" "$test_exit_code" "$reason" "${runner_started[slot]}"; then
		runner_failed=1 runner_report_failed=1
		log_error "cannot record ${runner_scripts[slot]} (${runner_run_index}/${runner_runs_per_test}); continuing resource cleanup"
	fi
	unset 'runner_pids[slot]' 'runner_workspaces[slot]' 'runner_groups[slot]' 'runner_cancelled[slot]'
}

runner_stop_storage() {
	if [[ -n ${runner_last_storage_test} ]]; then stop_shared_storage || runner_failed=1; fi
}

runner_cancel_executions() {
	local reason=$1 slot pid
	local -a stopping=()
	for slot in "${!runner_pids[@]}"; do
		pid=${runner_pids[slot]}
		if [[ -n ${pid} ]] && ! kill -0 "${pid}" 2> /dev/null; then
			runner_finalize_execution "${slot}" || runner_failed=1
		else
			runner_cancelled[slot]=${reason}
		fi
	done
	# Cancel all cases together; each gets five seconds for its EXIT cleanup.
	for pid in "${runner_pids[@]}"; do
		[[ -n ${pid} ]] || continue
		(
			trap - EXIT
			stop_by_process_group "${pid}" 5
		) &
		stopping+=("$!")
	done
	for pid in "${stopping[@]}"; do wait "${pid}" || true; done
}

runner_cleanup() {
	local status=$? slot
	local final_status=completed reason="" cancelled=false
	trap - EXIT
	trap '' INT TERM
	if [[ ${status} == 130 || ${status} == 143 ]]; then
		final_status=interrupted
		if [[ ${status} == 130 ]]; then reason="runner received SIGINT"; else reason="runner received SIGTERM"; fi
		runner_cancel_executions "${reason}"
		cancelled=true
	fi
	if [[ ${status} != 0 && ${cancelled} == false ]] && ((runner_report_failed == 0)); then
		runner_cancel_executions "another test failed"
		cancelled=true
	fi
	# Report failures can first occur while draining an ordinary test failure.
	# Recheck before each wait so remaining cases still get bounded cancellation.
	for slot in "${!runner_pids[@]}"; do
		if ((runner_report_failed)) && [[ ${cancelled} == false ]]; then
			runner_cancel_executions "test report write failed"
			cancelled=true
		fi
		[[ -v runner_pids[slot] ]] || continue
		runner_finalize_execution "${slot}" || runner_failed=1
	done
	runner_stop_storage
	if ((runner_failed)) && [[ ${status} != 130 && ${status} != 143 ]]; then status=1; fi
	if [[ ${status} != 0 && ${final_status} != interrupted ]]; then
		final_status=aborted reason="runner stopped after a test or framework failure"
	fi
	[[ ${status} -ne 77 ]] || status=0
	if ((runner_report_failed)); then
		log_error "test report is incomplete: ${RUNNER_OUTPUT_DIR}/test_run_results.json"
		status=1
	else
		report_finish "${final_status}" "${status}" "${reason}" || status=1
	fi
	exit "${status}"
}
