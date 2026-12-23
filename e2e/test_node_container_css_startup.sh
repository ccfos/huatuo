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

# Verify startup CSS discovery for a batch of existing real containers.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/e2e/lib.sh"
source "${ROOT_DIR}/e2e/lib_container_batch.sh"

container_batch_css_ready() {
	local id response
	for id in "${container_batch_ids[@]}"; do
		response="${HUATUO_BAMAI_TEST_TMPDIR}/container-startup-${id}.json"
		curl -fsS "${CURL_TIMEOUT[@]}" "${HUATUO_BAMAI_ADDR}/v1/containers/${id}" \
			-o "$response" 2> "${response}.err" || return 1
		jq -e --arg id "$id" '
			.data.id == $id and
			all(.data.cgroup_css_refs | .memory, .blkio;
				[.css_addr, .cgroup_id] |
				all(.[]; type == "string" and test("^0x[0-9a-f]*[1-9a-f][0-9a-f]*$")))
		' "$response" > /dev/null || return 1
	done
}

test_huatuo_bamai_existing_batch_css() {
	container_create_pods "$CONTAINER_BATCH_NAME" "$CONTAINER_BATCH_LABEL" "$CONTAINER_BATCH_COUNT"
	wait_until "$WAIT_HUATUO_BAMAI_TIMEOUT" "$WAIT_HUATUO_BAMAI_INTERVAL" container_batch_is_running \
		|| fatal "existing CSS batch did not reach ${CONTAINER_BATCH_COUNT} running containers"
	assert_container_lifecycle_healthy
	assert_huatuo_bamai_shutdown
	assert_huatuo_bamai_log_clean || fatal "bamai logged an unexpected error while stopping before CSS startup test"
	mv "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "${HUATUO_BAMAI_TEST_TMPDIR}/container-before-restart.log"
	# Existing cgroups exceed one perf ring on old kernels; startup must drain
	# each notification rather than depend on a concurrent reader keeping up.
	e2e_huatuo_bamai_start
	wait_until "$WAIT_HUATUO_BAMAI_TIMEOUT" 0.2 container_batch_css_ready \
		|| fatal "existing batch memory/blkio CSS is incomplete; inspect container-startup-*.json"
	assert_container_lifecycle_healthy
	log_info "PASS: startup discovered memory/blkio CSS for ${CONTAINER_BATCH_COUNT} existing containers"
}

require_commands kubectl jq curl timeout
container_node=$(kubelet_pods_json | jq -er '[.items[].spec.nodeName | select(. != null)] | unique | if length == 1 then .[0] else error("expected one local kubelet node") end') \
	|| fatal "could not determine the node served by the local kubelet"
trap cleanup_container_batch EXIT
e2e_huatuo_bamai_start
test_huatuo_bamai_existing_batch_css
assert_huatuo_bamai_shutdown
