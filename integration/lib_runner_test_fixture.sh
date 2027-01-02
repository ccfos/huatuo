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

# Runner regression scenarios: fixture.
set -euo pipefail

assert_runner_summary() {
	local log=$1
	# Diagnostic files can contain JSON before the summary.
	awk '
		/^\{/ {block = ""; collecting = 1}
		collecting {block = block $0 ORS}
		/^\}/ && collecting {
			if (block ~ /"output_dir":/ && block ~ /"results_path":/) last = block
			collecting = 0
		}
		END {printf "%s", last}
	' "${log}" | jq -se '
		if length == 1 and (.[0].results_path | type == "string") then .[0]
		else error("expected a final JSON summary with a results path") end
	' || fatal "invalid runner summary; see ${log}"
}

assert_runner_result() {
	local suite=$1 label=$2 expected_status=$3 expected_summary=$4 status=0
	shift 4
	local invoked_suite=$suite
	if [[ ${1:-} == --suite ]]; then invoked_suite=${2:-}; fi
	local log="${HUATUO_BAMAI_TEST_TMPDIR}/${suite}-${label}.log" summary
	local -a signal_reset_launcher
	runner_build_signal_reset_launcher signal_reset_launcher
	# PID namespace teardown also reclaims workers that created new process groups.
	# Keep the reset after unshare --fork and before Bash: ignored signals inherited at
	# shell startup cannot be restored by its traps. The fixture launcher needs
	# its own reset even when production workers reset theirs, or cancellation
	# may time out instead of exercising the runner's signal handling.
	TEST_CGROUP_MODE=stale TEST_INTEGRATION_WORKERS=${runner_fixture_workers-1} timeout --kill-after=2 "${runner_fixture_timeout:-30}" \
		"${RUNNER_UNSHARE}" --mount --pid --fork --kill-child=KILL --mount-proc \
		"${signal_reset_launcher[@]}" \
		bash -c 'export runner_parent_pid=$(readlink /proc/self/ns/pid); cd /; exec bash "$@"' \
		huatuo-runner-fixture "${RUNNER_FIXTURE}/${suite}/run.sh" "$@" > "${log}" 2>&1 || status=$?
	if [[ ${status} == 124 || ${status} == 137 ]]; then
		cat "${log}"
		fatal "${suite}/${label}: runner timed out after ${runner_fixture_timeout:-30} seconds; fixture processes were terminated"
	fi
	if [[ ${status} != "${expected_status}" ]]; then
		cat "${log}"
		fatal "${suite}/${label}: exit=${status}, expected exit=${expected_status}; see ${log}"
	fi
	if [[ -n ${expected_summary} ]]; then
		summary=$(assert_runner_summary "${log}")
		jq -e --argjson expected "${expected_summary}" '.execution_counts == $expected' <<< "${summary}" > /dev/null \
			|| fatal "${suite}/${label}: expected counts=${expected_summary}, actual=$(jq -c .execution_counts <<< "${summary}"); see ${log}"
		local report
		report=$(jq -r .results_path <<< "${summary}")
		[[ $(grep -Fc "\"results_path\": \"${report}\"" "${log}") == 1 ]] || fatal "${suite}/${label}: summary was printed more than once"
		local summary_start
		summary_start=$(grep -n '^{' "${log}" | tail -n 1)
		[[ $(tail -n +"${summary_start%%:*}" "${log}") == "${summary}" ]] \
			|| fatal "${suite}/${label}: output follows the final JSON summary; see ${log}"
		if [[ ${invoked_suite} == integration && ${expected_status} == 0 ]] \
			&& jq -e '.execution_counts.total == .execution_counts.passed' <<< "${summary}" > /dev/null; then
			[[ ! -e ${report%/*} ]] || fatal "${suite}/${label}: successful integration directory was retained: ${report%/*}"
			return 0
		fi
		[[ -d ${report%/*} ]] || fatal "${suite}/${label}: diagnostic directory was removed: ${report%/*}"
		jq -e --slurpfile report "${report}" '
			. as $summary | $report[0] | .suite as $suite |
			$summary.execution_counts == .execution_counts and
			$summary.status == (if .status == "completed" then "passed" elif .status == "aborted" then "failed" else .status end) and
			$summary.runs_per_test == .runs_per_test and
			$summary.started_at == .started_at and $summary.finished_at == .finished_at and
			$summary.duration_seconds == .duration_seconds and
			$summary.results_path == ($summary.output_dir + "/test_run_results.json") and
			($summary | has("suite") or has("exit_code") or has("report") or has("summary") or has("reason") | not) and
			$summary.skipped_tests == ([.test_executions[] | select(.result == "skipped") | $suite + "/" + .test_name] | unique) and
			([$summary.failed_tests[] | {name, run_index, reason}] ==
			 [.test_executions[] | select(.result == "failed") | {name: ($suite + "/" + .test_name), run_index, reason: (.reason | if . == null then null else split("\n")[0] end)}])
		' <<< "${summary}" > /dev/null || fatal "${suite}/${label}: summary disagrees with report: ${report}"
		jq -e --argjson code "${expected_status}" '
			.exit_code == $code and .status != "running" and
			(.execution_counts.total == (.test_executions | length)) and
			(.execution_counts.total == (.execution_counts.passed + .execution_counts.failed + .execution_counts.skipped)) and
			(all(.test_executions[]; .result != null)) and
			([.test_executions[] | [.test_name, .run_index]] | length == (unique | length))
		' "${report}" > /dev/null || fatal "${suite}/${label}: invalid execution report: ${report}"
		while IFS= read -r file; do
			[[ -f ${report%/*}/${file} ]] || fatal "${suite}/${label}: missing retained log: ${file}"
		done < <(jq -r '.test_executions[] | select(.logs != null) | .logs[]' "${report}")
		if [[ ${label} == repeated_skip || ${label} == mixed ]]; then
			grep -Eq "^\\[[^]]+\\]\\[${suite^^}\\] SKIP: test_skip.sh \\([0-9]+/[0-9]+\\) duration=[0-9.]+s$" "${log}" \
				|| fatal "skip summary was not logged separately"
			grep -Eq "^\\[[^]]+\\]\\[${suite^^}\\] SKIP: command is not installed: huatuo-runner-missing-command$" "${log}" \
				|| fatal "skip reason was not logged separately"
		fi
	else
		[[ -z $(sed -n '/^{/,/^}/p' "${log}") ]] || fatal "${suite}/${label}: unexpected JSON summary; see ${log}"
	fi
	if grep -q 'PASS: test_skip.sh' "${log}"; then
		fatal "${suite}/${label}: skipped case reported as passed"
	fi
}

runner_prepare_fixture() {
	mkdir -p "${RUNNER_FIXTURE}"/{integration,e2e,build,_output}
	cp "${ROOT_DIR}/build/"lib_profiling_assert.sh "${RUNNER_FIXTURE}/build/"
	cp "${ROOT_DIR}/integration/"{run.sh,env.sh,lib.sh,lib_cgroup.sh,lib_runner.sh,lib_runner_metadata.sh,lib_runner_schedule.sh,lib_runner_report.sh,runner_worker.sh} "${RUNNER_FIXTURE}/integration/"
	cp "${ROOT_DIR}/e2e/"{run.sh,lib.sh} "${RUNNER_FIXTURE}/e2e/"
	mkdir -p "${RUNNER_FIXTURE}/_output/conf"
	printf '[HTTPServer]\n' > "${RUNNER_FIXTURE}/_output/conf/huatuo-bamai.conf"
	# Fixture cases have their own declarations; production entries name absent files.
	printf '\nrunner_test_namespaces=()\n' >> "${RUNNER_FIXTURE}/integration/lib_runner.sh"
	cat >> "${RUNNER_FIXTURE}/integration/lib_runner.sh" << 'METADATA'
for table in runner_test_groups runner_shared_storage_tests runner_test_bamai_startup; do
 declare -n fixture_entries=$table
 for key in "${!fixture_entries[@]}"; do
  [[ -f $ROOT_DIR/$key ]] || unset 'fixture_entries[$key]'
 done
 unset -n fixture_entries
done
METADATA
	# Keep result classification and workspace cleanup real; replace service I/O.
	cat >> "${RUNNER_FIXTURE}/integration/lib.sh" << 'EOF'
ss() {
 readlink /proc/self/ns/net > "${HUATUO_BAMAI_TEST_TMPDIR}/port-namespace"
 command ss "$@"
}
huatuo_bamai_start() {
    : > "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
    if [[ ${RUNNER_LOG_FAIL:-0} == 1 ]]; then
        printf 'level=error fixture failure\n' > "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
    fi
    readlink /proc/self/ns/mnt > "${HUATUO_BAMAI_TEST_TMPDIR}/service-namespace"
    [[ ${RUNNER_START_FAIL:-0} == 0 ]] || fatal "fixture startup failure"
}
huatuo_bamai_stop() {
 local workspace=${1:-$HUATUO_BAMAI_TEST_TMPDIR}
 if [[ -f $workspace/service-namespace ]]; then
  [[ $(readlink /proc/self/ns/mnt) == "$(< "$workspace/service-namespace")" ]] || return 1
 fi
 [[ ${RUNNER_STOP_FAIL:-0} == 0 ]]
}
huatuo_apiserver_stop() { return 0; }
EOF

}
