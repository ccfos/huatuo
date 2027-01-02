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

# Runner regression scenarios: suites.
set -euo pipefail

assert_runner_suites() {
	for runner_suite in integration e2e; do
		rm -f "${RUNNER_FIXTURE}/skip-cleaned"
		cat > "${RUNNER_FIXTURE}/${runner_suite}/test_pass.sh" << 'EOF'
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
require_commands bash "${ROOT_DIR}/integration/run.sh"
require_build_output
assert_runner_case() {
source "${ROOT_DIR}/integration/lib_cgroup.sh"
assert_eq "${TEST_CGROUP_MODE}" "$(cgroup_mode)" "runner refreshes and exports cgroup mode"
[[ $(hostname) == huatuo-dev ]] || fatal "runner hostname was not isolated"
[[ $(readlink /proc/self/ns/uts) != "${runner_parent_uts}" ]] || fatal "runner reused the parent UTS namespace"
[[ $(readlink /proc/self/ns/mnt) != "${runner_parent_mount}" ]] || fatal "runner reused the parent mount namespace"
[[ $(findmnt -n -o PROPAGATION /) == private ]] || fatal "runner root mount is not private"
[[ ! -e "${HUATUO_BAMAI_TEST_TMPDIR}/case-marker" ]] || fatal "runner reused a case workspace"
touch "${HUATUO_BAMAI_TEST_TMPDIR}/case-marker"
if [[ ${TEST_LOG_TAG} == E2E ]]; then
    [[ -f "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" ]] || fatal "e2e baseline daemon was not started"
else
    [[ ! -e "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" ]] || fatal "integration started an unsolicited daemon"
fi
}
assert_runner_case
EOF
		cat > "${RUNNER_FIXTURE}/${runner_suite}/test_skip.sh" << 'EOF'
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
trap 'touch "${ROOT_DIR}/skip-cleaned"' EXIT
require_commands huatuo-runner-missing-command
EOF
		assert_runner_result "${runner_suite}" mixed 0 '{"total":2,"passed":1,"skipped":1,"failed":0}'
		[[ -f "${RUNNER_FIXTURE}/skip-cleaned" ]] || fatal "${runner_suite}: skip bypassed EXIT cleanup"
		assert_runner_result "${runner_suite}" repeated_pass 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' test_pass.sh 2
		assert_runner_result "${runner_suite}" repeated_skip 0 '{"total":2,"passed":0,"skipped":2,"failed":0}' test_skip.sh 2
		RUNNER_STOP_FAIL=1 assert_runner_result "${runner_suite}" cleanup_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_skip.sh

		cat > "${RUNNER_FIXTURE}/${runner_suite}/test_zz_failure.sh" << 'EOF'
set -euo pipefail
false
EOF
		cat > "${RUNNER_FIXTURE}/${runner_suite}/test_zzz_not_run.sh" << 'EOF'
touch "${ROOT_DIR}/unexpected-run"
EOF
		assert_runner_result "${runner_suite}" failure 1 '{"total":4,"passed":1,"skipped":2,"failed":1}'
		[[ ! -e "${RUNNER_FIXTURE}/unexpected-run" ]] || fatal "${runner_suite}: continued after failure"
	done
	RUNNER_START_FAIL=1 assert_runner_result e2e startup_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_pass.sh
	local report
	report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/e2e-startup_failure.log" | jq -r .results_path)
	jq -e '.test_executions[0] | .exit_code == null and .result == "failed" and .reason == "fixture startup failure"' "${report}" > /dev/null || fatal "startup failure lost its reason or fabricated a process exit code"
	report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/integration-cleanup_failure.log" | jq -r .results_path)
	jq -e '.test_executions[0] | .exit_code == 77 and .result == "failed" and (.reason | contains("failed to stop huatuo-bamai"))' "${report}" > /dev/null || fatal "cleanup failure overwrote the process exit code"
	RUNNER_LOG_FAIL=1 assert_runner_result e2e log_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_skip.sh
	# Inject a missing network prerequisite while retaining real E2E log checks.
	printf '\nrunner_test_namespaces=(["e2e/test_pass.sh"]="mount net")\n' >> "${RUNNER_FIXTURE}/integration/lib_runner.sh"
	grep -Fq "require_commands ip" "${RUNNER_FIXTURE}/integration/runner_worker.sh" || fatal "missing network prerequisite injection point"
	sed -i 's/require_commands ip/require_commands huatuo-runner-missing-command/' "${RUNNER_FIXTURE}/integration/runner_worker.sh"
	assert_runner_result e2e preparation_skip 0 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_pass.sh
	report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/e2e-preparation_skip.log" | jq -r .results_path)
	jq -e '.test_executions[0] | .result == "skipped" and .exit_code == null and .reason == "command is not installed: huatuo-runner-missing-command"' "$report" > /dev/null || fatal "E2E preparation skip lost its reason or fabricated a process exit code"
	RUNNER_STOP_FAIL=1 assert_runner_result e2e preparation_cleanup_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_pass.sh
	cp "${ROOT_DIR}/integration/runner_worker.sh" "${RUNNER_FIXTURE}/integration/runner_worker.sh"
	printf '\nrunner_test_namespaces=()\n' >> "${RUNNER_FIXTURE}/integration/lib_runner.sh"
	mv "${RUNNER_FIXTURE}/_output" "${RUNNER_FIXTURE}/saved-output"
	assert_runner_result integration missing_output 1 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_pass.sh
	mv "${RUNNER_FIXTURE}/saved-output" "${RUNNER_FIXTURE}/_output"
	mkdir -p "${RUNNER_FIXTURE}/bin"
	printf '#!/bin/sh\nexit 23\n' > "${RUNNER_FIXTURE}/bin/unshare"
	chmod +x "${RUNNER_FIXTURE}/bin/unshare"
	PATH="${RUNNER_FIXTURE}/bin:${PATH}" assert_runner_result integration namespace_failure 23 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_pass.sh
	assert_runner_result integration explicit_suite 0 '{"total":1,"passed":1,"skipped":0,"failed":0}' --suite integration test_pass.sh
	cp "${RUNNER_FIXTURE}/e2e/test_pass.sh" "${RUNNER_FIXTURE}/e2e/test_e2e_only.sh"
	assert_runner_result integration e2e_suite 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' --suite e2e test_e2e_only.sh 2
	assert_runner_result integration missing_suite 2 '' --suite
	assert_runner_result integration invalid_suite 2 '' --suite unknown
	assert_runner_result integration missing_jobs 2 '' -j
	assert_runner_result integration invalid_jobs 2 '' -j 0
	assert_runner_result integration invalid_jobs_large 2 '' -j 9
	runner_fixture_workers=9 assert_runner_result integration invalid_env_jobs 2 '' test_pass.sh
	runner_fixture_workers=9 assert_runner_result integration cli_jobs 0 '{"total":1,"passed":1,"skipped":0,"failed":0}' -j 1 test_pass.sh
	runner_fixture_workers=9 assert_runner_result e2e ignore_env_jobs 0 '{"total":1,"passed":1,"skipped":0,"failed":0}' test_pass.sh
	assert_runner_result integration e2e_parallel 2 '' --suite e2e -j 2
	assert_runner_result integration invalid_repeat 2 '' --suite e2e test_pass.sh 0
	assert_runner_result integration invalid_path 2 '' --suite e2e ../e2e/test_pass.sh
	assert_runner_result e2e invalid_repeat 2 '' test_pass.sh 0
	assert_runner_result integration repeat_limit 2 '' test_pass.sh 1001
	assert_runner_result integration repeat_overflow 2 '' test_pass.sh 99999999999999999999
	PATH="${RUNNER_FIXTURE}/bin:${PATH}" assert_runner_result integration repeat_boundary 23 '{"total":1000,"passed":0,"skipped":1000,"failed":0}' test_pass.sh 1000
	local index
	for ((index = 1; index <= 11; index++)); do
		printf 'exit 0\n' > "${RUNNER_FIXTURE}/integration/test_limit_${index}.sh"
	done
	assert_runner_result integration execution_limit 2 '' '' 1000
	for ((index = 1; index <= 11; index++)); do
		rm "${RUNNER_FIXTURE}/integration/test_limit_${index}.sh"
	done

}

assert_runner_bamai_startup() {
	cat > "${RUNNER_FIXTURE}/e2e/test_managed.sh" << 'EOF'
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
[[ ! -e $HUATUO_BAMAI_TEST_TMPDIR/huatuo.log && ! -e $HUATUO_BAMAI_TEST_TMPDIR/bamai.conf ]] \
 || fatal "runner started an unsolicited baseline"
[[ -n $HUATUO_BAMAI_ADDR && -n $HUATUO_BAMAI_METRICS_API ]] || fatal "runner did not initialize service addresses"
case $MANAGED_MODE in
skip) skip "fixture dependency missing before daemon startup";;
fail) fatal "fixture failure before daemon startup";;
esac
huatuo_bamai_start
if [[ $MANAGED_MODE == missing_log ]]; then
 rm "$HUATUO_BAMAI_TEST_TMPDIR/huatuo.log"
 printf '%s\n' "$BASHPID" > "$HUATUO_BAMAI_TEST_TMPDIR/huatuo-bamai.pid"
fi
huatuo_bamai_stop
EOF
	printf '\nrunner_test_bamai_startup["e2e/test_managed.sh"]=script-self-managed\n' >> "${RUNNER_FIXTURE}/integration/lib_runner.sh"
	# An arbitrary new case exercises the declaration without production names.
	MANAGED_MODE=pass assert_runner_result e2e managed_pass 0 '{"total":1,"passed":1,"skipped":0,"failed":0}' test_managed.sh 1
	MANAGED_MODE=pass assert_runner_result e2e managed_repeat 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' test_managed.sh 2
	MANAGED_MODE=skip RUNNER_LOG_FAIL=1 assert_runner_result e2e managed_skip 0 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_managed.sh
	MANAGED_MODE=fail assert_runner_result e2e managed_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_managed.sh
	MANAGED_MODE=pass RUNNER_START_FAIL=1 assert_runner_result e2e managed_startup_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_managed.sh
	MANAGED_MODE=pass RUNNER_STOP_FAIL=1 assert_runner_result e2e managed_cleanup_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_managed.sh
	MANAGED_MODE=pass RUNNER_LOG_FAIL=1 assert_runner_result e2e managed_log_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_managed.sh
	MANAGED_MODE=missing_log assert_runner_result e2e managed_missing_log 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_managed.sh
	local report
	report=$(assert_runner_summary "${HUATUO_BAMAI_TEST_TMPDIR}/e2e-managed_log_failure.log" | jq -r .results_path)
	jq -e '.test_executions[0] | .exit_code == 0 and (.reason | contains("huatuo-bamai log verification failed"))' "${report}" > /dev/null \
		|| fatal "script-self-managed daemon escaped strict log verification"
	# Later checks clone this fixture without its E2E case files.
	printf '\nunset "runner_test_bamai_startup[e2e/test_managed.sh]"\n' >> "${RUNNER_FIXTURE}/integration/lib_runner.sh"
	rm "${RUNNER_FIXTURE}/e2e/test_managed.sh"
}

assert_runner_prerequisites() {
	# A path containing spaces must be checked as one executable, not split into words.
	runner_tool="${RUNNER_FIXTURE}/test executable"
	printf '#!/usr/bin/env bash\nexit 0\n' > "${runner_tool}"
	chmod +x "${runner_tool}"
	require_commands "${runner_tool}"
	chmod -x "${runner_tool}"
	runner_status=0
	(require_commands "${runner_tool}") > "${HUATUO_BAMAI_TEST_TMPDIR}/nonexecutable.log" 2>&1 || runner_status=$?
	[[ ${runner_status} == 77 ]] || fatal "nonexecutable path did not skip: exit=${runner_status}"
	runner_status=0
	(require_commands "${RUNNER_FIXTURE}") > "${HUATUO_BAMAI_TEST_TMPDIR}/directory.log" 2>&1 || runner_status=$?
	[[ ${runner_status} == 77 ]] || fatal "directory accepted as an executable: exit=${runner_status}"
	runner_status=0
	(ROOT_DIR="${RUNNER_FIXTURE}/missing" require_build_output) > "${HUATUO_BAMAI_TEST_TMPDIR}/missing-output.log" 2>&1 || runner_status=$?
	[[ ${runner_status} == 1 ]] || fatal "missing build output did not fail: exit=${runner_status}"

	local writable_path="${RUNNER_FIXTURE}/writable file" missing_path="${RUNNER_FIXTURE}/missing file"
	: > "${writable_path}"
	require_writable "${writable_path}" "${runner_tool}"
	runner_status=0
	(require_writable "${writable_path}" "${missing_path}") > "${HUATUO_BAMAI_TEST_TMPDIR}/missing-writable.log" 2>&1 || runner_status=$?
	assert_eq "${runner_status}" 77 "missing writable path skips"
	grep -Fq "file is not writable: ${missing_path}" "${HUATUO_BAMAI_TEST_TMPDIR}/missing-writable.log" \
		|| fatal "missing writable path diagnosis omitted the path"
	runner_status=0
	# A read-only mount tests writability even when the suite runs as root.
	"${RUNNER_UNSHARE}" --mount bash -euc '
		mount --make-rprivate /
		mount --bind "$1" "$1"
		mount -o remount,bind,ro "$1"
		source "$ROOT_DIR/integration/lib.sh"
		require_writable "$1"
	' writable-prerequisite "${writable_path}" > "${HUATUO_BAMAI_TEST_TMPDIR}/readonly-writable.log" 2>&1 || runner_status=$?
	assert_eq "${runner_status}" 77 "read-only path skips"
	grep -Fq "file is not writable: ${writable_path}" "${HUATUO_BAMAI_TEST_TMPDIR}/readonly-writable.log" \
		|| fatal "read-only path diagnosis omitted the path"

}

assert_runner_storage_lifecycle() {
	# Keep the earlier minimal fixtures independent of storage helpers.
	rm -f "${RUNNER_FIXTURE}/integration/"test_*.sh
	cp "${ROOT_DIR}/integration/lib_storage.sh" "${RUNNER_FIXTURE}/integration/"
	cat >> "${RUNNER_FIXTURE}/integration/lib_storage.sh" << 'EOF'
docker() {
    case $1 in
    run) printf 'start\n' >> "${ROOT_DIR}/storage-lifecycle"; printf 'fixture-es\n';;
    port) printf '127.0.0.1:19200\n';;
    rm) printf 'stop\n' >> "${ROOT_DIR}/storage-lifecycle";;
    logs) printf 'fixture storage diagnostics\n';;
    image) return 0;;
    *) return 1;;
    esac
}
storage_ready() { return 0; }
EOF
	cat > "${RUNNER_FIXTURE}/integration/test_apiserver_continuous_profiling_api.sh" << 'EOF'
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
trap 'status=$?; storage_stop || status=1; exit "$status"' EXIT
storage_start
printf '%s\n' "$(storage_test_index profiles)" >> "${ROOT_DIR}/storage-indices"
case ${runner_storage_mode} in
skip) skip "fixture skip after storage startup";;
failure) fatal "fixture failure after storage startup";;
esac
EOF
	cp "${RUNNER_FIXTURE}/integration/"test_apiserver_continuous_profiling_{api,concurrent_jobs}.sh
	for runner_mode in success skip failure; do
		export runner_storage_mode=${runner_mode}
		: > "${RUNNER_FIXTURE}/storage-lifecycle"
		: > "${RUNNER_FIXTURE}/storage-indices"
		case ${runner_mode} in
		success) assert_runner_result integration shared_storage 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' ;;
		skip) assert_runner_result integration shared_storage_skip 0 '{"total":2,"passed":0,"skipped":2,"failed":0}' ;;
		failure) assert_runner_result integration shared_storage_failure 1 '{"total":2,"passed":0,"skipped":1,"failed":1}' ;;
		esac
		[[ $(grep -c '^start$' "${RUNNER_FIXTURE}/storage-lifecycle") == 1 ]] || fatal "${runner_mode}: shared storage did not start once"
		[[ $(grep -c '^stop$' "${RUNNER_FIXTURE}/storage-lifecycle") == 1 ]] || fatal "${runner_mode}: shared storage did not stop once"
		if [[ ${runner_mode} == success ]]; then
			[[ $(sort -u "${RUNNER_FIXTURE}/storage-indices" | wc -l) == 2 ]] || fatal "shared storage reused an index"
		fi
	done
	export runner_storage_mode=success
	: > "${RUNNER_FIXTURE}/storage-lifecycle"
	assert_runner_result integration repeated_storage 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' test_apiserver_continuous_profiling_api.sh 2
	[[ $(grep -c '^start$' "${RUNNER_FIXTURE}/storage-lifecycle") == 2 ]] || fatal "repeated storage reused the previous round"
	[[ $(grep -c '^stop$' "${RUNNER_FIXTURE}/storage-lifecycle") == 2 ]] || fatal "repeated storage cleanup did not run"
	unset runner_storage_mode

}
