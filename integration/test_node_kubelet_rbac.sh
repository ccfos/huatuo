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

# Render Helm kubelet RBAC and check account, release, and permission boundaries.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
require_commands helm jq python3
python3 -c 'import yaml' 2> /dev/null || skip "Helm RBAC assertions require PyYAML"

readonly KUBELET_RBAC_CHART="${ROOT_DIR}/build/charts"
readonly KUBELET_RBAC_FULLNAME="huatuo-observability-node-agent-installation-with-long-name-east"

render_kubelet_rbac() {
	local namespace=$1
	shift
	helm template huatuo "${KUBELET_RBAC_CHART}" --namespace "${namespace}" \
		--set serviceAccount.create=true --set rbac.create=true \
		--set fullnameOverride="${KUBELET_RBAC_FULLNAME}" "$@" \
		| python3 -c 'import json, sys, yaml; json.dump(list(yaml.safe_load_all(sys.stdin)), sys.stdout)'
}

assert_kubelet_rbac() {
	local manifests=$1 namespace=$2 resources=$3
	jq -e --arg namespace "${namespace}" --argjson resources "${resources}" '
		map(select(.kind == "ClusterRole")) as $roles |
		map(select(.kind == "ClusterRoleBinding")) as $bindings |
		map(select(.kind == "ServiceAccount")) as $accounts |
		map(select(.kind == "DaemonSet")) as $daemons |
		($roles | length == 1) and ($bindings | length == 1) and
		($accounts | length == 1) and ($daemons | length == 1) and
		($roles[0].rules | length == 1) and
		($roles[0].rules[0] | .apiGroups == [""] and .verbs == ["get"] and
			(.resources | sort) == ($resources | sort)) and
		($bindings[0].roleRef == {
			kind: "ClusterRole", apiGroup: "rbac.authorization.k8s.io", name: $roles[0].metadata.name
		}) and
		($bindings[0].subjects == [{
			kind: "ServiceAccount", name: $accounts[0].metadata.name, namespace: $namespace
		}]) and
		($accounts[0].automountServiceAccountToken != false) and
		($daemons[0].spec.template.spec |
			.serviceAccountName == $accounts[0].metadata.name and
			.automountServiceAccountToken != false and
			any(.containers[].env[]; .name == "KUBELET_HOST" and .valueFrom.fieldRef.fieldPath == "status.hostIP"))
	' "${manifests}" > /dev/null
}

if helm template huatuo "${KUBELET_RBAC_CHART}" --set rbac.create=true \
	--set serviceAccount.name=default > "${HUATUO_BAMAI_TEST_TMPDIR}/helm-default.log" 2>&1; then
	fatal "Helm granted kubelet RBAC to the default ServiceAccount"
fi
grep -q 'requires a dedicated ServiceAccount' "${HUATUO_BAMAI_TEST_TMPDIR}/helm-default.log" \
	|| fatal "Helm did not report why the default ServiceAccount was rejected"

for kubelet_rbac_namespace in huatuo-test-a huatuo-test-b; do
	render_kubelet_rbac "${kubelet_rbac_namespace}" > "${HUATUO_BAMAI_TEST_TMPDIR}/${kubelet_rbac_namespace}.json"
	assert_kubelet_rbac "${HUATUO_BAMAI_TEST_TMPDIR}/${kubelet_rbac_namespace}.json" \
		"${kubelet_rbac_namespace}" '["nodes/pods","nodes/configz"]' \
		|| fatal "invalid granular kubelet RBAC or DaemonSet wiring for ${kubelet_rbac_namespace}"
done

jq -se '
	[.[][] | select(.kind == "ClusterRole" or .kind == "ClusterRoleBinding")] |
	group_by(.kind) | all((map(.metadata.name) | unique | length) == 2)
' "${HUATUO_BAMAI_TEST_TMPDIR}"/huatuo-test-{a,b}.json > /dev/null \
	|| fatal "Helm rendered colliding kubelet RBAC names across namespaces"

render_kubelet_rbac huatuo-test-a --set rbac.allowLegacyNodesProxy=true \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/helm-legacy.json"
assert_kubelet_rbac "${HUATUO_BAMAI_TEST_TMPDIR}/helm-legacy.json" huatuo-test-a '["nodes/proxy"]' \
	|| fatal "invalid legacy kubelet RBAC or DaemonSet wiring"
