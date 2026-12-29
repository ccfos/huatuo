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

# Verify backend failure classification, partial results, and resource limits.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

require_commands curl jq ss python3

source "${ROOT_DIR}/integration/lib_apiserver_query.sh"

mcp_prepare
mcp_output_limit=32768
mcp_mode_file="${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"

mcp_object="${MCP_NODE_REF}"
mcp_event_request="$(mcp_event_arguments "${mcp_object}" "${MCP_WINDOW}")" \
	|| fatal "Cannot construct MCP event request"

# Exercise tool errors and partial results through the running apiserver.
# One fixture changes responses for both configured backends.
mcp_start_fault_backend timeout
mcp_elasticsearch_address=${mcp_prometheus_address}
integration_huatuo_apiserver_start write_config_apiserver_mcp
mcp_fault_request="$(jq -nc --argjson window "${MCP_WINDOW}" '{regions: ["test"], names: ["mcp_value"], window: $window, mode: "time_series", max_series: 1}')" \
	|| fatal "Cannot construct MCP fault request"
for mcp_fault_mode in timeout denied failure budget; do
	printf '%s\n' "${mcp_fault_mode}" > "${mcp_mode_file}"
	case ${mcp_fault_mode} in
	timeout) mcp_fault_reason=timeout ;;
	denied) mcp_fault_reason=backend_access_denied ;;
	failure) mcp_fault_reason=query_failed ;;
	budget) mcp_fault_reason=evaluation_limit_exceeded ;;
	esac
	assert_mcp_tool_error query_metrics "${mcp_fault_request}" "${mcp_fault_reason}" "${MCP_RESPONSE}" \
		|| fatal "MCP backend error classification changed for ${mcp_fault_mode}"
	jq -e '.result.content[0].text | fromjson | .retryable == false and (.message | length) > 0' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP tool error omitted its public policy"
	jq -e '
  tostring
  | (contains("private-backend-diagnostics") or contains("backend.invalid") or contains("private-index"))
  | not
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP exposed backend diagnostics"
done
printf '%s\n' partial > "${mcp_mode_file}"
mcp_request="$(jq -c '.names += ["mcp_fault"]' <<< "${mcp_fault_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP discarded successful results after a backend timeout"
jq -e '
  .result.structuredContent
  | .query_status.status == "partial"
    and (.series | length) == 1
    and .series[0].name == "mcp_value"
    and any(.query_status.issues[]; .reason == "execution_timed_out" and .name == "mcp_fault" and .path == "/series")
    and (tostring | contains("private-backend-diagnostics") | not)
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP partial timeout classification or retained data changed"

mcp_request="$(jq -c '.mode = "changes"' <<< "${mcp_fault_request}")" \
	|| fatal "Cannot construct MCP change query"
printf '%s\n' change_series_timeout > "${mcp_mode_file}"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP discarded change descriptions after a time series timeout"
jq -e '
  .result.structuredContent
  | .series[0].id as $id
  | .query_status.status == "partial"
    and (.series | length) == 1
    and .definitions[0].name == "mcp_value"
    and (.series[0] | .name == "mcp_value"
      and .labels == {region: "test", hostname: "node-a", cpu: "0"}
      and any(.statistics[]; .function == "count" and .value == 8)
      and (.statistic_changes | length) == 1
      and (has("points") | not)
      and (.id | test("^[A-Za-z0-9_-]{22}$")))
    and any(.query_status.issues[]; .path == "/series/0"
      and .reason == "execution_timed_out" and .series_id == $id
      and ((has("name") or has("labels")) | not))
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP change or issue lost its series identity after a time series timeout"
printf '%s\n' change_screen_missing > "${mcp_mode_file}"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP rejected change screening with insufficient samples"
jq -e '
  .result.structuredContent
  | .query_status.status == "partial" and .series == []
    and any(.query_status.issues[]; .path == "/series"
      and .reason == "sample_count_insufficient" and .name == "mcp_value"
      and .labels == {region: "test", hostname: "node-a", cpu: "0"}
      and (has("series_id") | not))
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP issue did not identify the series omitted during change screening"

# Switch the running fixture to controlled Elasticsearch responses.
printf '%s\n' es_json > "${mcp_mode_file}"
mcp_request="$(jq -c '.page.limit=2' <<< "${mcp_event_request}")" \
	|| fatal "Cannot construct query_events request"
assert_mcp_tool query_events "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP rejected JSON beyond the float64 range"
jq -e '
  .result.structuredContent
  | (.documents | length) == 2
    and .next_cursor == null
    and .query_status.status == "ok"
    and all(.documents[]; .tracer_data.sources == ["device-a"] and .tracer_data.completeness == {status: "observed"})
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP changed generic JSON fields or query status"
mcp_integer="$(mcp_read_tracer_integer "${MCP_RESPONSE}" counter)" \
	|| fatal "Cannot read counter. Inspect ${MCP_RESPONSE}"
printf -v mcp_expected_integer '1%0399d' 0
assert_eq "${mcp_integer}" "${mcp_expected_integer}" "MCP large JSON integer" \
	|| fatal "MCP changed an integer beyond the float64 range"
printf '%s\n' es_json_null > "${mcp_mode_file}"
assert_mcp_tool_error query_events "${mcp_event_request}" query_failed "${MCP_RESPONSE}" \
	|| fatal "MCP accepted a null stored payload"
for mcp_fault_mode in \
	es_window es_denied es_failure es_timeout es_timeout_shard; do
	printf '%s\n' "${mcp_fault_mode}" > "${mcp_mode_file}"
	case ${mcp_fault_mode} in
	es_window) mcp_fault_reason=result_window_exceeded ;;
	es_denied) mcp_fault_reason=backend_access_denied ;;
	es_failure) mcp_fault_reason=query_failed ;;
	es_timeout | es_timeout_shard) mcp_fault_reason=timeout ;;
	esac
	assert_mcp_tool_error query_events "${mcp_event_request}" "${mcp_fault_reason}" "${MCP_RESPONSE}" \
		|| fatal "MCP ES error classification changed for ${mcp_fault_mode}"
	jq -e '
  tostring
  | (contains("private-backend-diagnostics") or contains("backend.invalid") or contains("private-index"))
  | not
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP exposed ES diagnostics"

	# The same backend failure crosses the Profile service and HTTP error mapping.
	mcp_profile_status=503
	mcp_profile_code=service_unavailable
	if [[ ${mcp_fault_mode} == es_window ]]; then
		mcp_profile_status=400
		mcp_profile_code=invalid_request
	fi
	assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" \
		SelectMergeStacktraces \
		'{
  "profileTypeID": "process_cpu:cpu:nanoseconds:cpu:nanoseconds",
  "labelSelector": "{scope=\"host\",region=\"test\",hostname=\"node-a\"}",
  "start": 1735689600000,
  "end": 1735690080000
}' \
		"${HUATUO_BAMAI_TEST_TMPDIR}/profile-query-error.json" "${mcp_profile_status}"
	jq -e --arg code "${mcp_profile_code}" '
  .error.code == $code
    and (.error.message | length) > 0
    and (tostring | (contains("private-backend-diagnostics") or contains("backend.invalid") or contains("private-index")) | not)
' "${HUATUO_BAMAI_TEST_TMPDIR}/profile-query-error.json" > /dev/null \
		|| fatal "Profile HTTP error contract changed for ${mcp_fault_mode}"
done

printf '%s\n' es_partial > "${mcp_mode_file}"
assert_mcp_tool query_events "${mcp_event_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP discarded partial ES results"
jq -e '
  .result.structuredContent
  | .query_status.status == "partial"
    and (.documents | length) == 1
    and .documents[0].tracer_id == "eventa00000000000000"
    and (.next_cursor // "") == ""
    and (.query_status.issues | length) == 2
    and any(.query_status.issues[]; .path == "/documents" and .reason == "execution_timed_out" and .impact == "incomplete")
    and any(.query_status.issues[]; .path == "/documents" and .reason == "shard_failed" and .retryable == true)
    and (tostring | (contains("private-backend-diagnostics") or contains("private-index")) | not)
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP lost simultaneous ES failures or returned an unsafe cursor"

printf '%s\n' es_page > "${mcp_mode_file}"
assert_mcp_tool query_events "${mcp_event_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP normal ES pagination failed"
jq -e '
  .result.structuredContent
  | .query_status.status == "ok"
    and (.documents | length) == 1
    and .documents[0].tracer_id == "eventa00000000000000"
    and (.next_cursor | length) > 0
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP normal page omitted its continuation cursor"
mcp_cursor="$(jq -r '.result.structuredContent.next_cursor' "${MCP_RESPONSE}")" \
	|| fatal "Cannot read the MCP continuation cursor"
mcp_request="$(jq -c --arg cursor "${mcp_cursor}" '.page.cursor = $cursor' <<< "${mcp_event_request}")" \
	|| fatal "Cannot construct query_events request"
assert_mcp_tool query_events "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP normal ES continuation failed"
jq -e '
  .result.structuredContent
  | .query_status.status == "ok"
    and (.documents | length) == 1
    and .documents[0].tracer_id == "eventb00000000000000"
    and (.next_cursor // "") == ""
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP continuation duplicated or skipped an ES result"

# Each subquery fits; the combined identities must use the same budget error.
printf '%s\n' merged > "${mcp_mode_file}"
for mcp_mode in time_series summary; do
	mcp_merged_request="$(jq -c --arg mode "${mcp_mode}" '.mode = $mode | .names = ["mcp_value", "mcp_other"]' <<< "${mcp_fault_request}")" \
		|| fatal "Cannot construct MCP merged request"
	assert_mcp_tool_error query_metrics "${mcp_merged_request}" evaluation_limit_exceeded "${MCP_RESPONSE}" \
		|| fatal "MCP merged ${mcp_mode} budget was misclassified"
	mcp_request="$(jq -c '.max_series=2' <<< "${mcp_merged_request}")" \
		|| fatal "Cannot construct query_metrics request"
	assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP rejected a merged result at the series limit"
	jq -e '.result.structuredContent.definitions | length == 2' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP series boundary fixture did not return both metrics"
done
printf '%s\n' comparison > "${mcp_mode_file}"
mcp_comparison_request="$(jq -c '
  .mode = "comparison"
  | .baselines = [{id: "before", windows: [{start: "2024-12-31T23:00:00Z", end: "2024-12-31T23:08:00Z"}]}]
' <<< "${mcp_fault_request}")" \
	|| fatal "Cannot construct MCP comparison request"
assert_mcp_tool_error query_metrics "${mcp_comparison_request}" evaluation_limit_exceeded "${MCP_RESPONSE}" \
	|| fatal "MCP cross-window series budget was misclassified"
mcp_request="$(jq -c '.max_series=2' <<< "${mcp_comparison_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP rejected comparison identities at the series limit"
jq -e '
  .result.structuredContent.series
  | length == 2 and (map(.labels.cpu) | unique | length) == 2
    and .[0].comparisons[0].baseline_series_id == .[1].id
    and (.[1] | keys == ["id", "labels", "name"])
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP comparison fixture did not exercise distinct window identities"
mcp_apiserver_log="${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log"
assert_log_has_no_failure "${mcp_apiserver_log}" huatuo-apiserver \
	|| fatal "apiserver logged an unexpected failure; inspect ${mcp_apiserver_log}"
