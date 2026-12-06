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

# Shared backend fixtures and response assertions for the HuaTuo MCP cases.
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_mcp.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/config.sh"

CURL_TIMEOUT=(--connect-timeout 2 --max-time 65)
readonly API_TOKEN="mcp-admin"
readonly MCP_READER_TOKEN="mcp-reader"
MCP_INDEX="$(storage_test_index huatuo_mcp)" \
	|| fatal "cannot construct the MCP fixture index"
readonly MCP_INDEX
readonly MCP_PROMETHEUS_IMAGE="prom/prometheus:v2.53.3"
readonly MCP_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/mcp.json"
# Node reference for region test and node-a in the fault and schema fixtures.
readonly MCP_NODE_REF='{"kind":"node","id":"eyJyZWdpb24iOiJ0ZXN0IiwiaG9zdG5hbWUiOiJub2RlLWEifQ"}'
readonly MCP_WINDOW='{"start":"2025-01-01T00:00:00Z","end":"2025-01-01T00:08:00Z"}'

mcp_prometheus_container="" mcp_import_container="" mcp_prometheus_volume=""
mcp_prometheus_address=""
mcp_fault_backend_pid=""
mcp_output_limit=1048576

mcp_prepare() {
	APISERVER_PORT=$(allocate_available_port) || fatal "cannot allocate an MCP apiserver port"
	readonly APISERVER_PORT
	readonly APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
	readonly MCP_URL="${APISERVER_ADDR}/v1/mcp"
	trap 'mcp_cleanup "$?"' EXIT
}

require_mcp_docker() {
	require_commands docker timeout
	docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
}

mcp_cleanup() {
	local status=$1 backend_status=0
	trap - EXIT
	huatuo_apiserver_stop || status=1
	if [[ -n ${mcp_fault_backend_pid} ]]; then
		stop_and_wait_by_pid "${mcp_fault_backend_pid}" 5 || backend_status=$?
		((backend_status == 0 || backend_status == 143)) || status=1
	fi
	if [[ ${status} -ne 0 ]]; then
		storage_dump_logs || true
		if [[ -n ${mcp_prometheus_container} ]]; then docker logs "${mcp_prometheus_container}" >&2 || true; fi
	fi
	if [[ -n ${mcp_prometheus_container} ]]; then
		docker container rm --force "${mcp_prometheus_container}" > /dev/null || status=1
	fi
	if [[ -n ${mcp_import_container} ]]; then
		docker container rm --force "${mcp_import_container}" > /dev/null || status=1
	fi
	if [[ -n ${mcp_prometheus_volume} ]]; then
		# Force removal also succeeds if this disposable volume is already gone.
		docker volume rm --force "${mcp_prometheus_volume}" > /dev/null || status=1
	fi
	storage_stop || status=1
	exit "${status}"
}

mcp_prometheus_ready() {
	curl -fsS "${CURL_TIMEOUT[@]}" "${mcp_prometheus_address}/-/ready" > /dev/null
}

mcp_start_prometheus() {
	local fixture=${1:-"${ROOT_DIR}/integration/testdata/test_mcp_metrics.om"}
	if ! docker image inspect "${MCP_PROMETHEUS_IMAGE}" > /dev/null 2>&1; then
		timeout 5m docker pull "${MCP_PROMETHEUS_IMAGE}" > "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-pull.log" 2>&1 || {
			cat "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-pull.log" >&2
			skip "failed to pull ${MCP_PROMETHEUS_IMAGE}"
		}
	fi
	mcp_prometheus_volume=$(docker volume create)
	mcp_import_container=$(docker create --user 0 --entrypoint /bin/promtool \
		--volume "${mcp_prometheus_volume}:/prometheus" "${MCP_PROMETHEUS_IMAGE}" \
		tsdb create-blocks-from openmetrics /tmp/mcp.om /prometheus)
	docker cp "${fixture}" "${mcp_import_container}:/tmp/mcp.om"
	docker start -a "${mcp_import_container}" > "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-import.log" 2>&1 \
		|| {
			cat "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-import.log" >&2
			fatal "Prometheus fixture import failed"
		}
	mcp_prometheus_container=$(docker run --detach --user 0 --publish 127.0.0.1::9090 \
		--volume "${mcp_prometheus_volume}:/prometheus" "${MCP_PROMETHEUS_IMAGE}" \
		--config.file=/etc/prometheus/prometheus.yml --storage.tsdb.path=/prometheus --storage.tsdb.retention.time=100y)
	mcp_prometheus_address="http://127.0.0.1:$(docker port "${mcp_prometheus_container}" 9090/tcp | awk -F: 'NR==1 {print $NF}')"
	wait_until 60 1 mcp_prometheus_ready || fatal "Prometheus did not become ready"
}

mcp_start_fault_backend() {
	printf '%s\n' "$1" > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
	python3 "${ROOT_DIR}/integration/testdata/test_mcp_query_backend.py" \
		"${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode" \
		"${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-port" \
		> "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend.log" 2>&1 &
	mcp_fault_backend_pid=$!
	wait_until 10 1 test -s "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-port" || fatal "MCP fault backend did not bind a port"
	mcp_prometheus_address="http://127.0.0.1:$(< "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-port")"
	wait_until 10 1 curl -fsS "${CURL_TIMEOUT[@]}" "${mcp_prometheus_address}/ready" > /dev/null || fatal "MCP fault backend did not become ready"
}

mcp_seed_documents() {
	local fixture=$1 response_file="${HUATUO_BAMAI_TEST_TMPDIR}/${1##*/}.response.json"
	storage_request "${response_file}" -X POST "${STORAGE_ADDR}/${MCP_INDEX}/_bulk?refresh=true" \
		-H 'Content-Type: application/x-ndjson' --data-binary "@${fixture}" || fatal "cannot write MCP fixture ${fixture}"
	jq -e '.errors == false' "${response_file}" > /dev/null || fatal "MCP fixture writes failed. Inspect ${response_file}"
}

# Build the baseline requests for the shared MCP test fixtures.
mcp_event_arguments() {
	local object=$1 window=$2
	jq -nc --argjson object "${object}" --argjson window "${window}" '
  {
    regions: ["test"],
    object: $object,
    window: $window,
    tracer_names: ["blk_device_health"],
    page: {limit: 1}
  }
'
}

mcp_metric_arguments() {
	local window=$1
	jq -nc --argjson window "${window}" '
  {
    regions: ["test"],
    names: ["mcp_value"],
    window: $window,
    filters: [{name: "hostname", operator: "eq", values: [{kind: "string", string: "node-a"}]}],
    mode: "changes"
  }
'
}

mcp_profile_selector() {
	local object=$1 window=$2
	jq -nc --argjson object "${object}" --argjson window "${window}" '
  {
    regions: ["test"],
    object: $object,
    window: $window,
    profile_type_id: "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
  }
'
}

mcp_discover_node() {
	local request
	request="$(jq -nc --argjson window "${MCP_WINDOW}" '
  {regions: ["test"], query: "node-a", window: $window, scope: {}}
')" || {
		log_error "cannot construct the MCP node discovery request"
		return 1
	}
	assert_mcp_tool search_objects "${request}" "${MCP_RESPONSE}" || return 1
	jq -ec '.result.structuredContent.objects[0].object.ref // empty' "${MCP_RESPONSE}"
}

# Read an integer without passing it through jq's floating-point arithmetic.
mcp_read_tracer_integer() {
	python3 - "$1" "$2" << 'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as response:
    content = json.load(response)["result"]["structuredContent"]
value = content["documents"][0]["tracer_data"][sys.argv[2]]
if type(value) is not int:
    sys.exit(f"expected an integer tracer field: {sys.argv[2]}")
print(value)
PY
}

assert_mcp_tool() {
	local tool=$1 arguments=$2 response_file=$3 request
	request=$(mcp_tool_request "${tool}" "${arguments}") || return 1
	assert_mcp_http "${MCP_URL}" 200 "${MCP_READER_TOKEN}" "${request}" "${response_file}" || return 1
	jq -e '
 .error==null and (.result.isError // false)==false and .result.content==[] and
 .result.structuredContent!=null and
 (.result.structuredContent as $data |
 all($data, $data.query_status, $data.documents[]?, $data.observations[]?;
     (has("sources") | not) and (has("completeness") | not)) and
 ($data.query_status | (.queried_at | type)=="string" and
 (.status=="ok" or .status=="partial") and
 (([.issues[]? | select(.impact=="incomplete")] | length>0) == (.status=="partial")) and
 all(.issues[]?; (.path | startswith("/")) and (.impact=="incomplete" or .impact=="limitation")) and
 ((.issues // [] | length) == (.issues // [] | unique | length))))
 ' "${response_file}" > /dev/null || return 1
}

assert_mcp_tool_error() {
	local tool=$1 arguments=$2 reason=$3 response_file=$4 request
	request=$(mcp_tool_request "${tool}" "${arguments}") || return 1
	assert_mcp_http "${MCP_URL}" 200 "${MCP_READER_TOKEN}" "${request}" "${response_file}" || return 1
	jq -e --arg reason "${reason}" '
		.result
		| .isError == true and .structuredContent == null
		and (.content | length) == 1 and .content[0].type == "text"
		and (.content[0].text | fromjson | .reason == $reason)
	' "${response_file}" > /dev/null || return 1
}
