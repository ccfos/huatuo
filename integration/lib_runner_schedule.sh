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

# Schedule suites while retaining the runner's worker and cleanup ownership.
set -euo pipefail

runner_parallel_cases() {
	local jobs=$1
	shift
	local -a pending=("$@")
	local slot index group busy running_group
	while ((${#pending[@]} || ${#runner_pids[@]})); do
		# Reap every completed case before scheduling more work after a failure.
		for slot in "${!runner_pids[@]}"; do
			if ! kill -0 "${runner_pids[slot]}" 2> /dev/null; then runner_finalize_execution "${slot}"; fi
		done
		((runner_failed == 0)) || return 1
		for ((slot = 0; slot < jobs; slot++)); do
			[[ -z ${runner_pids[slot]:-} ]] || continue
			for index in "${!pending[@]}"; do
				group=$(runner_test_group "${pending[index]}")
				busy=false
				for running_group in "${runner_groups[@]}"; do
					if [[ ${group} == "${running_group}" ]]; then
						busy=true
						break
					fi
				done
				[[ ${busy} == false ]] || continue
				runner_start_execution "${pending[index]}" "${slot}" "${group}"
				unset 'pending[index]'
				break
			done
		done
		if ((${#runner_pids[@]})); then sleep 0.1; fi
	done
}

run_test_suite() {
	runner_runs_per_test=$1 runner_suite=$2 runner_jobs=$3
	shift 3
	local -a scripts=("$@") parallel=() profilers=() exclusive=()
	local script group
	runner_last_storage_test="" runner_failed=0 runner_report_failed=0
	declare -ga runner_pids=() runner_workspaces=() runner_started=() runner_groups=() runner_scripts=() runner_cancelled=()
	if [[ -z ${RUNNER_OUTPUT_DIR:-} || ${RUNNER_OUTPUT_DIR} != "${HUATUO_BAMAI_TEST_TMPDIR}" || ! -f ${RUNNER_OUTPUT_DIR}/test_run_results.json ]]; then
		fatal "runner report context mismatch: output=${RUNNER_OUTPUT_DIR:-unset}, workspace=${HUATUO_BAMAI_TEST_TMPDIR}; initialize the report before running the suite"
	fi
	runner_validate_test_metadata
	unset RUNNER_REASON_DIR RUNNER_REASON_OWNER
	for script in "${scripts[@]}"; do
		if [[ ${runner_shared_storage_tests["${runner_suite}/${script##*/}"]:-0} == 1 ]]; then
			runner_last_storage_test=$script
		fi
		group=${runner_test_groups["${runner_suite}/${script##*/}"]:-exclusive}
		case ${group} in
		exclusive) exclusive+=("${script}") ;;
		profiler | profiler-java) profilers+=("${script}") ;;
		*) parallel+=("${script}") ;;
		esac
	done
	if [[ -n ${runner_last_storage_test} ]]; then
		source "${ROOT_DIR}/integration/lib_storage.sh"
	fi
	trap runner_cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	for ((runner_run_index = 1; runner_run_index <= runner_runs_per_test; runner_run_index++)); do
		if [[ -n ${runner_last_storage_test} ]]; then
			STORAGE_SHARED_DIR=$(mktemp -d "${RUNNER_OUTPUT_DIR}/shared-elasticsearch.${runner_run_index}.XXXXXX")
			export STORAGE_SHARED_DIR
		fi
		if ((runner_jobs > 1)); then
			runner_parallel_cases "${runner_jobs}" "${parallel[@]}"
			runner_stop_storage
			((runner_failed == 0)) || exit 1
			# PID/container-isolated profilers run after ES shuts down, with at most
			# two cases competing for CPU. Benchmarks and CPU-pinned cases stay alone.
			# Java cases share an agent library path and serialize within this pool.
			runner_parallel_cases 2 "${profilers[@]}"
			for script in "${exclusive[@]}"; do
				runner_start_execution "${script}" 0 exclusive
				runner_finalize_execution 0
				((runner_failed == 0)) || exit 1
			done
			runner_stop_storage
		else
			for script in "${scripts[@]}"; do
				runner_start_execution "${script}" 0 exclusive
				runner_finalize_execution 0
				((runner_failed == 0)) || exit 1
				if [[ ${script} == "${runner_last_storage_test}" ]]; then
					runner_stop_storage
					((runner_failed == 0)) || exit 1
				fi
			done
		fi
	done
	exit 0
}
