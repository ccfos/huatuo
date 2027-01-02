#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

cpu_stat_restart_daemon() {
	local signal=${1:-TERM}
	if [[ -f ${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid ]]; then
		assert_huatuo_bamai_shutdown_with_signal "${signal}"
		assert_huatuo_bamai_log_clean || fatal "cpu_stat daemon has unexpected errors"
		cp "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "${CPU_STAT_DIR}/daemon-${cpu_stat_daemon_generation}.log"
	fi
	cpu_stat_daemon_generation=$((cpu_stat_daemon_generation + 1))
	integration_huatuo_bamai_start write_config_bamai_cpu_stat \
		--region e2e --disable-storage
}

cpu_stat_command() {
	local name=$1 mode=$2 milli=$3 workers=${4:-1}
	cpu_stat_generation=$((cpu_stat_generation + 1))
	printf '%s %s %s %s\n' "${mode}" "${milli}" "${workers}" "${cpu_stat_generation}" > "${CPU_STAT_DIR}/${name}.command.next"
	mv "${CPU_STAT_DIR}/${name}.command.next" "${CPU_STAT_DIR}/${name}.command"
	if [[ ${name} == host && -n ${cpu_stat_host_pid} ]]; then
		wait_until 10 1 cpu_load_ready "${CPU_STAT_DIR}/host-workload.log" "${cpu_stat_generation}" \
			|| fatal "host stress-ng workload did not acknowledge its command"
	fi
}

cpu_stat_command_ready() {
	kubectl --request-timeout=5s logs -n "${CPU_STAT_NS}" "$1" -c worker --tail=5 | grep -Fxq "ready $2"
}

cpu_stat_settled_phase() {
	local name=$1 phase=$2
	cpu_stat_command "${name}" idle 0
	# Acknowledge idle only after stress-ng has reaped its workers.
	wait_until 10 1 cpu_stat_command_ready "${name}" "${cpu_stat_generation}" \
		|| fatal "workers did not stop in Pod ${name}; inspect its worker logs"
	cpu_stat_target "${name}" 0 -1 | jq -s '.' > "${CPU_STAT_DIR}/quota-targets.json"
	cpu_stat_measure "${phase}" "${CPU_STAT_DIR}/quota-targets.json" --counter-mode settled --counter-only
}

cpu_stat_create() {
	local name=$1 quota=$2 cpus=${3:-${CPU_STAT_CPU}}
	cpu_stat_command "${name}" idle 0
	jq -n --arg name "${name}" --arg ns "${CPU_STAT_NS}" --arg app "${CPU_STAT_PREFIX}" \
		--arg node "${CPU_STAT_NODE}" --arg image "${CPU_LOAD_IMAGE}" --arg dir "${CPU_STAT_DIR}" --arg quota "${quota}" '
		{apiVersion: "v1", kind: "Pod", metadata: {name: $name, namespace: $ns, labels: {app: $app}},
		 spec: {nodeName: $node, terminationGracePeriodSeconds: 2,
		   containers: [{name: "worker", image: $image, imagePullPolicy: "Never",
		     command: ["/work/cpu-load", "load", "--control", ("/work/" + $name + ".command")],
		     resources: {requests: {cpu: "100m", memory: "16Mi"}, limits: {cpu: $quota, memory: "64Mi"}},
		     volumeMounts: [{name: "work", mountPath: "/work", readOnly: true}]}],
		   volumes: [{name: "work", hostPath: {path: $dir, type: "Directory"}}]}}
	' > "${CPU_STAT_DIR}/${name}.json"
	kubectl --request-timeout=20s create -f "${CPU_STAT_DIR}/${name}.json"
	kubectl wait --for=condition=Ready pod -n "${CPU_STAT_NS}" "${name}" --timeout=90s
	assert_huatuo_bamai_containers_present "${CPU_STAT_NS}" "^${name}$" 1
	cpu_stat_target "${name}" -1 -1 > "${CPU_STAT_DIR}/${name}-target.json"
	local cpuset cpu quota_actual
	cpuset=$(cgroup_find_container "${CPU_STAT_CPUSET_ROOT}" "$(kubelet_container_ids "${CPU_STAT_NS}" "^${name}$")") \
		|| fatal "test Pod cpuset cgroup missing: ${name}"
	echo "${cpus}" > "${cpuset}/cpuset.cpus"
	local effective=cpuset.cpus
	[[ ${CPU_STAT_V2} != true ]] || effective=cpuset.cpus.effective
	assert_eq "$(< "${cpuset}/${effective}")" "${cpus}" "test Pod effective cpuset" || fatal "Pod was not pinned to the selected CPUs"
	cpu=$(jq -r '.CPUPath' "${CPU_STAT_DIR}/${name}-target.json")
	if [[ ${CPU_STAT_V2} == true ]]; then
		quota_actual=$(awk '{print $1/$2}' "${cpu}/cpu.max")
	else
		quota_actual=$(awk -v period="$(< "${cpu}/cpu.cfs_period_us")" '{print $1/period}' "${cpu}/cpu.cfs_quota_us")
	fi
	assert_eq "${quota_actual}" "${quota}" "test Pod quota" || fatal "kernel quota does not match Pod limit"
}

assert_cpu_stat_quota() {
	local cpu=$1 burst_file=$2 quota period parent_quota parent_period burst
	if [[ ${CPU_STAT_V2} == true ]]; then
		read -r quota period < "${cpu}/cpu.max" || return 1
		read -r parent_quota parent_period < "${cpu}/../cpu.max" || return 1
	else
		read -r quota < "${cpu}/cpu.cfs_quota_us" || return 1
		read -r period < "${cpu}/cpu.cfs_period_us" || return 1
		read -r parent_quota < "${cpu}/../cpu.cfs_quota_us" || return 1
		read -r parent_period < "${cpu}/../cpu.cfs_period_us" || return 1
	fi
	log_info "quota Pod: cpuset=${CPU_STAT_CPUS} quota_us=${quota} period_us=${period} parent_quota_us=${parent_quota} parent_period_us=${parent_period}" >&2
	[[ ${period} =~ ^[1-9][0-9]*$ && ${parent_period} =~ ^[1-9][0-9]*$ ]] || return 1
	assert_eq "${quota}" "$((2 * period))" "container 2C quota in ${cpu}" || return 1
	assert_eq "${parent_quota}" "$((3 * parent_period))" "Pod 3C quota in ${cpu}/.." || return 1
	if [[ -f ${cpu}/${burst_file} ]]; then
		read -r burst < "${cpu}/${burst_file}" || return 1
		log_info "quota Pod: ${burst_file}=${burst}" >&2
	fi
}

cpu_stat_quota_scenarios() {
	if [[ -z ${CPU_STAT_CPUS} ]]; then
		log_warn "SKIP subcases: 2C throttling/burst workloads require at least three allowed CPUs"
		return
	fi
	local name="${CPU_STAT_PREFIX}-quota" cpu parent period parent_period burst_file burst_time
	cpu_stat_create "${name}" 2 "${CPU_STAT_CPUS}"
	cpu=$(jq -r '.CPUPath' "${CPU_STAT_DIR}/${name}-target.json")
	parent=$(dirname "${cpu}")
	# Only widen this test Pod's parent: otherwise its 2C cap masks leaf bursts.
	if [[ ${CPU_STAT_V2} == true ]]; then
		read -r _ period < "${cpu}/cpu.max"
		read -r _ parent_period < "${parent}/cpu.max"
		echo "$((3 * parent_period)) ${parent_period}" > "${parent}/cpu.max"
		burst_file=cpu.max.burst
		burst_time=burst_usec
	else
		period=$(< "${cpu}/cpu.cfs_period_us")
		parent_period=$(< "${parent}/cpu.cfs_period_us")
		echo "$((3 * parent_period))" > "${parent}/cpu.cfs_quota_us"
		burst_file=cpu.cfs_burst_us
		burst_time=burst_time
	fi
	[[ ! -f ${cpu}/${burst_file} ]] || echo 0 > "${cpu}/${burst_file}"
	assert_cpu_stat_quota "${cpu}" "${burst_file}" 2>&1 | tee "${CPU_STAT_DIR}/quota-config.log" || fatal "invalid initial quota in ${cpu}"
	cpu_stat_target "${name}" 100 -1 | jq -s '.' > "${CPU_STAT_DIR}/quota-targets.json"
	cpu_stat_command "${name}" user 1000
	cpu_stat_measure quota-below-limit "${CPU_STAT_DIR}/quota-targets.json" --counter-mode stable --counter-only

	cpu_stat_target "${name}" 200 -1 | jq -s '.' > "${CPU_STAT_DIR}/quota-targets.json"
	cpu_stat_command "${name}" user 0 3
	cpu_stat_measure quota-throttling "${CPU_STAT_DIR}/quota-targets.json" --counter-mode throttled --counter-only
	assert_cpu_stat_quota "${cpu}" "${burst_file}" 2>&1 | tee -a "${CPU_STAT_DIR}/quota-config.log" || fatal "invalid throttling quota in ${cpu}"
	cpu_stat_settled_phase "${name}" quota-throttling-settled

	if [[ -f ${cpu}/${burst_file} ]] && grep -q '^nr_bursts ' "${cpu}/cpu.stat" && grep -q "^${burst_time} " "${cpu}/cpu.stat"; then
		echo "$((2 * period))" > "${cpu}/${burst_file}"
		assert_cpu_stat_quota "${cpu}" "${burst_file}" 2>&1 | tee -a "${CPU_STAT_DIR}/quota-config.log" || fatal "invalid burst quota in ${cpu}"
		cpu_stat_target "${name}" -1 -1 | jq -s '.' > "${CPU_STAT_DIR}/quota-targets.json"
		# Each pulse runs 3 workers for 200ms, then idles 300ms to refill.
		cpu_stat_command "${name}" burst 0 3
		cpu_stat_measure quota-burst "${CPU_STAT_DIR}/quota-targets.json" --counter-mode burst --counter-only
		assert_eq "$(< "${cpu}/${burst_file}")" "$((2 * period))" "container burst budget" || fatal "burst budget was overwritten"
		cpu_stat_settled_phase "${name}" quota-burst-settled
	else
		log_warn "SKIP subcase: kernel does not expose ${burst_file} and both burst counters"
	fi
	cpu_stat_target "${name}" 0 -1 | jq -s '.' > "${CPU_STAT_DIR}/quota-targets.json"
	cpu_stat_measure quota-idle-recovery "${CPU_STAT_DIR}/quota-targets.json" --counter-mode stable --counter-only
	assert_cpu_stat_quota "${cpu}" "${burst_file}" 2>&1 | tee -a "${CPU_STAT_DIR}/quota-config.log" || fatal "invalid idle quota in ${cpu}"
}

cpu_stat_target() {
	local name=$1 expected_cpu=$2 expected_wait=$3 id cpu usage
	id=$(kubelet_container_ids "${CPU_STAT_NS}" "^${name}$")
	cpu=$(cgroup_find_container "${CPU_STAT_CPU_ROOT}" "${id}") || fatal "CPU cgroup missing for ${name}"
	usage=$(cgroup_find_container "${CPU_STAT_USAGE_ROOT}" "${id}") || fatal "CPU accounting cgroup missing for ${name}"
	jq -n --arg id "${id}" --arg pod "${name}" --arg ns "${CPU_STAT_NS}" --arg cpu "${cpu}" --arg usage "${usage}" \
		--argjson expected_cpu "${expected_cpu}" --argjson expected_wait "${expected_wait}" \
		'{ID: $id, Pod: $pod, Container: "worker", Namespace: $ns, CPUPath: $cpu, UsagePath: $usage,
		  ExpectedCPU: $expected_cpu, ExpectedWait: $expected_wait}'
}

cpu_stat_measure() {
	local phase=$1 targets=$2 start
	shift 2
	start=$(($(wc -l < "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log") + 1))
	log_info "cpu_stat phase: ${phase}"
	# Container discovery and the first wait-percent baseline can lag HTTP readiness.
	wait_until 60 1 cpu_stat_ready "${targets}" "${CPU_STAT_DIR}/${phase}-ready.json" \
		|| fatal "${phase}: target cpu_stat metrics did not become ready; inspect ${CPU_STAT_DIR}/${phase}-ready.json"
	cpu_stat_collect "${targets}" "${CPU_STAT_DIR}/${phase}" "$@" 2>&1 | tee "${CPU_STAT_DIR}/${phase}.log"
	cpu_stat_log_samples "${CPU_STAT_DIR}/${phase}/samples.json" | tee -a "${CPU_STAT_DIR}/${phase}.log"
	assert_cpu_stat_samples "${CPU_STAT_DIR}/${phase}/samples.json" || fatal "${phase}: invalid cpu_stat samples in ${CPU_STAT_DIR}/${phase}/samples.json"
	assert_cpu_stat_result "${CPU_STAT_DIR}/${phase}/result.json" 2>&1 | tee -a "${CPU_STAT_DIR}/${phase}.log" \
		|| fatal "${phase}: unexpected workload, wait percentage or counter growth in ${CPU_STAT_DIR}/${phase}/result.json"
	assert_cpu_stat_logs "${start}" || fatal "${phase}: unexpected daemon diagnostic in ${CPU_STAT_DIR}/steady.log"
}

cpu_stat_single_phase() {
	local phase=$1 expected_cpu=$2 expected_wait=$3
	shift 3
	cpu_stat_target "${CPU_STAT_POD_A}" "${expected_cpu}" "${expected_wait}" | jq -s '.' > "${CPU_STAT_DIR}/targets.json"
	cpu_stat_measure "${phase}" "${CPU_STAT_DIR}/targets.json" "$@"
}
