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

# Runner regression scenarios: reports.
set -euo pipefail

assert_runner_parallel_failure_summary() {
	rm -f "${RUNNER_FIXTURE}/integration/"test_*.sh
	rm -f "${RUNNER_FIXTURE}/peer-started" "${RUNNER_FIXTURE}/peer-finished"
	cat > "${RUNNER_FIXTURE}/integration/test_metrics.sh" << 'EOF'
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
wait_until 5 0.05 test -f "${ROOT_DIR}/peer-started"
false
EOF
	cat > "${RUNNER_FIXTURE}/integration/test_node_config_api.sh" << 'EOF'
set -euo pipefail
trap 'touch "${ROOT_DIR}/peer-finished"' EXIT
touch "${ROOT_DIR}/peer-started"
sleep 30
EOF
	assert_runner_result integration parallel_failure 1 '{"total":2,"passed":0,"skipped":1,"failed":1}' -j 2
	[[ -f ${RUNNER_FIXTURE}/peer-finished ]] || fatal "parallel failure summary preceded peer cleanup"
}

assert_runner_reports() {
	cat > "${RUNNER_FIXTURE}/integration/test_report.sh" << 'EOF'
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
printf 'stdout marker\n'
printf 'stderr marker\n' >&2
case ${REPORT_MODE} in
skip) (fatal 'expected child failure') || true; skip $'missing "runtime"\n诊断路径: C:\\tmp';;
fail)
 printf '%66000s' '' | tr ' ' x > "$HUATUO_BAMAI_TEST_TMPDIR/large.log"
 printf '\nend marker\n' >> "$HUATUO_BAMAI_TEST_TMPDIR/large.log"
 printf '{\n  "results_path": "diagnostic-only"\n}\n' > "$HUATUO_BAMAI_TEST_TMPDIR/response.json"
 printf '[1, {"nested": true}]\n' > "$HUATUO_BAMAI_TEST_TMPDIR/array.json"
 printf 'false\n' > "$HUATUO_BAMAI_TEST_TMPDIR/false.json"
 printf 'null\n' > "$HUATUO_BAMAI_TEST_TMPDIR/null.json"
 printf '{invalid\n' > "$HUATUO_BAMAI_TEST_TMPDIR/invalid.json"
 cp "$HUATUO_BAMAI_TEST_TMPDIR/large.log" "$HUATUO_BAMAI_TEST_TMPDIR/large.json"
 printf 'source marker\n' > "$HUATUO_BAMAI_TEST_TMPDIR/test_case.sh"
 printf 'output marker\n' > "$HUATUO_BAMAI_TEST_TMPDIR/tool.out"
 printf 'binary\0marker\n' > "$HUATUO_BAMAI_TEST_TMPDIR/binary.log"
 printf 'config marker\n' > "$HUATUO_BAMAI_TEST_TMPDIR/bamai.conf"
 printf 'tool error marker\n' > "$HUATUO_BAMAI_TEST_TMPDIR/tool.err"
 printf 'residual;stack 4096\n' > "$HUATUO_BAMAI_TEST_TMPDIR/perf_residual.folded"
 fatal $'fixture failed: "runtime"\n诊断路径: C:\\tmp';;
namespace) run_test_step unshare --pid --fork --mount-proc bash -c 'source "$ROOT_DIR/integration/lib.sh"; skip "namespace dependency missing"';;
step_skip) run_test_step bash -euc 'source "$ROOT_DIR/integration/lib.sh"; skip "step dependency missing"';;
step_fail) run_test_step bash -euc 'source "$ROOT_DIR/integration/lib.sh"; fatal "step failed"';;
step_code) run_test_step bash -c 'exit 42';;
command_failure) false;;
function_failure) fail_command() { false; }; fail_command;;
pipeline_failure) false | cat;;
caught_success) (fatal 'caught') || true; set +e; false; set -e;;
caught_child) bash -c 'source "$ROOT_DIR/integration/lib.sh"; fatal "expected child error"' || true; false;;
caught_subshell) (fatal 'expected subshell error') || true; false;;
cancel | cancel_failure)
 (fatal 'expected child failure') || true
 [[ $REPORT_MODE != cancel_failure ]] || trap 'exit 42' TERM
 sleep 30 &
 child=$!
 trap 'kill "$child" 2>/dev/null || true; wait "$child" 2>/dev/null || true' EXIT
 touch "${ROOT_DIR}/report-ready"
 wait "$child";;
esac
EOF
	local mode report stdout stderr
	local report_tmp="${HUATUO_BAMAI_TEST_TMPDIR}/report-tmp"
	mkdir -p "${report_tmp}"
	for mode in pass skip fail caught_success; do
		local temp_root="${report_tmp}" code=0 counts='{"total":1,"passed":1,"skipped":0,"failed":0}'
		case ${mode} in
		# assert_runner_result starts the runner in /.
		skip)
			temp_root=${report_tmp#/}
			counts='{"total":1,"passed":0,"skipped":1,"failed":0}'
			;;
		fail) code=1 counts='{"total":1,"passed":0,"skipped":0,"failed":1}' ;;
		esac
		TMPDIR="${temp_root}" REPORT_MODE=${mode} assert_runner_result integration "report-${mode}" "${code}" "${counts}" test_report.sh
		report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/integration-report-${mode}.log" | jq -r .results_path)
		[[ ${report} == "${report_tmp}"/huatuo-test.*/test_run_results.json ]] || fatal "runner report outside TMPDIR: ${report}"
		if [[ ${mode} == pass || ${mode} == caught_success ]]; then
			[[ ! -e ${report%/*} ]] || fatal "${mode}: successful integration directory was retained"
			continue
		fi
		stdout=${report%/*}/$(jq -r '.test_executions[0].logs.stdout' "${report}")
		stderr=${report%/*}/$(jq -r '.test_executions[0].logs.stderr' "${report}")
		grep -Fxq 'stdout marker' "${stdout}" || fatal "stdout was not retained"
		grep -Fxq 'stderr marker' "${stderr}" || fatal "stderr was not retained"
		! grep -Fq 'stderr marker' "${stdout}" || fatal "stderr leaked into stdout"
		jq -e 'all(.test_executions[]; .started_at != null and .finished_at != null and .duration_seconds >= 0)' "${report}" > /dev/null || fatal "execution timestamps missing"
		if [[ ${mode} == fail ]]; then
			local log="${HUATUO_BAMAI_TEST_TMPDIR}/integration-report-${mode}.log"
			assert_runner_summary "${log}" | jq -e '
				[.failed_tests[] | {name, run_index, reason}] ==
				[{name: "integration/test_report.sh", run_index: 1,
				 reason: "fixture failed: \"runtime\""}] and
				(.failed_tests[0].logs | any(endswith("/execution.log"))) and
				(.failed_tests[0].logs | any(endswith("/response.json"))) and
				(.failed_tests[0].logs | any(endswith("/large.log"))) and
				(.failed_tests[0].logs | any(endswith("/perf_residual.folded"))) and
				(.failed_tests[0].logs | all(test("/(reason\\.[^/]*|test_case.sh|binary.log|test_run_results.json)$") | not))
			' > /dev/null || fatal "failure summary lost its identity or diagnostic paths"
			local marker
			grep -Fq 'Failed: integration/test_report.sh (run 1/1)' "${log}" || fatal "failure heading missing"
			grep -Eq '^--- [^ ]+/large.log \(64KB\) ---$' "${log}" || fatal "truncated log heading missing"
			for marker in 'stdout marker' 'stderr marker' 'fixture failed: "runtime"' '诊断路径: C:\tmp' \
				'end marker' '"results_path": "diagnostic-only"' 'exit_code=1' 'output marker' 'config marker' 'tool error marker' 'residual;stack 4096'; do
				grep -Fq "$marker" "${log}" || fatal "failure diagnostics omitted $marker"
			done
			! grep -Fq -- '----- FILE (' "$log" || fatal "obsolete raw file diagnostics were printed"

		fi
		if [[ ${mode} == skip ]]; then
			jq -e --arg reason $'missing "runtime"\n诊断路径: C:\\tmp' '.test_executions[0] | .reason == $reason and .exit_code == 77' "${report}" > /dev/null || fatal "skip reason was not preserved"
		fi
	done
	REPORT_MODE=namespace assert_runner_result integration report-namespace 0 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_report.sh
	report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/integration-report-namespace.log" | jq -r .results_path)
	jq -e '.test_executions[0] | .reason == "namespace dependency missing" and .exit_code == 77' "${report}" > /dev/null || fatal "PID namespace lost the skip reason"
	for mode in step_skip step_fail step_code caught_child caught_subshell command_failure function_failure pipeline_failure; do
		local code=1 counts='{"total":1,"passed":0,"skipped":0,"failed":1}' expected_reason=''
		case ${mode} in
		step_skip) code=0 counts='{"total":1,"passed":0,"skipped":1,"failed":0}' expected_reason='step dependency missing' ;;
		step_fail) expected_reason='step failed' ;;
		step_code) expected_reason='step command bash exited with code 42' ;;
		esac
		REPORT_MODE=${mode} assert_runner_result integration "report-${mode}" "${code}" "${counts}" test_report.sh
		report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/integration-report-${mode}.log" | jq -r .results_path)
		case $mode in
		caught_child | caught_subshell | command_failure | function_failure | pipeline_failure)
			local command=false
			[[ $mode != pipeline_failure ]] || command=cat
			jq -e --arg command "$command" '.test_executions[0] | .exit_code == 1 and
				(.reason | test("test_report.sh:[0-9]+: command failed")) and
				(.reason | endswith("(exit 1): " + $command))' "$report" > /dev/null \
				|| fatal "${mode}: missing failing command location or captured a handled error"
			;;
		*) jq -e --arg reason "${expected_reason}" '.test_executions[0].reason == $reason' "${report}" > /dev/null || fatal "${mode}: reason crossed an unhandled execution boundary" ;;
		esac
		if [[ ${mode} == step_code ]]; then
			jq -e '.test_executions[0].exit_code == 42' "${report}" > /dev/null || fatal "step overwrote the command exit code"
		fi
	done
	local signal pid status log
	for signal in INT TERM; do
		for mode in cancel cancel_failure; do
			rm -f "${RUNNER_FIXTURE}/report-ready"
			log="${HUATUO_BAMAI_TEST_TMPDIR}/entry-${signal}.log"
			set -m
			REPORT_MODE=${mode} bash "${RUNNER_FIXTURE}/integration/run.sh" test_report.sh 2 > "${log}" 2>&1 &
			pid=$!
			set +m
			wait_until 5 0.05 test -f "${RUNNER_FIXTURE}/report-ready" || fatal "cancellation fixture not ready"
			kill -s "${signal}" "${pid}"
			wait_until 10 0.05 process_exited "${pid}" || {
				stop_by_process_group "${pid}" 1
				fatal "entry cancellation did not finish"
			}
			status=0
			wait "${pid}" || status=$?
			local expected=143
			[[ ${signal} != INT ]] || expected=130
			[[ ${status} == "${expected}" ]] || fatal "entry cancellation exit=${status}, expected=${expected}"
			report=$(assert_runner_summary "${log}" | jq -r .results_path)
			local skipped=2 failed=0
			[[ ${mode} != cancel_failure ]] || {
				skipped=1
				failed=1
			}
			jq -e --argjson code "${expected}" --argjson skipped "${skipped}" --argjson failed "${failed}" '
			.status == "interrupted" and .exit_code == $code and .execution_counts.skipped == $skipped and .execution_counts.failed == $failed and
			.test_executions[0].started_at != null and .test_executions[0].exit_code != null and
			.test_executions[1].started_at == null and .test_executions[1].exit_code == null and .test_executions[1].logs == null
		' "${report}" > /dev/null || fatal "entry cancellation report is inconsistent"
		done
	done
}

assert_runner_execution_results() {
	runner_prepare_fixture
	rm -f "$RUNNER_FIXTURE/integration/"test_*.sh
	touch "$RUNNER_FIXTURE/integration/test_metrics.sh" "$RUNNER_FIXTURE/integration/test_node_config_api.sh"
	# Replace the process boundary, keeping scheduling, result parsing and reporting real.
	cat > "$RUNNER_FIXTURE/integration/runner_worker.sh" << 'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ ${3##*/} == test_node_config_api.sh ]]; then
 printf 'exit_code=0\ncleanup_status=0\ncleanup_reason:\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log"
 touch "$ROOT_DIR/peer-finished"
 exit 0
fi
case $RESULT_MODE in
 missing) ;;
 invalid) printf 'invalid\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 multiple) printf 'exit_code=0\nexit_code=0\ncleanup_status=0\ncleanup_reason:\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 fields) printf 'exit_code=0\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 type) printf 'exit_code="0"\ncleanup_status=0\ncleanup_reason:\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 range) printf 'exit_code=256\ncleanup_status=0\ncleanup_reason:\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 cleanup_status) printf 'exit_code=0\ncleanup_status=2\ncleanup_reason:\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 cleanup_empty) printf 'exit_code=0\ncleanup_status=1\ncleanup_reason:\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 header) printf 'exit_code=0\ncleanup_status=0\nreason:\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 cleanup_text) printf '%s\n' 'exit_code=0' 'cleanup_status=1' 'cleanup_reason:' 'cleanup_status=0' '引号 "test" C:\tmp' '$(touch "$ROOT_DIR/unexpected-command")' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
 cleanup) printf 'exit_code=0\ncleanup_status=1\ncleanup_reason:\nfirst line\nsecond line\n' > "$HUATUO_BAMAI_TEST_TMPDIR/execution.log" ;;
esac
EOF
	local mode report
	for mode in missing invalid fields type range multiple cleanup_status cleanup_empty header cleanup_text cleanup; do
		rm -f "$RUNNER_FIXTURE/peer-finished"
		RESULT_MODE=$mode assert_runner_result integration "result-$mode" 1 '{"total":2,"passed":1,"skipped":0,"failed":1}' -j 2
		[[ -f $RUNNER_FIXTURE/peer-finished ]] || fatal "result error prevented peer completion: $mode"
		report=$(assert_runner_summary "$HUATUO_BAMAI_TEST_TMPDIR/integration-result-$mode.log" | jq -r .results_path)
		if [[ $mode == cleanup_text ]]; then
			local execution_log
			execution_log=${report%/*}/$(jq -r '.test_executions[] | select(.test_name == "test_metrics.sh") | .logs.stdout | sub("stdout.log$"; "execution.log")' "$report")
			tail -n +4 "$execution_log" > "$RUNNER_FIXTURE/expected-reason"
			jq -e --rawfile expected "$RUNNER_FIXTURE/expected-reason" '.test_executions[] | select(.test_name == "test_metrics.sh") | .exit_code == 0 and .reason == $expected' "$report" > /dev/null || fatal "cleanup reason was interpreted instead of preserved"
			[[ ! -e $RUNNER_FIXTURE/unexpected-command ]] || fatal "cleanup reason executed a command"
		elif [[ $mode == cleanup ]]; then
			jq -e '.test_executions[] | select(.test_name == "test_metrics.sh") | .exit_code == 0 and .reason == "first line\nsecond line\n"' "$report" > /dev/null || fatal "cleanup result lost the raw exit code or multiline reason"
		else
			jq -e '.test_executions[] | select(.test_name == "test_metrics.sh") | .exit_code == null and (.reason | startswith("worker result is "))' "$report" > /dev/null || fatal "invalid worker result fabricated a test exit code: $mode"
		fi
	done
}
