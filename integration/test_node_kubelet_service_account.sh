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

# Exercise the default ServiceAccount mount before replacing its Token to test
# request-time reload against the real kubelet.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

readonly KUBELET_SYNC_CUSTOM_CA="${HUATUO_KUBELET_SYNC_TEST_CA:-}"
readonly KUBELET_SYNC_HOST_FIELD="${HUATUO_KUBELET_SYNC_TEST_HOST_FIELD:-status.hostIP}"
readonly KUBELET_SYNC_SERVICE_ACCOUNT_DIR="/var/run/secrets/kubernetes.io/serviceaccount"
readonly KUBELET_SYNC_NAMESPACE="huatuo-kubelet-sync-${BASHPID}-${RANDOM}"
readonly KUBELET_SYNC_WORKDIR="${HUATUO_BAMAI_TEST_TMPDIR}/kubelet-sync"
readonly KUBELET_SYNC_CA="${KUBELET_SYNC_CUSTOM_CA:-${KUBELET_SYNC_WORKDIR}/cluster-ca.crt}"
readonly KUBELET_SYNC_PRIORITY_CLASS="${HUATUO_KUBELET_SYNC_TEST_PRIORITY_CLASS:-}"
readonly KUBELET_SYNC_LOG="${KUBELET_SYNC_WORKDIR}/logs/agent.log"
case ${HUATUO_KUBELET_SYNC_TEST_RBAC_MODE:-} in
Legacy) ;;
"") skip "set HUATUO_KUBELET_SYNC_TEST_RBAC_MODE=Legacy to run against the local kubelet" ;;
*) fatal "HUATUO_KUBELET_SYNC_TEST_RBAC_MODE must be Legacy" ;;
esac
for kubelet_sync_command in kubectl crictl jq curl ip realpath base64; do
	command -v "${kubelet_sync_command}" > /dev/null \
		|| fatal "Legacy ServiceAccount test requires ${kubelet_sync_command}"
done
# The runner overrides the live hostname in its UTS namespace.
KUBELET_SYNC_NODE=${HUATUO_KUBELET_SYNC_TEST_NODE:-}
if [[ -z ${KUBELET_SYNC_NODE} && -r /etc/hostname ]]; then
	KUBELET_SYNC_NODE=$(< /etc/hostname)
fi
readonly KUBELET_SYNC_NODE
[[ -n ${KUBELET_SYNC_NODE} ]] || fatal "set HUATUO_KUBELET_SYNC_TEST_NODE to the local Kubernetes node name"
kubelet_sync_node_json=$(kubectl --request-timeout=5s get node "${KUBELET_SYNC_NODE}" -o json) \
	|| fatal "local Kubernetes node ${KUBELET_SYNC_NODE} is unavailable"
kubelet_sync_interfaces=$(ip -j address)
jq -e --argjson interfaces "${kubelet_sync_interfaces}" '
	[$interfaces[].addr_info[].local] as $local |
	any(.status.addresses[]; .type == "InternalIP" and (.address as $ip | $local | index($ip) != null))
' <<< "${kubelet_sync_node_json}" > /dev/null \
	|| fatal "node ${KUBELET_SYNC_NODE} cannot mount this runner workspace"
case ${KUBELET_SYNC_HOST_FIELD} in
status.hostIP)
	kubelet_sync_host=$(jq -er 'first(.status.addresses[] | select(.type == "InternalIP").address)' <<< "${kubelet_sync_node_json}") \
		|| fatal "Kubernetes node ${KUBELET_SYNC_NODE} has no internal IP"
	;;
spec.nodeName) kubelet_sync_host=${KUBELET_SYNC_NODE} ;;
*) fatal "invalid HUATUO_KUBELET_SYNC_TEST_HOST_FIELD: ${KUBELET_SYNC_HOST_FIELD}" ;;
esac
[[ ${kubelet_sync_host} != *:* ]] || kubelet_sync_host="[${kubelet_sync_host}]"
readonly KUBELET_SYNC_ADDRESS="${kubelet_sync_host}:10250"
mkdir -p "${KUBELET_SYNC_WORKDIR}"
if [[ -z ${KUBELET_SYNC_CUSTOM_CA} ]]; then
	# Probe with the cluster CA expected in the Pod's automatic mount.
	kubectl config view --minify --flatten --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' \
		| base64 --decode > "${KUBELET_SYNC_CA}"
	[[ -s ${KUBELET_SYNC_CA} ]] || fatal "set HUATUO_KUBELET_SYNC_TEST_CA when kubeconfig has no cluster CA"
fi
[[ -r ${KUBELET_SYNC_CA} ]] || fatal "kubelet serving CA is not readable: ${KUBELET_SYNC_CA}"
kubelet_sync_probe_status=$(curl -sS "${CURL_TIMEOUT[@]}" --cacert "${KUBELET_SYNC_CA}" \
	-o /dev/null -w '%{http_code}' "https://${KUBELET_SYNC_ADDRESS}/pods") \
	|| fatal "kubelet TLS probe failed for ${KUBELET_SYNC_ADDRESS}, verify the test host field and serving CA"
[[ ${kubelet_sync_probe_status} == 401 || ${kubelet_sync_probe_status} == 403 ]] \
	|| fatal "kubelet secure endpoint did not require a credential (HTTP ${kubelet_sync_probe_status})"
crictl inspecti "${BUSINESS_POD_IMAGE}" > /dev/null 2>&1 \
	|| fatal "test image is not available through CRI: ${BUSINESS_POD_IMAGE}"
KUBELET_SYNC_PORT=$(allocate_available_port) || fatal "cannot allocate an agent port"
readonly KUBELET_SYNC_PORT

kubelet_sync_namespace_created=false
kubelet_sync_role_created=false
kubelet_sync_binding_created=false

cleanup() {
	local status=$?
	trap - EXIT
	if [[ ${kubelet_sync_namespace_created} == true && ${status} -ne 0 ]]; then
		kubectl --request-timeout=5s -n "${KUBELET_SYNC_NAMESPACE}" describe pods >&2 || true
	fi
	rm -f -- "${KUBELET_SYNC_WORKDIR}/credentials/token" "${KUBELET_SYNC_WORKDIR}/credentials/next" || status=1
	if [[ ${kubelet_sync_binding_created} == true ]]; then
		kubectl --request-timeout=5s delete clusterrolebinding "${KUBELET_SYNC_NAMESPACE}" --ignore-not-found --wait=false || status=1
	fi
	if [[ ${kubelet_sync_role_created} == true ]]; then
		kubectl --request-timeout=5s delete clusterrole "${KUBELET_SYNC_NAMESPACE}" --ignore-not-found --wait=false || status=1
	fi
	if [[ ${kubelet_sync_namespace_created} == true ]]; then
		kubectl --request-timeout=30s delete namespace "${KUBELET_SYNC_NAMESPACE}" --timeout=25s --ignore-not-found || status=1
	fi
	exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

write_config_bamai_kubelet_service_account() {
	write_config_enabled_modules tracing_status
	write_config_bamai_http "127.0.0.1:${KUBELET_SYNC_PORT}"
	write_config_bamai_auth
	cat << EOF
[Pod.KubeletSync]
    Mode = "ServiceAccount"
EOF
	if [[ -n ${KUBELET_SYNC_CUSTOM_CA} ]]; then
		printf '    CredentialFile = "/test/ca.crt"\n'
	fi
}

container_metadata_matches() {
	local id=$1 expected_status=$2 code curl_status=0
	: > "${KUBELET_SYNC_WORKDIR}/container.json" || return 1
	code=$(curl -sS "${CURL_TIMEOUT[@]}" -H "Authorization: Bearer integration-node-token" \
		-o "${KUBELET_SYNC_WORKDIR}/container.json" -w '%{http_code}' \
		"http://127.0.0.1:${KUBELET_SYNC_PORT}/v1/containers/${id}" \
		2> "${KUBELET_SYNC_WORKDIR}/container.err") || curl_status=$?
	printf '%s\n' "${code}" > "${KUBELET_SYNC_WORKDIR}/container-status.log" || return 1
	[[ ${curl_status} == 0 && ${code} == "${expected_status}" ]] || return 1
	case ${code} in
	200) jq -e --arg id "${id}" '.data.id == $id' "${KUBELET_SYNC_WORKDIR}/container.json" > /dev/null ;;
	404) jq -e '.error.code == "container_not_found"' "${KUBELET_SYNC_WORKDIR}/container.json" > /dev/null ;;
	*) return 1 ;;
	esac
}

create_ready_workload() {
	local pod=$1 runtime_id container_id
	kubectl --request-timeout=10s -n "${KUBELET_SYNC_NAMESPACE}" run "${pod}" \
		--image="${BUSINESS_POD_IMAGE}" --restart=Never \
		--overrides="$(jq -nc --arg node "${KUBELET_SYNC_NODE}" --arg priority "${KUBELET_SYNC_PRIORITY_CLASS}" '{spec:{nodeName:$node,priorityClassName:$priority,terminationGracePeriodSeconds:1,automountServiceAccountToken:false}}')" \
		--command -- tail -f /dev/null >&2 || return 1
	kubectl --request-timeout=70s -n "${KUBELET_SYNC_NAMESPACE}" wait "pod/${pod}" --for=condition=Ready --timeout=60s >&2 || return 1
	runtime_id=$(kubectl --request-timeout=10s -n "${KUBELET_SYNC_NAMESPACE}" get pod "${pod}" \
		-o jsonpath='{.status.containerStatuses[0].containerID}') || return 1
	container_id=${runtime_id#*://}
	[[ ${container_id} =~ ^[a-f0-9]{64}$ ]] || fatal "unexpected container ID for ${pod}: ${runtime_id}"
	printf '%s\n' "${container_id}"
}

kubelet_denial_logged() {
	[[ -r ${KUBELET_SYNC_LOG} ]] \
		&& grep -q "pods.*, status: 403.*system:serviceaccount:${KUBELET_SYNC_NAMESPACE}:denied" "${KUBELET_SYNC_LOG}"
}

mkdir -p "${KUBELET_SYNC_WORKDIR}"/{credentials,logs}
chmod 700 "${KUBELET_SYNC_WORKDIR}/credentials"
# The runner's private /var/run may mirror a host secrets symlink. The Pod
# needs its own directory so kubelet can mount ServiceAccount credentials.
if [[ -L ${HUATUO_BAMAI_TEST_TMPDIR}/run/secrets ]]; then
	unlink "${HUATUO_BAMAI_TEST_TMPDIR}/run/secrets"
fi
if [[ -n ${KUBELET_SYNC_CUSTOM_CA} ]]; then
	cp "${KUBELET_SYNC_CA}" "${KUBELET_SYNC_WORKDIR}/ca.crt"
fi
write_config_bamai_kubelet_service_account > "${KUBELET_SYNC_WORKDIR}/bamai.conf"

kubectl --request-timeout=10s create namespace "${KUBELET_SYNC_NAMESPACE}"
kubelet_sync_namespace_created=true
for kubelet_sync_account in agent denied; do
	kubectl --request-timeout=10s -n "${KUBELET_SYNC_NAMESPACE}" create serviceaccount "${kubelet_sync_account}"
done
kubectl --request-timeout=10s create clusterrole "${KUBELET_SYNC_NAMESPACE}" \
	--verb=get --resource=nodes/proxy --resource-name="${KUBELET_SYNC_NODE}"
kubelet_sync_role_created=true
kubectl --request-timeout=10s create clusterrolebinding "${KUBELET_SYNC_NAMESPACE}" \
	--clusterrole="${KUBELET_SYNC_NAMESPACE}" --serviceaccount="${KUBELET_SYNC_NAMESPACE}:agent"
kubelet_sync_binding_created=true

# Let the first kubelet snapshot include a Pod that is already running.
initial_container_id=$(create_ready_workload before-rotation)
phase_start=${SECONDS}
# Pin Pods without scheduling preemption. Retain startup logs even when the
# container runtime removes failed Pods.
jq -n --arg path "${KUBELET_SYNC_WORKDIR}" --arg build "$(realpath "${ROOT_DIR}/_output")" \
	--arg node "${KUBELET_SYNC_NODE}" --arg priority "${KUBELET_SYNC_PRIORITY_CLASS}" \
	--arg image "${BUSINESS_POD_IMAGE}" --arg hostField "${KUBELET_SYNC_HOST_FIELD}" \
	--arg workspace "${HUATUO_BAMAI_TEST_TMPDIR}" '
	[["test",$path,"/test"],["build",$build,"/build"],["proc","/proc","/proc"],
		["sys","/sys","/sys"],["host-run","/var/run",($workspace+"/host-run")],
		["runtime",($workspace+"/run"),"/var/run"],
		["var","/var","/var"],["etc","/etc","/etc"]] as $mounts |
	{apiVersion:"v1",kind:"Pod",metadata:{name:"agent"},spec:{
		nodeName:$node,priorityClassName:$priority,
		hostNetwork:true,hostPID:true,restartPolicy:"Never",terminationGracePeriodSeconds:5,
		serviceAccountName:"agent",
		containers:[{name:"agent",image:$image,securityContext:{privileged:true},
			env:[{name:"KUBELET_HOST",valueFrom:{fieldRef:{fieldPath:$hostField}}}],
			command:["sh","-ec","exec \"$@\" > /test-logs/agent.log 2>&1","agent",
				"/build/bin/huatuo-bamai","--region","dev","--disable-storage","--log-level","debug",
				"--bpf-dir","/build/bpf","--config-dir","/test","--config","bamai.conf"],
			volumeMounts:(($mounts | map({name:.[0],mountPath:.[2],readOnly:(.[0]=="test" or .[0]=="build")}))
				+ [{name:"test",mountPath:"/test-logs",subPath:"logs"}])}],
		volumes:($mounts | map({name:.[0],hostPath:{path:.[1],type:"Directory"}}))
	}}' | kubectl --request-timeout=20s -n "${KUBELET_SYNC_NAMESPACE}" create -f -
wait_until 45 1 container_metadata_matches "${initial_container_id}" 200 || fatal "agent did not discover the initial workload"
if grep -q 'read kubelet configuration from node files' "${KUBELET_SYNC_LOG}"; then
	fatal "agent did not read kubelet configuration through authenticated /configz"
fi
record_test_timing kubelet-sync initial-discovery "${phase_start}"

phase_start=${SECONDS}
umask 077
kubectl --request-timeout=10s -n "${KUBELET_SYNC_NAMESPACE}" create token denied \
	> "${KUBELET_SYNC_WORKDIR}/credentials/token"
# Cover the automatic mount only inside the running agent container.
kubectl --request-timeout=10s -n "${KUBELET_SYNC_NAMESPACE}" exec agent -c agent -- \
	mount -o bind /test/credentials "${KUBELET_SYNC_SERVICE_ACCOUNT_DIR}"
# Removing the fixture gives the controller a cgroup event to refresh on.
kubectl --request-timeout=30s -n "${KUBELET_SYNC_NAMESPACE}" delete pod before-rotation --wait=true --timeout=25s
wait_until 45 2 kubelet_denial_logged || fatal "kubelet did not reject the replacement token with HTTP 403"
container_metadata_matches "${initial_container_id}" 200 || fatal "agent did not retain the old workload during kubelet denial"
record_test_timing kubelet-sync rejected-token "${phase_start}"

phase_start=${SECONDS}
kubectl --request-timeout=10s -n "${KUBELET_SYNC_NAMESPACE}" create token agent \
	--bound-object-kind Pod --bound-object-name agent > "${KUBELET_SYNC_WORKDIR}/credentials/next"
mv "${KUBELET_SYNC_WORKDIR}/credentials/next" "${KUBELET_SYNC_WORKDIR}/credentials/token"
# A new Pod must appear after rotation, so cached metadata cannot satisfy the assertion.
rotated_container_id=$(create_ready_workload after-rotation)
wait_until 45 1 container_metadata_matches "${rotated_container_id}" 200 || fatal "agent did not discover the new workload after rotation"
wait_until 45 1 container_metadata_matches "${initial_container_id}" 404 || fatal "agent did not remove the old workload after rotation"
record_test_timing kubelet-sync rotated-token "${phase_start}"
