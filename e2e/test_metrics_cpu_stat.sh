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

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_cgroup.sh"
source "${ROOT_DIR}/e2e/lib.sh"
source "${ROOT_DIR}/e2e/lib_cpu_load.sh"
source "${ROOT_DIR}/integration/lib_cpu_metrics.sh"
source "${ROOT_DIR}/integration/lib_cpu_reference.sh"
source "${ROOT_DIR}/integration/lib_cpu_stat.sh"
source "${ROOT_DIR}/e2e/lib_cpu_stat_workload.sh"

require_commands kubectl jq findmnt ss taskset getconf
require_readable "${KUBELET_CERT}" "${KUBELET_KEY}"
readonly CPU_STAT_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/cpu-stat"
readonly CPU_STAT_LOAD="${CPU_STAT_DIR}/cpu-load"
readonly CPU_STAT_NS="${BUSINESS_POD_NS}"
readonly CPU_STAT_PREFIX="cpu-stat-${BASHPID}-${RANDOM}"
readonly CPU_STAT_LABEL="app=${CPU_STAT_PREFIX}"
cpu_stat_schedstats_original=""
cpu_stat_disabled=false
cpu_stat_wait=false
cpu_stat_host_pid=""
cpu_stat_host_cgroup=""
cpu_stat_generation=0
cpu_stat_daemon_generation=0
mkdir -p "${CPU_STAT_DIR}"
chmod 755 "${CPU_STAT_DIR}"
"${HUATUO_BAMAI_BIN}" --version > "${CPU_STAT_DIR}/bamai-version.txt"
uname -a > "${CPU_STAT_DIR}/kernel.txt"

cpu_stat_cleanup() {
	local status=$?
	trap - EXIT
	stop_and_wait_by_pid "${cpu_stat_host_pid}" || true
	if [[ -n ${cpu_stat_host_cgroup} ]]; then
		rmdir "${cpu_stat_host_cgroup}" || status=1
	fi
	if [[ ${status} -ne 0 && ${status} -ne 77 ]]; then
		kubectl --request-timeout=10s describe pod -n "${CPU_STAT_NS}" -l "${CPU_STAT_LABEL}" \
			> "${CPU_STAT_DIR}/pods-failure.txt" 2>&1 || true
	fi
	kubectl --request-timeout=30s delete pod -n "${CPU_STAT_NS}" -l "${CPU_STAT_LABEL}" \
		--ignore-not-found --timeout=30s || status=1
	cpu_reference_stop || status=1
	huatuo_bamai_stop || status=1
	if [[ -n ${cpu_stat_schedstats_original} ]]; then
		sysctl -q -w "kernel.sched_schedstats=${cpu_stat_schedstats_original}" || status=1
		[[ $(sysctl -n kernel.sched_schedstats) == "${cpu_stat_schedstats_original}" ]] || status=1
	fi
	exit "${status}"
}
trap cpu_stat_cleanup EXIT

cpu_load_prepare "${CPU_STAT_DIR}"
cpu_metrics_prepare
cpu_reference_start "${CPU_STAT_DIR}"

CPU_STAT_NODE=$(kubelet_pods_json | jq -er '[.items[].spec.nodeName] | unique | if length == 1 then .[0] else error("cannot identify local kubelet node") end')
CPU_STAT_CPU=$(awk '/Cpus_allowed_list/ { n=split($2, cpus, /[-,]/); print cpus[n] }' /proc/self/status)
CPU_STAT_CPUS=$(awk '/Cpus_allowed_list/ {
	n=split($2, ranges, ","); count=0
	for (i=1; i<=n; i++) {
		m=split(ranges[i], ends, "-"); last=(m==2 ? ends[2] : ends[1])
		for (cpu=ends[1]; cpu<=last; cpu++) cpus[++count]=cpu
	}
	if (count<3) exit
	a=cpus[count-2]; b=cpus[count-1]; c=cpus[count]
	if (b==a+1 && c==b+1) print a "-" c
	else if (b==a+1) print a "-" b "," c
	else if (c==b+1) print a "," b "-" c
	else print a "," b "," c
}' /proc/self/status)
CPU_STAT_CPU_ROOT=$(findmnt -rn -t cgroup -O cpu -o TARGET || true)
CPU_STAT_V2=false
if [[ -n ${CPU_STAT_CPU_ROOT} ]]; then
	CPU_STAT_USAGE_ROOT=$(findmnt -rn -t cgroup -O cpuacct -o TARGET)
	CPU_STAT_CPUSET_ROOT=$(findmnt -rn -t cgroup -O cpuset -o TARGET)
	CPU_STAT_WEIGHT_FILE=cpu.shares
else
	CPU_STAT_V2=true
	CPU_STAT_CPU_ROOT=$(findmnt -rn -t cgroup2 -o TARGET) || skip "CPU cgroup controller is not mounted"
	CPU_STAT_USAGE_ROOT=${CPU_STAT_CPU_ROOT}
	CPU_STAT_CPUSET_ROOT=${CPU_STAT_CPU_ROOT}
	CPU_STAT_WEIGHT_FILE=cpu.weight
fi
CPU_STAT_PORT=${HUATUO_BAMAI_ADDR##*:}
CPU_STAT_KUBELET_PORT=${KUBELET_PODS_API##*:}
CPU_STAT_KUBELET_PORT=${CPU_STAT_KUBELET_PORT%%/*}
readonly CPU_STAT_NODE CPU_STAT_CPU CPU_STAT_CPUS CPU_STAT_V2 CPU_STAT_WEIGHT_FILE
readonly CPU_STAT_CPU_ROOT CPU_STAT_USAGE_ROOT CPU_STAT_CPUSET_ROOT CPU_STAT_PORT CPU_STAT_KUBELET_PORT
log_info "cpu_stat: cgroup_v2=${CPU_STAT_V2} CPU=${CPU_STAT_CPU}"

cpu_stat_log_samples() {
	jq -r '
  select(.Options.CounterMode != "unthrottled") | .Samples as $all | .Targets as $targets |
  range(0; $all | length) as $j | range(0; $targets | length) as $i |
  ["nr_throttled","throttled_time","nr_bursts","burst_time"][] as $name |
  $all[$j].Raw[$i].Fields as $raw | $all[$j].Metrics[$i] as $metric |
  if $raw | has($name) then
   "\($targets[$i].Pod) sample=\($j) \($name) metric=\($metric[$name]) reference=\($raw[$name]) metric_delta=\(if $j == 0 then 0 else $metric[$name] - $all[$j - 1].Metrics[$i][$name] end) reference_delta=\(if $j == 0 then 0 else $raw[$name] - $all[$j - 1].Raw[$i].Fields[$name] end)"
  else "\($targets[$i].Pod) sample=\($j) \($name)=unavailable" end
 ' "$1"
}

assert_cpu_stat_result() {
	local file=$1
	# Under contention, stress-ng may consume less CPU than its requested load.
	# Both tasks stay on one CPU, so the competitor's CPU time predicts Pod wait.
	# Require contention above the 2 pp metric/reference comparison tolerance.
	jq -r 'select(.Options.WorkerPID > 0) |
  "host worker cpu=\(.WorkerCPU)% expected_pod_cpu=\(100 - .WorkerCPU)% expected_pod_wait=\(.WorkerCPU)%"' "${file}" >&2 || return 1
	jq -r '.Options as $o | .Windows[] |
  "\(.Target.Pod) seconds=\(.Seconds) cpu=\(.CPU)% wait_metric=\(.WaitMetric)% wait_reference=\(.WaitReference)%",
  (if $o.CounterMode != "unthrottled" then .Deltas | to_entries[] | "delta_\(.key)=\(.value)" else empty end)' "${file}" >&2 || return 1
	jq -se '
  if length == 1 then .[0] else error("expected one cpu_stat result") end |
  .Options as $o | .WorkerCPU as $worker |
  (.Windows | length) > 0 and all(.Windows[]; . as $window |
   (if $o.WorkerPID > 0 then 100 - $worker else .Target.ExpectedCPU end) as $cpu |
   (if $o.WorkerPID > 0 then $worker else .Target.ExpectedWait end) as $wait |
   ($cpu < 0 or (.CPU - $cpu | fabs) <= 10)
   and (if $o.Wait and ($o.CounterOnly | not) then
    (.WaitMetric - .WaitReference | fabs) <= 2
    and ($wait < 0 or (.WaitReference - $wait | fabs) <= 10) else true end)
   and (.Deltas | has("nr_throttled") and has("throttled_time"))
   and (if $o.CounterMode == "burst" then .Deltas | has("nr_bursts") and has("burst_time") else true end)
   and (.Deltas | to_entries | all(.[];
    (.key == "nr_throttled" or .key == "throttled_time") as $throttle |
    .value >= 0
    and (if ($o.CounterMode == "throttled" and $throttle) or ($o.CounterMode == "burst" and ($throttle | not)) then .value > 0 and $window.MetricDeltas[.key] > 0 else true end)
    and (if $o.CounterMode == "stable" or $o.CounterMode == "settled" or ($o.CounterMode == "unthrottled" and $throttle) then .value == 0 else true end))))
  and (if $o.WorkerPID > 0 then $worker > 2 and $worker <= 100 else true end)
 ' "${file}" > /dev/null || return 1
}

cpu_stat_absent() {
	assert_cpu_metrics_absent cpu_stat "$1"
}

cpu_stat_ready() {
	local targets=$1 file=$2
	cpu_metrics_read "${file}" || return 1
	jq -e --arg host "$(hostname)" --argjson wait "${cpu_stat_wait}" --slurpfile targets "${targets}" "${CPU_METRICS_JQ}"'
  . as $metrics | collector_ok(.; "cpu_stat") and all($targets[0][];
   container_labels(.; $host) as $labels |
   all((["nr_throttled", "throttled_time"] + (if $wait then ["wait_sum_percent"] else [] end))[];
    cpu_metric($metrics["huatuo_bamai_cpu_stat_container_" + .]; $labels) >= 0))
 ' "${file}" > /dev/null
}

assert_cpu_stat_logs() {
	local start=$1 file="${CPU_STAT_DIR}/steady.log" status=0
	tail -n "+${start}" "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" > "${file}" || return 1
	assert_log_has_no_failure "${file}" cpu_stat || return 1
	grep -E 'failed to update cpu info|cpu_stat:|panic:' "${file}" >&2 || status=$?
	[[ ${status} == 1 ]]
}

cpu_stat_restart_daemon
readonly CPU_STAT_POD_A="${CPU_STAT_PREFIX}-a" CPU_STAT_POD_B="${CPU_STAT_PREFIX}-b"
cpu_stat_create "${CPU_STAT_POD_A}" 2
cpu_stat_command "${CPU_STAT_POD_A}" user 1000
cpu_stat_a_cpu=$(jq -r '.CPUPath' "${CPU_STAT_DIR}/${CPU_STAT_POD_A}-target.json")
if [[ -r /proc/sys/kernel/sched_schedstats && -w /proc/sys/kernel/sched_schedstats ]] && command -v sysctl > /dev/null; then
	cpu_stat_schedstats_original=$(sysctl -n kernel.sched_schedstats)
	log_info "cpu_stat: schedstats_original=${cpu_stat_schedstats_original}"
	sysctl -q -w kernel.sched_schedstats=0
	[[ $(sysctl -n kernel.sched_schedstats) == 0 ]] || fatal "cannot disable schedstats"
	cpu_stat_single_phase schedstats-disabled 100 -1

	sysctl -q -w kernel.sched_schedstats=1
	[[ $(sysctl -n kernel.sched_schedstats) == 1 ]] || fatal "cannot enable schedstats"
	cp "${cpu_stat_a_cpu}/cpu.stat" "${CPU_STAT_DIR}/schedstats-enabled.stat"
	if grep -q '^wait_sum ' "${cpu_stat_a_cpu}/cpu.stat"; then
		cpu_stat_wait=true
	else
		log_warn "SKIP subcases: kernel cpu.stat does not export wait_sum with schedstats enabled; contention percentages cannot be tested"
	fi
	cpu_stat_single_phase schedstats-enabled 100 0
else
	log_warn "SKIP subcases: kernel.sched_schedstats control is unavailable; schedstats toggles and contention percentages cannot be tested"
	if grep -q '^wait_sum ' "${cpu_stat_a_cpu}/cpu.stat"; then
		cpu_stat_wait=true
	fi
	cpu_stat_single_phase baseline 100 -1
fi

if [[ -n ${cpu_stat_schedstats_original} && ${cpu_stat_wait} == true ]]; then
	cpu_load_prepare_host "${CPU_STAT_DIR}"
	cpu_stat_command host idle 0
	# user.slice and kubepods may have unequal weights. The owned host group
	# shares the Pod's parent; its default weight leaves room for a 40% load.
	cpu_stat_a_parent=$(dirname "${cpu_stat_a_cpu}")
	cpu_stat_host_cgroup="$(dirname "${cpu_stat_a_parent}")/${CPU_STAT_PREFIX}-host"
	mkdir "${cpu_stat_host_cgroup}"
	log_info "host weight=$(< "${cpu_stat_host_cgroup}/${CPU_STAT_WEIGHT_FILE}") Pod weight=$(< "${cpu_stat_a_parent}/${CPU_STAT_WEIGHT_FILE}")"
	taskset -c "${CPU_STAT_CPU}" bash -c 'set -e; echo "$BASHPID" > "$1/cgroup.procs"; shift; exec "$@"' \
		_ "${cpu_stat_host_cgroup}" "${CPU_STAT_LOAD}" host --control "${CPU_STAT_DIR}/host.command" \
		> "${CPU_STAT_DIR}/host-workload.log" 2>&1 &
	cpu_stat_host_pid=$!
	for cpu_stat_percent in 20 40; do
		cpu_stat_command host user "$((cpu_stat_percent * 10))"
		cpu_stat_single_phase "host-contention-${cpu_stat_percent}" -1 -1 \
			--worker-pid "$(cpu_load_worker_pid "${CPU_STAT_DIR}/host-workload.log" "${cpu_stat_generation}")"
	done
	stop_and_wait_by_pid "${cpu_stat_host_pid}" || fatal "host competitor did not exit cleanly"
	cpu_stat_host_pid=""
	rmdir "${cpu_stat_host_cgroup}"
	cpu_stat_host_cgroup=""
	cpu_stat_single_phase host-contention-recovery 100 0

	cpu_stat_create "${CPU_STAT_POD_B}" 2
	cpu_stat_command "${CPU_STAT_POD_B}" user 1000
	cpu_stat_a_parent=$(dirname "${cpu_stat_a_cpu}")
	cpu_stat_b_parent=$(dirname "$(jq -r '.CPUPath' "${CPU_STAT_DIR}/${CPU_STAT_POD_B}-target.json")")
	[[ $(dirname "${cpu_stat_a_parent}") == "$(dirname "${cpu_stat_b_parent}")" ]] || fatal "test Pods are not sibling CPU cgroups"
	for cpu_stat_ratio in '1 1' '1 3' '3 1'; do
		read -r cpu_stat_a_ratio cpu_stat_b_ratio <<< "${cpu_stat_ratio}"
		cpu_stat_base=1024
		[[ ${CPU_STAT_V2} != true ]] || cpu_stat_base=100
		echo "$((cpu_stat_base * cpu_stat_a_ratio))" > "${cpu_stat_a_parent}/${CPU_STAT_WEIGHT_FILE}"
		echo "$((cpu_stat_base * cpu_stat_b_ratio))" > "${cpu_stat_b_parent}/${CPU_STAT_WEIGHT_FILE}"
		cpu_stat_phase="pod-weights-${cpu_stat_a_ratio}-${cpu_stat_b_ratio}"
		{
			log_info "${cpu_stat_phase} before: Pod=${CPU_STAT_POD_A} file=${cpu_stat_a_parent}/${CPU_STAT_WEIGHT_FILE} configured=$((cpu_stat_base * cpu_stat_a_ratio)) actual=$(< "${cpu_stat_a_parent}/${CPU_STAT_WEIGHT_FILE}")"
			log_info "${cpu_stat_phase} before: Pod=${CPU_STAT_POD_B} file=${cpu_stat_b_parent}/${CPU_STAT_WEIGHT_FILE} configured=$((cpu_stat_base * cpu_stat_b_ratio)) actual=$(< "${cpu_stat_b_parent}/${CPU_STAT_WEIGHT_FILE}")"
		} | tee "${CPU_STAT_DIR}/${cpu_stat_phase}-weights.log"
		{
			cpu_stat_target "${CPU_STAT_POD_A}" "$((100 * cpu_stat_a_ratio / (cpu_stat_a_ratio + cpu_stat_b_ratio)))" "$((100 * cpu_stat_b_ratio / (cpu_stat_a_ratio + cpu_stat_b_ratio)))"
			cpu_stat_target "${CPU_STAT_POD_B}" "$((100 * cpu_stat_b_ratio / (cpu_stat_a_ratio + cpu_stat_b_ratio)))" "$((100 * cpu_stat_a_ratio / (cpu_stat_a_ratio + cpu_stat_b_ratio)))"
		} | jq -s '.' > "${CPU_STAT_DIR}/targets.json"
		cpu_stat_measure "${cpu_stat_phase}" "${CPU_STAT_DIR}/targets.json"
		{
			log_info "${cpu_stat_phase} after: Pod=${CPU_STAT_POD_A} file=${cpu_stat_a_parent}/${CPU_STAT_WEIGHT_FILE} actual=$(< "${cpu_stat_a_parent}/${CPU_STAT_WEIGHT_FILE}")"
			log_info "${cpu_stat_phase} after: Pod=${CPU_STAT_POD_B} file=${cpu_stat_b_parent}/${CPU_STAT_WEIGHT_FILE} actual=$(< "${cpu_stat_b_parent}/${CPU_STAT_WEIGHT_FILE}")"
		} | tee -a "${CPU_STAT_DIR}/${cpu_stat_phase}-weights.log"
		assert_eq "$(< "${cpu_stat_a_parent}/${CPU_STAT_WEIGHT_FILE}")" "$((cpu_stat_base * cpu_stat_a_ratio))" "Pod A weight" || fatal "Pod A weight was overwritten"
		assert_eq "$(< "${cpu_stat_b_parent}/${CPU_STAT_WEIGHT_FILE}")" "$((cpu_stat_base * cpu_stat_b_ratio))" "Pod B weight" || fatal "Pod B weight was overwritten"
	done
	cpu_stat_command "${CPU_STAT_POD_B}" idle 0
	cpu_stat_single_phase pod-contention-recovery 100 0
fi

cpu_stat_command "${CPU_STAT_POD_A}" idle 0
cpu_stat_quota_scenarios
cpu_stat_command "${CPU_STAT_POD_A}" user 1000

for cpu_stat_signal in TERM KILL; do
	cpu_stat_restart_daemon "${cpu_stat_signal}"
	cpu_stat_single_phase "daemon-restart-${cpu_stat_signal}" 100 0
done

cpu_stat_old_id=$(kubelet_container_ids "${CPU_STAT_NS}" "^${CPU_STAT_POD_A}$")
cpu_stat_target "${CPU_STAT_POD_A}" -1 -1 | jq -s '.' > "${CPU_STAT_DIR}/deleted-target.json"
kubectl delete pod -n "${CPU_STAT_NS}" "${CPU_STAT_POD_A}" --timeout=30s
assert_huatuo_bamai_containers_absent "deleted cpu_stat Pod" "${cpu_stat_old_id}"
wait_until 30 2 cpu_stat_absent "${CPU_STAT_DIR}/deleted-target.json" \
	|| fatal "deleted Pod still exports cpu_stat metrics"
cpu_stat_create "${CPU_STAT_POD_A}" 2
cpu_stat_command "${CPU_STAT_POD_A}" user 1000
cpu_stat_single_phase pod-recreated 100 0

cpu_stat_disabled=true
cpu_stat_restart_daemon
assert_cpu_collector_disabled cpu_stat || fatal "unselected cpu_stat still exports metrics"
cpu_stat_disabled=false
cpu_stat_restart_daemon
cpu_stat_single_phase selection-reenabled 100 0

# The re-enabled collector is warm. A cache hit may predate the opening
# counter read but must still expose every available series in each response.
# Keep concurrent scrapes outside numeric windows: they advance the baseline.
(cpu_reference_concurrent stat "${CPU_STAT_DIR}/targets.json" "${CPU_STAT_DIR}/concurrent-responses" 8) > "${CPU_STAT_DIR}/concurrent-samples.json" 2> "${CPU_STAT_DIR}/concurrent.log"
assert_cpu_stat_samples "${CPU_STAT_DIR}/concurrent-samples.json" true \
	|| fatal "invalid concurrent cpu_stat samples: ${CPU_STAT_DIR}/concurrent-samples.json"
log_info "cpu_stat E2E passed; artifacts: ${CPU_STAT_DIR}"
