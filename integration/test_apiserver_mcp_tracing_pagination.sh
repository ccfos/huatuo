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

# Verify MCP continuation, cursor scope, and serialized page boundaries.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

readonly MCP_TRACING_OUTPUT_LIMIT=32768

main() {
	local mcp_object mcp_request mcp_event_request mcp_cursor
	local mcp_output_limit=${mcp_output_limit}
	local mcp_large_request mcp_large_id mcp_payload_size
	local mcp_large_fixture="${HUATUO_BAMAI_TEST_TMPDIR}/large-observations.ndjson"
	local mcp_oversized_fixture="${HUATUO_BAMAI_TEST_TMPDIR}/oversized.ndjson"

	require_commands curl jq ss python3

	require_mcp_docker
	mcp_prepare
	storage_start
	mcp_seed_documents "${ROOT_DIR}/integration/testdata/test_mcp_events.ndjson"
	integration_huatuo_apiserver_start write_config_apiserver_mcp
	mcp_object="$(mcp_discover_node)" \
		|| fatal "MCP did not discover node-a. Inspect ${MCP_RESPONSE}"

	mcp_event_request="$(mcp_event_arguments "${mcp_object}" "${MCP_WINDOW}")" \
		|| fatal "Cannot construct MCP event request"
	assert_mcp_tool query_events "${mcp_event_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP event first page failed"
	mcp_cursor="$(jq -r '.result.structuredContent.next_cursor' "${MCP_RESPONSE}")" \
		|| fatal "Cannot read the MCP continuation cursor"
	mcp_request="$(jq -c --arg cursor "${mcp_cursor}" '.page.cursor = $cursor' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct query_events request"
	assert_mcp_tool query_events "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "query_events returned an invalid response; inspect ${MCP_RESPONSE}"
	jq -e '
  .result.structuredContent
  | (.documents | length) == 1
    and .documents[0].tracer_id == "eventb00000000000000"
    and .next_cursor == null
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP cursor skipped, duplicated, or included an out-of-window record"
	mcp_request="$(jq -c --arg cursor "${mcp_cursor}" '.tracer_types = ["event"] | .page.cursor = $cursor' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct query_traces request"
	assert_mcp_tool_error query_traces "${mcp_request}" invalid_argument "${MCP_RESPONSE}" \
		|| fatal "Unexpected query_traces error. Inspect ${MCP_RESPONSE}"
	mcp_request="$(jq -c --arg cursor "${mcp_cursor}x" '.page.cursor = $cursor' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct query_events request"
	assert_mcp_tool_error query_events "${mcp_request}" invalid_argument "${MCP_RESPONSE}" \
		|| fatal "Unexpected query_events error. Inspect ${MCP_RESPONSE}"
	# Each document fits alone but exceeds the limit when duplicated as JSON text.
	jq -nc '
  ["largea00000000000000", "largeb00000000000000"][]
  | {index: {_id: .}}, {
    region: "test",
    hostname: "node-a",
    tracer_task_id: .,
    tracer_id: .,
    tracer_type: "event",
    tracer_name: "blk_device_health",
    observed_timestamp: "2025-01-01T00:07:00Z",
    uploaded_timestamp: "2025-01-02T00:00:00Z",
    tracer_data: {
      type: "block_error", device: "中文设备", sector: 1, details: ("中\\\"\n"*2000)
    }
  }
' > "${mcp_large_fixture}"
	mcp_seed_documents "${mcp_large_fixture}"
	huatuo_apiserver_stop
	mcp_output_limit=${MCP_TRACING_OUTPUT_LIMIT}
	integration_huatuo_apiserver_start write_config_apiserver_mcp
	mcp_large_request="$(jq -c '.tracer_ids = ["largea00000000000000", "largeb00000000000000"] | .page = {limit: 2}' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct MCP large request"
	for mcp_large_id in largea00000000000000 largeb00000000000000; do
		assert_mcp_tool query_events "${mcp_large_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP rejected a single-copy payload below the output limit"
		jq -e --arg id "${mcp_large_id}" \
			--slurpfile seed "${mcp_large_fixture}" '
  .result.structuredContent
  | (.documents | length) == 1
    and .documents[0].tracer_id == $id
    and .documents[0].tracer_data.details == $seed[1].tracer_data.details
' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "MCP output pagination changed or skipped a large payload"
		mcp_payload_size="$(
			python3 - "${MCP_RESPONSE}" << 'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as response:
    content = json.load(response)["result"]["structuredContent"]
encoded = json.dumps(content, ensure_ascii=False, separators=(",", ":"))
print(len(encoded.encode()))
PY
		)" \
			|| fatal "Cannot measure the MCP payload size"
		((mcp_payload_size > MCP_TRACING_OUTPUT_LIMIT / 2 && \
		mcp_payload_size <= MCP_TRACING_OUTPUT_LIMIT)) \
			|| fatal "MCP output fixture does not exercise the single-copy budget"
		mcp_cursor="$(jq -r '.result.structuredContent.next_cursor // ""' "${MCP_RESPONSE}")" \
			|| fatal "Cannot read the MCP continuation cursor"
		if [[ ${mcp_large_id} == largea00000000000000 ]]; then
			[[ -n ${mcp_cursor} ]] || fatal "MCP did not paginate at the output limit"
			mcp_large_request="$(jq -c --arg cursor "${mcp_cursor}" '.page.cursor = $cursor' <<< "${mcp_large_request}")" \
				|| fatal "Cannot construct MCP large request"
		else
			[[ -z ${mcp_cursor} ]] \
				|| fatal "MCP returned a cursor after the last large payload"
		fi
	done
	jq -c 'if has("tracer_data") then .tracer_data.details*=4 else . end' \
		"${mcp_large_fixture}" > "${mcp_oversized_fixture}"
	mcp_seed_documents "${mcp_oversized_fixture}"
	mcp_request="$(jq -c 'del(.page.cursor)' <<< "${mcp_large_request}")" \
		|| fatal "Cannot construct query_events request"
	assert_mcp_tool_error query_events "${mcp_request}" output_limit_exceeded "${MCP_RESPONSE}" \
		|| fatal "MCP accepted a payload above the output limit"
}

main "$@"
