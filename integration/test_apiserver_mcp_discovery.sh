#!/usr/bin/env bash

# Copyright 2026, 2027 The HuaTuo Authors.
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

# Verify discovery across real Prometheus and Elasticsearch.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

readonly MCP_OFFCPU_ID="process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"

require_commands curl jq ss

require_mcp_docker
mcp_prepare
mcp_start_prometheus
storage_start
integration_huatuo_apiserver_start write_config_apiserver_mcp
mcp_object="$(mcp_discover_node)" \
	|| fatal "MCP did not discover node-a. Inspect ${MCP_RESPONSE}"
mcp_seed_documents "${ROOT_DIR}/integration/testdata/test_mcp_profiles.ndjson"

mcp_request="$(jq -nc --argjson object "${mcp_object}" \
	--argjson window "${MCP_WINDOW}" '{object: $object, window: $window}')" \
	|| fatal "Cannot construct search_observations request"
assert_mcp_tool search_observations "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "Cannot query the MCP observation catalog. Inspect ${MCP_RESPONSE}"

# The tracing catalog includes declared types even without stored events.
jq -e '
  .result.structuredContent.observations
  | if (any(.form == "profile") and any(.form == "metric") and any(.form == "event")) | not
    then
      error("observation catalog omitted configured capabilities")
    elif all(.[]; (.labels | length) > 0 and all(.labels[]; .operators == ["eq"])) | not
    then
      error("observation catalog labels must support equality only")
    else
      .
    end
  | map(select(.form == "event" or .form == "autotracing"))
  | if length == 21
      and (map(.id) | unique | length) == 21
      and (map(select(.form == "event")) | length) == 15
      and (map(select(.form == "autotracing")) | length) == 6
      and all(.[]; .query_arguments.tracer_types == [.form] and (.query_arguments.tracer_names | length) == 1
      and .query_tool == (if .form == "event" then "query_events" else "query_traces" end))
      and any(.form == "event" and .query_arguments.tracer_names == ["lacp"])
      and any(.form == "event" and .query_arguments.tracer_names == ["sched_blame_external"])
      and any(.form == "autotracing" and .query_arguments.tracer_names == ["memory_threshold_snapshot"])
    then
      true
    else
      error("tracing catalog omitted or misclassified declared types")
    end
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP observation catalog failed validation. Inspect ${MCP_RESPONSE}"

mcp_page_request="$(jq -c '.page = {limit: 1}' <<< "${mcp_request}")" \
	|| fatal "Cannot construct the first MCP catalog page request"
assert_mcp_tool search_observations "${mcp_page_request}" "${MCP_RESPONSE}" \
	|| fatal "Cannot query the first MCP catalog page. Inspect ${MCP_RESPONSE}"
mcp_first_page="$(jq -ce '
  .result.structuredContent
  | select((.observations | length) == 1
      and (.observations[0].id | type == "string" and length > 0)
      and (.next_cursor | type == "string" and length > 0)
      and (.query_status | .status == "ok" and (has("issues") | not)))
  | {id: .observations[0].id, cursor: .next_cursor}
' "${MCP_RESPONSE}")" \
	|| fatal "Expected one observation and a cursor. Inspect ${MCP_RESPONSE}"

mcp_page_request="$(jq -c --argjson first "${mcp_first_page}" \
	'.page.cursor = $first.cursor' <<< "${mcp_page_request}")" \
	|| fatal "Cannot construct the next MCP catalog page request"
assert_mcp_tool search_observations "${mcp_page_request}" "${MCP_RESPONSE}" \
	|| fatal "Cannot query the next MCP catalog page. Inspect ${MCP_RESPONSE}"
jq -e --argjson first "${mcp_first_page}" '
  .result.structuredContent
  | (.observations | length) == 1
    and (.observations[0].id | type == "string" and length > 0 and . != $first.id)
    and (.query_status | .status == "ok" and (has("issues") | not))
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "Expected one distinct observation. Inspect ${MCP_RESPONSE}"

mcp_id_request="$(jq -c --arg id "${MCP_OFFCPU_ID}" \
	'. + {forms: ["profile"], ids: [$id]}' <<< "${mcp_request}")" \
	|| fatal "Cannot construct the filtered MCP catalog request"
assert_mcp_tool search_observations "${mcp_id_request}" "${MCP_RESPONSE}" \
	|| fatal "Cannot query the filtered MCP catalog. Inspect ${MCP_RESPONSE}"
jq -e --arg id "${MCP_OFFCPU_ID}" '
  .result.structuredContent.observations
  | length == 1
    and (.[0] | .id == $id
      and (.labels | any(.name == "hostname" and .operators == ["eq"]))
      and (.labels | any(.name == "offcpu_reason" and .operators == ["eq"]))
      and (has("fields") | not)
      and (has("formats") | not)
    )
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "Unexpected off-CPU catalog entry. Inspect ${MCP_RESPONSE}"
