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

# Runner regression scenarios: failures.
set -euo pipefail

assert_runner_launch_signal() {
	local phase signal report expected
	cp "${RUNNER_FIXTURE}/integration/run.sh" "${RUNNER_FIXTURE}/run.saved"
	cat > "${RUNNER_FIXTURE}/bin/unshare" << 'EOF'
#!/usr/bin/env bash
trap 'exit 143' TERM
trap 'exit 130' INT
sleep 1 &
child=$!
trap 'kill "$child" 2>/dev/null || true; wait "$child" 2>/dev/null || true' EXIT
wait "$child"
touch "$ROOT_DIR/launch-completed"
EOF
	chmod +x "${RUNNER_FIXTURE}/bin/unshare"
	for phase in before_launch before_registration; do
		cp "${RUNNER_FIXTURE}/run.saved" "${RUNNER_FIXTURE}/integration/run.sh"
		if [[ ${phase} == before_launch ]]; then
			grep -Fxq 'set -m' "${RUNNER_FIXTURE}/integration/run.sh" || fatal "missing launch injection point"
			sed -i '/^set -m$/i kill -s "$REPORT_SIGNAL" "$$"' "${RUNNER_FIXTURE}/integration/run.sh"
		else
			grep -Fxq 'supervisor_pid=$!' "${RUNNER_FIXTURE}/integration/run.sh" || fatal "missing PID registration injection point"
			sed -i '/^supervisor_pid=\$!$/i kill -s "$REPORT_SIGNAL" "$$"' "${RUNNER_FIXTURE}/integration/run.sh"
		fi
		for signal in INT TERM; do
			rm -f "${RUNNER_FIXTURE}/launch-completed"
			expected=143
			[[ ${signal} != INT ]] || expected=130
			REPORT_SIGNAL=${signal} PATH="${RUNNER_FIXTURE}/bin:${PATH}" \
				assert_runner_result integration "launch-${phase}-${signal}" "${expected}" '{"total":1,"passed":0,"skipped":1,"failed":0}' test_report.sh
			[[ ! -e ${RUNNER_FIXTURE}/launch-completed ]] || fatal "${phase}/${signal}: child completed after cancellation"
			report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/integration-launch-${phase}-${signal}.log" | jq -r .results_path)
			jq -e '.status == "interrupted" and .test_executions[0].started_at == null' "${report}" > /dev/null || fatal "${phase}/${signal}: invalid cancellation report"
		done
	done
	mv "${RUNNER_FIXTURE}/run.saved" "${RUNNER_FIXTURE}/integration/run.sh"
	rm "${RUNNER_FIXTURE}/bin/unshare"
}

assert_runner_late_signal() {
	local signal report expected
	for signal in INT TERM; do
		cat > "${RUNNER_FIXTURE}/bin/unshare" << 'EOF'
#!/usr/bin/env bash
set -eu
/usr/bin/unshare "$@"
[[ $1 != --uts ]] || kill -s "${REPORT_SIGNAL}" "${PPID}"
EOF
		chmod +x "${RUNNER_FIXTURE}/bin/unshare"
		expected=143
		[[ ${signal} != INT ]] || expected=130
		REPORT_MODE=pass REPORT_SIGNAL=${signal} PATH="${RUNNER_FIXTURE}/bin:${PATH}" \
			assert_runner_result integration "late-${signal}" "${expected}" '{"total":1,"passed":1,"skipped":0,"failed":0}' test_report.sh
		report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/integration-late-${signal}.log" | jq -r .results_path)
		jq -e '.status == "interrupted" and .test_executions[0].result == "passed" and .test_executions[0].exit_code == 0' "${report}" > /dev/null || fatal "late signal changed the completed test result"
	done
	# Inject after EXIT cleanup has begun, both while reading and writing JSON.
	rm -f "${RUNNER_FIXTURE}/bin/unshare"
	local phase counts
	grep -Fq 'local code=$?' "${RUNNER_FIXTURE}/integration/run.sh" || fatal "missing entry cleanup injection point"
	sed -i '/local code=\$?/a\ printf "%s" "$BASHPID" > "$ROOT_DIR/entry-pid"' "${RUNNER_FIXTURE}/integration/run.sh"
	for phase in read write; do
		if [[ ${phase} == write ]]; then mv "${RUNNER_FIXTURE}/_output" "${RUNNER_FIXTURE}/saved-output"; fi
		for signal in INT TERM; do
			rm -f "${RUNNER_FIXTURE}/signal-sent"
			cat > "${RUNNER_FIXTURE}/bin/jq" << 'EOF'
#!/usr/bin/env bash
set -eu
if [[ ! -e $ROOT_DIR/signal-sent ]] && {
 [[ $REPORT_PHASE == read && $1 == -r && $2 == .status ]] ||
 [[ $REPORT_PHASE == write && $* == *'.status = $status'* ]];
}; then
 touch "$ROOT_DIR/signal-sent"
 kill -s "$REPORT_SIGNAL" "$(< "$ROOT_DIR/entry-pid")"
fi
exec /usr/bin/jq "$@"
EOF
			chmod +x "${RUNNER_FIXTURE}/bin/jq"
			expected=143
			[[ ${signal} != INT ]] || expected=130
			counts='{"total":1,"passed":1,"skipped":0,"failed":0}'
			[[ ${phase} != write ]] || counts='{"total":1,"passed":0,"skipped":1,"failed":0}'
			REPORT_MODE=pass REPORT_PHASE=${phase} REPORT_SIGNAL=${signal} PATH="${RUNNER_FIXTURE}/bin:${PATH}" \
				assert_runner_result integration "final-${phase}-${signal}" "${expected}" "${counts}" test_report.sh
			report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/integration-final-${phase}-${signal}.log" | jq -r .results_path)
			jq -e --arg reason "runner received SIG${signal}" '.status == "interrupted" and .reason == $reason' "${report}" > /dev/null || fatal "${phase}/${signal}: finalization lost signal state"
		done
		if [[ ${phase} == write ]]; then mv "${RUNNER_FIXTURE}/saved-output" "${RUNNER_FIXTURE}/_output"; fi
	done
	rm -f "${RUNNER_FIXTURE}/bin/jq"
	sed -i '/printf "%s" "$BASHPID" > "$ROOT_DIR\/entry-pid"/d' "${RUNNER_FIXTURE}/integration/run.sh"

}

assert_runner_report_read_failure() (
	trap 'rm -f "${RUNNER_FIXTURE}/bin/jq"' EXIT
	cat > "${RUNNER_FIXTURE}/bin/jq" << 'EOF'
#!/usr/bin/env bash
set -eu
# Damage the completed results only when the supervisor starts reading them.
if [[ $1 == -r && $2 == .status ]]; then
 printf '%s' "$3" > "$ROOT_DIR/read-failure-path"
 if [[ $REPORT_MODE == missing ]]; then
  rm "$3"
 else
  printf 'invalid\n' > "$3"
 fi
fi
if [[ -f $ROOT_DIR/read-failure-path ]]; then
 printf 'read\n' >> "$ROOT_DIR/read-failure-attempts"
fi
exec /usr/bin/jq "$@"
EOF
	chmod +x "${RUNNER_FIXTURE}/bin/jq"
	local mode log report attempts
	for mode in missing invalid; do
		rm -f "${RUNNER_FIXTURE}/read-failure-path" "${RUNNER_FIXTURE}/read-failure-attempts"
		REPORT_MODE=${mode} PATH="${RUNNER_FIXTURE}/bin:${PATH}" \
			assert_runner_result integration "read-failure-${mode}" 1 '' test_pass.sh
		log="${HUATUO_BAMAI_TEST_TMPDIR}/integration-read-failure-${mode}.log"
		report=$(< "${RUNNER_FIXTURE}/read-failure-path")
		attempts=$(wc -l < "${RUNNER_FIXTURE}/read-failure-attempts")
		[[ ${attempts} == 1 ]] || fatal "${mode}: results read attempts=${attempts}, expected=1; see ${log}"
		grep -Fq "cannot read test results: ${report}" "${log}" \
			|| fatal "${mode}: results read failure omitted the path: ${report}; see ${log}"
	done
)

assert_runner_report_write_failure() (
	local mode=${1:-scheduling}
	local fixture="${RUNNER_FIXTURE}/report-failure-${mode}" pid="" status=0 case_pid child_pid report
	mkdir -p "${fixture}/integration" "${fixture}/_output" "${fixture}/build"
	cp "${RUNNER_FIXTURE}/build/"lib_profiling_assert.sh "${fixture}/build/"
	cp "${RUNNER_FIXTURE}/integration/"{run.sh,lib.sh,lib_cgroup.sh,lib_runner.sh,lib_runner_metadata.sh,lib_runner_schedule.sh,lib_runner_report.sh,runner_worker.sh} "${fixture}/integration/"
	cp "${RUNNER_FIXTURE}/integration/env.sh" "${fixture}/integration/env.sh"
	# Keep real scheduling and report I/O, while observing resource teardown.
	cat >> "${fixture}/integration/lib.sh" << 'EOF'
huatuo_bamai_stop() {
 if [[ $1 == */test_metrics.* ]]; then touch "$ROOT_DIR/first-cleaned"; fi
}
huatuo_apiserver_stop() { return 0; }
EOF
	cat >> "${fixture}/integration/lib_runner.sh" << 'EOF'
runner_stop_storage() { touch "$ROOT_DIR/storage-stopped"; }
EOF
	cat > "${fixture}/integration/test_metrics.sh" << 'EOF'
set -euo pipefail
source "$ROOT_DIR/integration/lib.sh"
wait_until 5 0.05 test -f "$ROOT_DIR/second-ready"
printf '%s' "$RUNNER_OUTPUT_DIR/test_run_results.json" > "$ROOT_DIR/report-path"
mkdir "$RUNNER_OUTPUT_DIR/test_run_results.json.tmp"
EOF
	cat > "${fixture}/integration/test_node_config_api.sh" << 'EOF'
set -euo pipefail
source "$ROOT_DIR/integration/lib.sh"
printf '%s' "$BASHPID" > "$ROOT_DIR/case-pid"
sleep 30 &
child=$!
printf '%s' "$child" > "$ROOT_DIR/child-pid"
trap 'kill "$child" 2>/dev/null || true; wait "$child" 2>/dev/null || true; touch "$ROOT_DIR/second-cleaned"' EXIT
touch "$ROOT_DIR/second-ready"
wait "$child"
EOF
	local jobs=2
	if [[ ${mode} == cleanup ]]; then
		jobs=3
		# Mark actual EXIT cleanup entry before the second case breaks report I/O.
		grep -Fxq 'runner_cleanup() {' "${fixture}/integration/lib_runner.sh" || fatal "missing runner cleanup injection point"
		sed -i '/^runner_cleanup() {/a\ touch "$ROOT_DIR/cleanup-entered"' "${fixture}/integration/lib_runner.sh"
		cat > "${fixture}/integration/test_metrics.sh" << 'EOF'
set -euo pipefail
source "$ROOT_DIR/integration/lib.sh"
wait_until 5 0.05 test -f "$ROOT_DIR/second-ready"
fatal "initial test failure"
EOF
		cat > "${fixture}/integration/test_node_cloud_events_api.sh" << 'EOF'
set -euo pipefail
source "$ROOT_DIR/integration/lib.sh"
wait_until 5 0.05 test -f "$ROOT_DIR/cleanup-entered"
printf '%s' "$RUNNER_OUTPUT_DIR/test_run_results.json" > "$ROOT_DIR/report-path"
mkdir "$RUNNER_OUTPUT_DIR/test_run_results.json.tmp"
EOF
	fi

	trap '
		if [[ -n ${pid} ]]; then stop_by_process_group "${pid}" 1 || true; fi
		if [[ -f ${fixture}/case-pid ]]; then stop_by_process_group "$(< "${fixture}/case-pid")" 1 || true; fi
	' EXIT
	set -m
	bash "${fixture}/integration/run.sh" -j "${jobs}" > "${fixture}/runner.log" 2>&1 &
	pid=$!
	set +m
	wait_until 10 0.05 process_exited "${pid}" || fatal "report failure prevented runner shutdown"
	wait "${pid}" || status=$?
	pid=""
	[[ ${status} == 1 ]] || fatal "report write failure exit=${status}, expected 1"
	case_pid=$(< "${fixture}/case-pid")
	child_pid=$(< "${fixture}/child-pid")
	! kill -0 "${case_pid}" 2> /dev/null || fatal "report failure left a test running"
	! kill -0 "${child_pid}" 2> /dev/null || fatal "report failure left a workload running"
	[[ -f ${fixture}/second-cleaned && -f ${fixture}/storage-stopped ]] || fatal "report failure bypassed resource cleanup"
	report=$(< "${fixture}/report-path")
	jq -e '.status == "running" and .exit_code == null and any(.test_executions[]; .result == null)' "${report}" > /dev/null || fatal "report failure fabricated final results"
	grep -Fq 'incomplete report:' "${fixture}/runner.log" || fatal "report failure did not identify the partial report"
)

assert_runner_timeout() (
	cp "${RUNNER_FIXTURE}/integration/run.sh" "${RUNNER_FIXTURE}/run.timeout.saved"
	trap 'mv "${RUNNER_FIXTURE}/run.timeout.saved" "${RUNNER_FIXTURE}/integration/run.sh"' EXIT
	cat > "${RUNNER_FIXTURE}/integration/run.sh" << 'EOF'
#!/usr/bin/env bash
set -euo pipefail
trap '' TERM
fixture_root=$(cd "$(dirname "$0")/.." && pwd)
readlink /proc/self/ns/pid > "$fixture_root/timeout-namespace"
# A separate session must not escape the fixture's PID namespace teardown.
setsid bash -c 'trap "" TERM; exec sleep 60' &
wait "$!"
EOF
	local status=0 namespace
	(runner_fixture_timeout=1 assert_runner_result integration timeout_probe 0 '') \
		> "${RUNNER_FIXTURE}/timeout.log" 2>&1 || status=$?
	[[ ${status} == 1 ]] || fatal "timeout probe exit=${status}, expected 1"
	grep -Fq 'runner timed out after 1 seconds' "${RUNNER_FIXTURE}/timeout.log" || fatal "timeout diagnosis missing"
	namespace=$(< "${RUNNER_FIXTURE}/timeout-namespace")
	namespace=${namespace#*[}
	namespace=${namespace%]}
	# Older unshare exits before the kernel finishes tearing down the child namespace.
	# Keep a bounded check so a live descendant still fails the regression.
	pid_namespace_exited() {
		! lsns -t pid -n -o NS | awk -v ns="$namespace" '$1 == ns {found=1} END {exit !found}'
	}
	wait_until 5 0.05 pid_namespace_exited \
		|| fatal "timed-out fixture left processes in PID namespace ${namespace}"
)
