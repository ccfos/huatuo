#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# The standalone and API tests use the same live pods on one local CPU.
set -euo pipefail

kernel_version_le 6 5 || skip "SchedBlame requires Linux 4.18 through 6.5"
kernel_version_le 4 17 && skip "SchedBlame requires Linux 4.18 through 6.5"
# Check concrete prerequisites, not container identity or root filesystem type.
require_commands kubectl crictl jq python3 gcc ip curl awk
require_readable /sys/kernel/btf/vmlinux "${KUBELET_CERT}" "${KUBELET_KEY}"
for event in sched_switch sched_wakeup sched_wakeup_new sched_migrate_task; do
	tracepoint_available sched "${event}" || skip "sched/${event} is unavailable"
done
for event in cgroup_mkdir cgroup_rmdir; do
	tracepoint_available cgroup "${event}" || skip "cgroup/${event} is unavailable"
done
kprobe_available unthrottle_cfs_rq || skip "unthrottle_cfs_rq is unavailable"
readonly WORK_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/workload"
readonly CASE_ID=$(tr -d '-' < /proc/sys/kernel/random/uuid | cut -c1-12)
readonly TEST_NAMESPACE="huatuo-sched-blame-${CASE_ID}"
readonly TARGET_POD="sb-target-${CASE_ID}"
readonly COMPETITOR_POD="sb-competitor-${CASE_ID}"
namespace_created=false

kubectl --request-timeout=10s get nodes -o json \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/nodes.json" || skip "Kubernetes API is unavailable"
ip -j address > "${HUATUO_BAMAI_TEST_TMPDIR}/addresses.json"
TEST_NODE=$(jq -er --slurpfile interfaces "${HUATUO_BAMAI_TEST_TMPDIR}/addresses.json" '
	[$interfaces[0][].addr_info[].local] as $local |
	[.items[] | select(any(.status.addresses[]; .type=="InternalIP" and (.address as $ip | $local | index($ip)!=null))) |
	.metadata.name] | select(length==1) | .[0]' "${HUATUO_BAMAI_TEST_TMPDIR}/nodes.json") || skip "a local Kubernetes node is required"
readonly TEST_NODE
SELECTED_CPU=$(python3 -c 'import os; print(max(cpu for cpu in os.sched_getaffinity(0) if cpu < 512))') \
	|| skip "no allowed CPU fits the SchedBlame CPU limit"
readonly SELECTED_CPU
crictl inspecti "${BUSINESS_POD_IMAGE}" > /dev/null 2>&1 \
	|| skip "test image is not available through CRI: ${BUSINESS_POD_IMAGE}"
curl -fsSk "${CURL_TIMEOUT[@]}" --cert "${KUBELET_CERT}" --key "${KUBELET_KEY}" \
	"${KUBELET_PODS_API}" -o /dev/null \
	|| skip "authenticated local kubelet discovery is unavailable"

start_workload() {
	local pod=$1 mode=$2 runtime_id
	jq -n --arg pod "${pod}" --arg node "${TEST_NODE}" \
		--arg image "${BUSINESS_POD_IMAGE}" --arg fixtures "${WORK_DIR}" \
		--arg cpu "${SELECTED_CPU}" --arg mode "${mode}" '
		{apiVersion:"v1",kind:"Pod",metadata:{name:$pod},spec:{
		  nodeName:$node,restartPolicy:"Never",terminationGracePeriodSeconds:1,
		  serviceAccountName:"workload",automountServiceAccountToken:false,
		  containers:[{name:"workload",image:$image,imagePullPolicy:"Never",
		    command:["/work/load",$cpu,$mode,"/work/compete"],
		    volumeMounts:[{name:"work",mountPath:"/work",readOnly:true}]}],
		  volumes:[{name:"work",hostPath:{path:$fixtures,type:"Directory"}}]}}' \
		> "${HUATUO_BAMAI_TEST_TMPDIR}/${pod}.json"
	kubectl --request-timeout=30s -n "${TEST_NAMESPACE}" create \
		-f "${HUATUO_BAMAI_TEST_TMPDIR}/${pod}.json"
	kubectl --request-timeout=70s -n "${TEST_NAMESPACE}" wait "pod/${pod}" \
		--for=condition=Ready --timeout=60s
	runtime_id=$(kubectl --request-timeout=10s -n "${TEST_NAMESPACE}" get pod "${pod}" \
		-o jsonpath='{.status.containerStatuses[0].containerID}')
	workload_container_id=${runtime_id#*://}
	[[ ${workload_container_id} =~ ^[0-9a-f]{64}$ ]] \
		|| fatal "invalid runtime container ID for ${pod}: ${runtime_id}"
}

prepare_sched_blame_workload() {
	mkdir -p "${WORK_DIR}"
	compile_user_fixture "${ROOT_DIR}/integration/testdata/test_sched_blame.user.c" \
		"${WORK_DIR}/load" -static
	kubectl --request-timeout=30s create namespace "${TEST_NAMESPACE}"
	namespace_created=true
	# Do not race asynchronous creation of the namespace's default service account.
	kubectl --request-timeout=30s -n "${TEST_NAMESPACE}" create serviceaccount workload

	start_workload "${TARGET_POD}" target
	target_container_id=${workload_container_id}
	start_workload "${COMPETITOR_POD}" competitor
}
