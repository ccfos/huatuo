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

# Verify MCP authorization, protocol negotiation, and tool schemas.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

readonly MCP_DENIED_TOKEN="mcp-denied"

# Assert that the MCP SDK rejects the given tool arguments.
# Arguments are the tool name, arguments JSON, and response file.
assert_mcp_invalid_arguments() {
	local tool=$1 arguments=$2 response_file=$3 request
	request="$(mcp_tool_request "${tool}" "${arguments}")" || return 1
	assert_mcp_http "${MCP_URL}" 200 "${MCP_READER_TOKEN}" "${request}" "${response_file}" \
		|| return 1
	# Schema failures are rejected by the SDK before the typed query executes.
	jq -e '
  .error == null
    and .result.isError == true
    and .result.structuredContent == null
    and (.result.content | length) == 1
    and .result.content[0].type == "text"
    and (.result.content[0].text | startswith("validating \"arguments\":"))
' "${response_file}" > /dev/null || return 1
}

# Verify the endpoint and its schemas against a live apiserver.
main() {
	local mcp_list_request mcp_initialize_request mcp_elasticsearch_address
	local mcp_object mcp_metric_request mcp_event_request mcp_selector
	local mcp_invalid_filters mcp_invalid_filter mcp_request mcp_tool mcp_side

	require_commands curl jq ss python3

	mcp_prepare
	mcp_start_fault_backend timeout
	mcp_elasticsearch_address=$mcp_prometheus_address
	integration_huatuo_apiserver_start write_config_apiserver_mcp

	mcp_list_request='{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
	mcp_initialize_request='{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "initialize",
  "params": {
    "protocolVersion": "2025-11-25",
    "capabilities": {},
    "clientInfo": {"name": "integration", "version": "1"}
  }
}'
	assert_mcp_http "${MCP_URL}" 401 "" "${mcp_list_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP accepted an unauthenticated request. Inspect ${MCP_RESPONSE}"
	jq -e '.error | .code == "unauthenticated" and (.message | length) > 0' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "Invalid MCP unauthorized response. Inspect ${MCP_RESPONSE}"
	assert_mcp_http "${MCP_URL}" 403 "${MCP_DENIED_TOKEN}" "${mcp_list_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP accepted a user without permission. Inspect ${MCP_RESPONSE}"
	jq -e '.error | .code == "permission_denied" and (.message | length) > 0' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP returned an invalid forbidden response. Inspect ${MCP_RESPONSE}"
	assert_mcp_http "${MCP_URL}" 200 "${MCP_READER_TOKEN}" "${mcp_initialize_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP HTTP contract failed; inspect ${MCP_RESPONSE}"
	jq -e '.result.protocolVersion == "2025-11-25"' "${MCP_RESPONSE}" > /dev/null || fatal "MCP protocol negotiation failed"
	assert_mcp_http "${MCP_URL}" 200 "${MCP_READER_TOKEN}" "${mcp_list_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP HTTP contract failed; inspect ${MCP_RESPONSE}"
	jq -e '
  ([.result.tools[].name] | sort) == [
    "compare_profiles",
    "query_events",
    "query_metrics",
    "query_profiles",
    "query_traces",
    "search_objects",
    "search_observations"
  ]
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP advertised unsupported tools or omitted supported tools"
	jq -e '
  .result.tools
  | map(select(.name == "query_events" or .name == "query_traces"))
  | length == 2 and all(.[]; .outputSchema.properties.documents.items.properties
    | has("region") and has("tracer_id") and has("observed_timestamp")
      and has("started_timestamp") and has("uploaded_timestamp") and has("kernel_observed_timestamp")
      and (has("timestamp") | not) and (has("ref") | not)
      and (has("sources") | not) and (has("completeness") | not)
  )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP tracing output schema retained redundant record metadata"
	jq -e '
  .result.tools
  | map(select(.name == "query_events" or .name == "query_traces"))
  | length == 2
    and all(.[]; .outputSchema.properties.documents.items.properties.tracer_data == {not: {type: "null"}})
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP tracing schema must accept arbitrary non-null JSON"
	jq -e '
  .result.tools as $tools
  | all(
      ($tools[] | select(.name == "query_traces") | .outputSchema.properties.documents.items),
      ($tools[] | select(.name == "query_profiles") | .outputSchema.properties.profile);
      .properties.flamegraph_view_url.type == "string"
      and (.properties | has("view_url") | not)
      and ((.required // []) | index("flamegraph_view_url") == null)
    )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP trace and Profile schemas must advertise an optional flamegraph_view_url"
	jq -e '
  .result.tools[]
  | select(.name == "query_profiles")
  | .outputSchema.properties.profile
  | (.properties | keys) == ["flamegraph_view_url", "hotspots", "objects", "sample_count", "sample_mode", "sample_type", "sample_unit", "total_sample_weight"]
    and (.required | sort) == ["hotspots", "objects", "sample_count", "sample_type", "sample_unit", "total_sample_weight"]
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP Profile schema must expose flat sample metadata and hotspots"
	jq -e '
  all(.result.tools[].outputSchema;
    (.required | index("query_status") != null)
    and (.properties | (has("meta") or has("query_result")) | not)
    and (.properties.query_status | (.required | sort) == ["queried_at", "status"]
      and (.properties | keys) == ["issues", "queried_at", "status"]
      and (.properties.issues.items.properties | .name.type == "string" and (has("metric_id") | not)))
  )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP output schemas must expose the shared query_status object"
	jq -e '
  .result.tools[]
  | select(.name == "query_metrics")
  | .outputSchema
  | (.required | sort) == ["definitions", "query_status", "series", "window"]
    and (.properties | keys) == ["definitions", "metrics_view_url", "query_status", "series", "step_seconds", "window"]
    and .properties.metrics_view_url.type == "string"
    and (.properties.definitions.items.properties | keys) == ["help", "name", "type", "unit"]
    and (.properties.series.items
      | (.required | sort) == ["id", "labels", "name"]
	and (.properties | keys) == ["comparisons", "id", "labels", "name", "points", "statistic_changes", "statistics"]
	and (.properties.statistics.items.properties | keys) == ["function", "missing_reason", "value"]
	and (.properties.statistic_changes.items.properties | keys) == ["description", "min_relative_amplitude", "policy_version"]
	and (.properties.comparisons.items
	  | (.required | sort) == ["baseline_id", "baseline_window", "baseline_window_index", "statistic_changes"]
	    and (.properties.baseline_series_id.type == "string")
	    and (.properties.statistic_changes.items.properties | keys)
	      == ["baseline_value", "function", "missing_reason", "primary_value", "value_change", "value_change_ratio"]))
    and (.properties.query_status.properties.issues.items.properties
      | (.labels.type | if type == "array" then index("object") != null else . == "object" end)
	and (.reason.enum | index("comparison_ambiguous") != null and index("comparison_data_missing") != null))
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP metric output schema did not expose the shared definitions and series references"
	jq -e '
  [
    .result.tools[]
    | select(.name | IN("query_metrics", "query_events", "query_traces", "query_profiles", "compare_profiles"))
    | [
      .inputSchema
      | ..
      | objects
      | select(.properties? | has("name") and has("operator") and has("values"))
    ]
  ]
  | length == 5 and all(.[]; length > 0 and all(.[];
    (.required | sort) == ["name", "operator", "values"]
      and (.additionalProperties == false or .additionalProperties == {not: {}})
      and .properties.name.minLength == 1
      and .properties.operator.enum == ["eq"]
      and (.properties.values | .minItems == 1 and .maxItems == 1
      and (.items.required | sort) == ["kind", "string"]
      and (.items.additionalProperties == false or .items.additionalProperties == {not: {}})
      and (.items.properties | keys) == ["kind", "string"]
      and .items.properties.kind.enum == ["string"]
      and .items.properties.string.minLength == 1
      )
  ))
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP filter schemas must require one nonempty string and explicit eq"

	jq -e '
  all(.result.tools[].outputSchema | .. | objects;
    (has("sources") | not) and (has("completeness") | not) and (has("coverage_known") | not)
  )
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP schema retained obsolete metadata"

	mcp_object="${MCP_NODE_REF}"
	mcp_metric_request="$(mcp_metric_arguments "${MCP_WINDOW}")" \
		|| fatal "Cannot construct MCP metric request"
	mcp_event_request="$(mcp_event_arguments "${mcp_object}" "${MCP_WINDOW}")" \
		|| fatal "Cannot construct MCP event request"
	mcp_selector="$(mcp_profile_selector "${mcp_object}" "${MCP_WINDOW}")" \
		|| fatal "Cannot construct MCP selector"

	# The same filter contract applies to each tool and each comparison side.
	mcp_invalid_filters="$(jq -nc '
  {
    name: "hostname",
    operator: "eq",
    values: [{kind: "string", string: "node-a"}]
  } as $base
  | (["ne", "in", "regex", "not_regex", "exists", "not_exists", "unknown", ""] | map(. as $op | $base | .operator = $op)) + [
    ($base | del(.operator)),
    ($base | .name = ""),
    ($base | .values = []),
    ($base | del(.values)),
    ($base | .values = null),
    ($base | .values[0].string = ""),
    ($base | .values += .values),
    ($base | .values = [{kind: "integer", integer: 1}]),
    ($base | .values[0].kind = "unknown"),
    ($base | del(.values[0].string)),
    ($base | .values[0].integer = 1),
    ($base | .extra = true),
    ($base | .values[0].extra = true)
  ]
  | .[]
')" \
		|| fatal "Cannot construct invalid MCP filters"
	while IFS= read -r mcp_invalid_filter; do
		mcp_request="$(jq -c --argjson filter "${mcp_invalid_filter}" '.filters = [$filter]' <<< "${mcp_metric_request}")" \
			|| fatal "Cannot construct query_metrics request"
		assert_mcp_invalid_arguments query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP metrics accepted invalid filter: ${mcp_invalid_filter}"
		mcp_request="$(jq -c --argjson filter "${mcp_invalid_filter}" '
  .mode = "comparison"
  | .baselines = [{id: "before", windows: [.window], filters: [$filter]}]
' <<< "${mcp_metric_request}")" \
			|| fatal "Cannot construct query_metrics request"
		assert_mcp_invalid_arguments query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP metric baseline accepted invalid filter: ${mcp_invalid_filter}"
		for mcp_tool in query_events query_traces; do
			mcp_request="$(jq -c --argjson filter "${mcp_invalid_filter}" 'del(.tracer_names) | .filters = [$filter]' <<< "${mcp_event_request}")" \
				|| fatal "Cannot construct ${mcp_tool} request"
			assert_mcp_invalid_arguments "${mcp_tool}" "${mcp_request}" "${MCP_RESPONSE}" \
				|| fatal "${mcp_tool} accepted invalid filter: ${mcp_invalid_filter}"
		done
		mcp_request="$(jq -nc --argjson selector "${mcp_selector}" \
			--argjson filter "${mcp_invalid_filter}" '{selector: ($selector | .filters = [$filter])}')" \
			|| fatal "Cannot construct query_profiles request"
		assert_mcp_invalid_arguments query_profiles "${mcp_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP Profile accepted invalid filter: ${mcp_invalid_filter}"
		for mcp_side in baseline target; do
			mcp_request="$(jq -nc --arg side "${mcp_side}" \
				--argjson selector "${mcp_selector}" \
				--argjson filter "${mcp_invalid_filter}" '
  {
    baseline: $selector,
    target: $selector,
    method: "both",
    normalization: "none",
    match_by: "stack"
  }
  | .[$side].filters = [$filter]
')" \
				|| fatal "Cannot construct compare_profiles request"
			assert_mcp_invalid_arguments compare_profiles "${mcp_request}" "${MCP_RESPONSE}" \
				|| fatal "Invalid filter passed for ${mcp_side}:" "${mcp_invalid_filter}"
		done
	done <<< "${mcp_invalid_filters}"
}

main "$@"
