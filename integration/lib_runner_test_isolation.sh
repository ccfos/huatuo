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

# Runner regression scenarios: isolation.
set -euo pipefail

assert_runner_parallel_isolation() {
	# Parallel cases have independent PID files, toolstream paths, and HTTP ports.
	rm -f "${RUNNER_FIXTURE}/integration/"test_*.sh
	runner_socket_id=""
	if [[ -S /var/run/docker.sock ]]; then runner_socket_id=$(stat -Lc '%d:%i' /var/run/docker.sock); fi
	runner_nested_mount="" runner_nested_id=""
	runner_runtime_root=$(readlink -f /var/run)
	while IFS= read -r runner_mount; do
		[[ ${runner_mount} == "${runner_runtime_root}/"* ]] || continue
		runner_nested_mount=${runner_mount#"${runner_runtime_root}"}
		runner_nested_id=$(stat -Lc '%d:%i' "${runner_mount}")
		break
	done < <(findmnt -rn -o TARGET)
	export runner_socket_id runner_nested_mount runner_nested_id
	cat > "${RUNNER_FIXTURE}/integration/test_metrics.sh" << 'EOF'
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
name=${0##*/}
exec 8>/var/run/huatuo-bamai.pid
exec 9>/var/run/huatuo-apiserver.pid
assert_runner_isolation() {
flock -n 8 || fatal "bamai PID lock was shared between workers"
flock -n 9 || fatal "apiserver PID lock was shared between workers"
for file in huatuo-bamai.pid huatuo-apiserver.pid huatuo-toolstream.sock; do
 printf '%s' "$name" > "/var/run/$file"
done
if [[ -n $runner_socket_id ]]; then
 [[ $(stat -Lc '%d:%i' /var/run/docker.sock) == "$runner_socket_id" ]] || fatal "host Docker socket was hidden"
fi
if [[ -n $runner_nested_mount ]]; then
 [[ $(stat -Lc '%d:%i' "/var/run$runner_nested_mount") == "$runner_nested_id" ]] || fatal "nested runtime mount was hidden"
fi
printf '%s\n' "$HUATUO_BAMAI_ADDR" > "$ROOT_DIR/$name.address"
touch "$ROOT_DIR/$name.started"
peer=test_metrics.sh
[[ $name != test_metrics.sh ]] || peer=test_node_config_api.sh
wait_until 5 0.05 test -f "$ROOT_DIR/$peer.started"
for file in huatuo-bamai.pid huatuo-apiserver.pid huatuo-toolstream.sock; do
 [[ $(< "/var/run/$file") == "$name" ]] || fatal "worker overwrote another case runtime file"
done
}
assert_runner_isolation
EOF
	cp "${RUNNER_FIXTURE}/integration/"test_{metrics,node_config_api}.sh
	assert_runner_result integration parallel_isolation 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' -j 2
	[[ $(cat "${RUNNER_FIXTURE}/"*.address | sort -u | wc -l) == 2 ]] || fatal "parallel workers shared a daemon port"

}

assert_runner_inherited_environment() (
	local fixture=${RUNNER_FIXTURE} suite run log report previous=""
	cat > "${fixture}/integration/test_probe.sh" << 'EOF'
set -euo pipefail
source "$ROOT_DIR/integration/lib.sh"
assert_probe_workspace() {
 [[ $HUATUO_BAMAI_TEST_TMPDIR == "$RUNNER_OUTPUT_DIR"/test_probe.* ]] || fatal "case workspace is outside its invocation directory: $HUATUO_BAMAI_TEST_TMPDIR"
}
assert_probe_workspace
EOF
	cp "${fixture}/integration/test_probe.sh" "${fixture}/e2e/"
	bash -euc '
	 unset __HUATUO_ENV_SH_LOADED RUNNER_OUTPUT_DIR
	 source "$1/integration/env.sh"
	 printf "%s" "$HUATUO_BAMAI_TEST_TMPDIR" > "$1/preloaded-workspace"
	 for suite in integration e2e; do
	  for run in 1 2; do
	   bash "$1/$suite/run.sh" test_probe.sh > "$1/$suite-$run.log" 2>&1
	  done
	 done
	' inherited-env "${fixture}" || fatal "runner failed with a preloaded environment; see ${fixture}"
	local -a reports=()
	for suite in integration e2e; do
		for run in 1 2; do
			log="${fixture}/${suite}-${run}.log"

			report=$(assert_runner_summary "${log}" | jq -r .results_path)
			for previous in "${reports[@]}"; do [[ ${report} != "${previous}" ]] || fatal "invocations reused report ${report}"; done
			reports+=("${report}")
			if [[ ${suite} == integration ]]; then
				[[ ! -e ${report%/*} ]] || fatal "${suite}/${run}: successful integration directory was retained: ${report%/*}"
			else
				jq -e --arg suite "${suite}" '.suite == $suite and .status == "completed" and .exit_code == 0 and .execution_counts == {total:1,passed:1,failed:0,skipped:0} and .test_executions[0].result == "passed"' "${report}" > /dev/null || fatal "${suite}/${run}: report disagrees with execution: ${report}"
			fi
		done
	done
	[[ ! -e $(< "${fixture}/preloaded-workspace")/test_run_results.json ]] || fatal "runner wrote a report into the preloaded workspace"
)

assert_runner_namespaces() {
	runner_prepare_fixture
	rm -f "$RUNNER_FIXTURE/integration/"test_*.sh "$RUNNER_FIXTURE/e2e/"test_*.sh
	local profile suite report
	export runner_parent_net=$(readlink /proc/self/ns/net)
	export runner_parent_pid=$(readlink /proc/self/ns/pid)
	for suite in integration e2e; do
		cat > "$RUNNER_FIXTURE/$suite/test_metrics.sh" << 'EOF'
set -euo pipefail
source "$ROOT_DIR/integration/lib.sh"
assert_case_namespaces() {
 printf "%s\n" "$HUATUO_BAMAI_ADDR" >> "$ROOT_DIR/execution-addresses"
 [[ $(< "$HUATUO_BAMAI_TEST_TMPDIR/port-namespace") == "$(readlink /proc/self/ns/net)" ]] || fatal "port allocation ran outside the execution namespace"
 [[ $HUATUO_BAMAI_ADDR == "$HUATUO_BAMAI_DEFAULT_ADDR" ]] || fatal "execution address was not inherited"
 [[ /var/run -ef $HUATUO_BAMAI_TEST_TMPDIR/run ]] || fatal "case does not own /var/run"
 [[ $(readlink /proc/self/ns/mnt) != "$runner_parent_mount" ]] || fatal "case shares parent mount namespace"
 if [[ $NAMESPACE_PROFILE == net ]]; then
  [[ $(readlink /proc/self/ns/net) != "$runner_parent_net" ]] || fatal "network namespace was not isolated"
  ip -j link show lo | jq -e '.[0].flags | index("UP") != null' >/dev/null || fatal "loopback is down"
  for proxy_var in http_proxy https_proxy all_proxy ftp_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY FTP_PROXY no_proxy NO_PROXY; do
   [[ ! -v $proxy_var ]] || fatal "network namespace inherited $proxy_var"
  done
 else
  [[ $(readlink /proc/self/ns/net) == "$runner_parent_net" ]] || fatal "host network visibility was lost"
  [[ ${http_proxy:-} == http://127.0.0.1:9 ]] || fatal "non-network case lost its proxy environment"
 fi
 if [[ $NAMESPACE_PROFILE == pid ]]; then
  [[ $(readlink /proc/self/ns/pid) != "$runner_parent_pid" ]] || fatal "PID namespace was not isolated"
  [[ $(readlink /proc/1/ns/pid) == "$(readlink /proc/self/ns/pid)" ]] || fatal "procfs does not match PID namespace"
 else
  [[ $(readlink /proc/self/ns/pid) == "$runner_parent_pid" ]] || fatal "host process visibility was lost"
 fi
 if [[ $TEST_LOG_TAG == E2E ]]; then
  [[ $(< "$HUATUO_BAMAI_TEST_TMPDIR/service-namespace") == "$(readlink /proc/self/ns/mnt)" ]] || fatal "E2E preparation used a different namespace"
 fi
}
assert_case_namespaces
EOF
		cp "$RUNNER_FIXTURE/$suite/test_metrics.sh" "$RUNNER_FIXTURE/$suite/test_node_config_api.sh"
	done
	for profile in mount net pid; do
		local namespaces=mount
		[[ $profile == mount ]] || namespaces="mount $profile"
		printf '\nrunner_test_namespaces=(["integration/test_metrics.sh"]="%s" ["integration/test_node_config_api.sh"]="%s" ["e2e/test_metrics.sh"]="%s")\n' "$namespaces" "$namespaces" "$namespaces" >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
		for suite in integration e2e; do
			http_proxy=http://127.0.0.1:9 HTTPS_PROXY=http://127.0.0.1:9 ALL_PROXY=http://127.0.0.1:9 \
				NAMESPACE_PROFILE=$profile assert_runner_result "$suite" "namespace-$profile" 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' test_metrics.sh 2
		done
		http_proxy=http://127.0.0.1:9 NAMESPACE_PROFILE=$profile assert_runner_result integration "namespace-parallel-$profile" 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' -j 2
		: > "$RUNNER_FIXTURE/execution-addresses"
		http_proxy=http://127.0.0.1:9 NAMESPACE_PROFILE=$profile assert_runner_result integration "namespace-repeat-$profile" 0 '{"total":2,"passed":2,"skipped":0,"failed":0}' -j 2 test_metrics.sh 2
		[[ $(sort -u "$RUNNER_FIXTURE/execution-addresses" | wc -l) == 2 ]] || fatal "repeated executions reused a slot port"

	done
	# Exercise all metadata registries, not just namespace declarations.
	local table
	for table in runner_test_groups runner_shared_storage_tests runner_test_bamai_startup; do
		printf '\n%s["integration/test_metrics.sh"]=invalid\n' "$table" >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
		assert_runner_result integration "invalid-$table" 1 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_metrics.sh
		printf '\nunset "%s[integration/test_metrics.sh]"\n' "$table" >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
		printf '\n%s["integration/test_absent.sh"]=1\n' "$table" >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
		assert_runner_result integration "unknown-$table" 1 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_metrics.sh
		printf '\nunset "%s[integration/test_absent.sh]"\n' "$table" >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
	done
	# Invalid declarations fail before any case starts.
	printf '\nrunner_test_namespaces=(["integration/test_metrics.sh"]="mount invalid")\n' >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
	assert_runner_result integration invalid_namespaces 1 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_metrics.sh
	printf '\nrunner_test_namespaces=(["integration/test_absent.sh"]="mount")\n' >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
	assert_runner_result integration unknown_namespace_case 1 '{"total":1,"passed":0,"skipped":1,"failed":0}' test_metrics.sh
	printf '\nrunner_test_namespaces=()\n' >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
	cat > "$RUNNER_FIXTURE/bin/unshare" << 'EOF'
#!/usr/bin/env bash
if [[ $1 == --mount ]]; then exit 23; fi
exec /usr/bin/unshare "$@"
EOF
	chmod +x "$RUNNER_FIXTURE/bin/unshare"
	PATH="$RUNNER_FIXTURE/bin:$PATH" assert_runner_result integration case_namespace_failure 1 '{"total":1,"passed":0,"skipped":0,"failed":1}' test_metrics.sh
	report=$(assert_runner_summary "$HUATUO_BAMAI_TEST_TMPDIR/integration-case_namespace_failure.log" | jq -r .results_path)
	jq -e '.test_executions[0] | .result == "failed" and .exit_code == null' "$report" > /dev/null || fatal "namespace creation failure fabricated a test exit code"
	rm -f "$RUNNER_FIXTURE/bin/unshare"
	# Exercise raw exit codes, reason ownership and INT/TERM in real net/PID contexts.
	touch "$RUNNER_FIXTURE/integration/test_report.sh"
	for profile in net pid; do
		printf '\nrunner_test_namespaces=(["integration/test_report.sh"]="mount %s")\n' "$profile" >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
		assert_runner_reports
	done
}

assert_runner_pid_cancellation() (
	local pid="" status=0 report namespace
	trap 'if [[ -n $pid ]]; then stop_by_process_group "$pid" 1 || true; fi' EXIT
	cat > "$RUNNER_FIXTURE/integration/test_report.sh" << 'EOF'
set -euo pipefail
source "$ROOT_DIR/integration/lib.sh"
trap '' TERM
readlink /proc/self/ns/pid > "$ROOT_DIR/forced-namespace"
sleep 30 &
wait "$!"
EOF
	printf '\nrunner_test_namespaces=(["integration/test_report.sh"]="mount pid")\n' >> "$RUNNER_FIXTURE/integration/lib_runner.sh"
	rm -f "$RUNNER_FIXTURE/forced-namespace"
	set -m
	bash "$RUNNER_FIXTURE/integration/run.sh" test_report.sh > "$RUNNER_FIXTURE/forced.log" 2>&1 &
	pid=$!
	set +m
	wait_until 5 0.05 test -s "$RUNNER_FIXTURE/forced-namespace" || fatal "PID cancellation fixture did not start"
	namespace=$(< "$RUNNER_FIXTURE/forced-namespace")
	namespace=${namespace#*[}
	namespace=${namespace%]}
	kill -TERM "$pid"
	wait_until 10 0.05 process_exited "$pid" || fatal "PID cancellation exceeded the grace period"
	wait "$pid" || status=$?
	pid=""
	[[ $status == 143 ]] || fatal "forced PID cancellation exit=$status, expected=143"
	! lsns -t pid -n -o NS | awk -v ns="$namespace" '$1 == ns {found=1} END {exit !found}' || fatal "cancelled PID namespace still has live processes: $namespace"
	report=$(assert_runner_summary "$RUNNER_FIXTURE/forced.log" | jq -r .results_path)
	jq -e '.status == "interrupted" and .exit_code == 143 and .test_executions[0].result == "skipped" and .test_executions[0].exit_code == null' "$report" > /dev/null || fatal "forced termination fabricated a case exit code"
)
