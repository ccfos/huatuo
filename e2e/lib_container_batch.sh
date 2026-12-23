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

# Share the real Pod batch between lifecycle and startup CSS regressions.
set -euo pipefail

readonly CONTAINER_BATCH_COUNT=50
readonly CONTAINER_BATCH_NAME="container-batch-$(date +%s)-$$"
readonly CONTAINER_BATCH_LABEL="app=${CONTAINER_BATCH_NAME}"
readonly CONTAINER_BATCH_REGEX="^${CONTAINER_BATCH_NAME}-[0-9]+$"

container_batch_ids=()
container_node=""

container_create_pods() {
	local name=$1 label=$2 count=$3
	local manifest="${HUATUO_BAMAI_TEST_TMPDIR}/${name}.json"

	# Submit the batch together on the node observed by the local kubelet.
	jq -n --arg ns "$BUSINESS_POD_NS" --arg name "$name" --arg image "$BUSINESS_POD_IMAGE" \
		--arg key "${label%%=*}" --arg value "${label#*=}" \
		--arg node "$container_node" --argjson count "$count" '
		{apiVersion: "v1", kind: "List", items: [range(1; $count + 1) |
			{apiVersion: "v1", kind: "Pod",
			 metadata: {namespace: $ns, name: ($name + "-" + tostring), labels: {($key): $value}},
			 spec: {restartPolicy: "Never", terminationGracePeriodSeconds: 1, nodeName: $node,
				containers: [{name: "busybox", image: $image, imagePullPolicy: "Never",
					resources: {requests: {memory: "1Mi"}, limits: {memory: "128Mi"}},
					command: ["sleep", "infinity"]}]}}]}
	' > "$manifest"
	timeout 120 kubectl --request-timeout=30s create -f "$manifest"
}

container_fetch_pods() {
	local response_file=$1 http_status curl_status=0
	# Preserve HTTP failures without accepting them as completed cleanup.
	: > "$response_file"
	http_status=$(curl -sSk "${CURL_TIMEOUT[@]}" \
		--cert "$KUBELET_CERT" --key "$KUBELET_KEY" \
		-o "$response_file" -w '%{http_code}' "$KUBELET_PODS_API" \
		2> "${response_file}.err") || curl_status=$?
	printf 'curl_exit=%s\nhttp_status=%s\n' "$curl_status" "$http_status" \
		> "${response_file}.status"
	((curl_status == 0)) && [[ "$http_status" == "200" ]]
}

container_batch_is_running() {
	local pods="${HUATUO_BAMAI_TEST_TMPDIR}/container-batch-pods.json"
	container_fetch_pods "$pods" || return 1
	jq -r --arg ns "$BUSINESS_POD_NS" --arg re "$CONTAINER_BATCH_REGEX" '
		.items[] | select(.metadata.namespace == $ns)
		| select(.metadata.name | test($re))
		| .status.containerStatuses[]?
		| select(.state.running != null and .containerID != null and .containerID != "")
		| .containerID | sub("^[^:]+://"; "")
	' "$pods" | sort -u > "${HUATUO_BAMAI_TEST_TMPDIR}/container-batch-ids.txt" || return 1
	mapfile -t container_batch_ids < "${HUATUO_BAMAI_TEST_TMPDIR}/container-batch-ids.txt"
	[[ ${#container_batch_ids[@]} -eq $CONTAINER_BATCH_COUNT ]]
}

container_delete_pods() {
	local label=$1
	timeout 120 kubectl --request-timeout=30s delete pod --namespace "$BUSINESS_POD_NS" \
		-l "$label" --ignore-not-found --timeout=120s
}

assert_container_lifecycle_healthy() {
	huatuo_bamai_ready || fatal "bamai is not ready after batch container lifecycle"
	assert_huatuo_bamai_log_clean || fatal "bamai logged an unexpected error during batch container lifecycle"
}

cleanup_container_batch() {
	local status=$?
	if ((status != 0)); then
		# Preserve the latest lifecycle messages in a focused diagnostic artifact.
		tail -n 160 "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" \
			> "${HUATUO_BAMAI_TEST_TMPDIR}/container-batch-bamai-tail.log" || true
		kubectl --request-timeout=10s get pods -n "$BUSINESS_POD_NS" \
			-l "$CONTAINER_BATCH_LABEL" -o json \
			> "${HUATUO_BAMAI_TEST_TMPDIR}/container-batch-failed-pods.json" || true
	fi
	container_delete_pods "$CONTAINER_BATCH_LABEL" || status=1
	exit "$status"
}
