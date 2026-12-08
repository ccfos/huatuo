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

# Verify event and trace retrieval, dashboard links, and output pagination.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

readonly MCP_FILTER_LITERAL=' container.*"\ '
readonly MCP_TRACING_OUTPUT_LIMIT=32768

# Read the first trace's URL components and exact integer from a response file.
# Writes JSON to stdout for the caller's URL assertions.
mcp_read_cpu_view() {
	python3 -c '
import json, sys
from urllib.parse import parse_qs, urlsplit

with open(sys.argv[1], encoding="utf-8") as response:
    content = json.load(response)["result"]["structuredContent"]
document = content["documents"][0]
url = urlsplit(document["flamegraph_view_url"])
print(json.dumps({
    "base": f"{url.scheme}://{url.netloc}", "path": url.path,
    "query": parse_qs(url.query, keep_blank_values=True),
    "counter": str(document["tracer_data"]["counter"]),
}))
' "$1"
}

# Exercise the stored-record and dashboard-link contracts.
main() {
	local mcp_object mcp_request mcp_integer mcp_event_request mcp_cursor
	local mcp_json_request mcp_json_id mcp_cpu_request mcp_cpu_id mcp_cpu_view
	local mcp_host_request mcp_perf_request mcp_invalid_time_request
	local mcp_filter_request mcp_tool mcp_id mcp_tracer
	local mcp_output_limit=${mcp_output_limit} mcp_dashboard_base_url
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

	# The first event write creates an index with no started_timestamp mapping.
	mcp_request="$(jq -nc --argjson object "${mcp_object}" \
		--argjson window "${MCP_WINDOW}" '{regions: ["test"], object: $object, window: $window}')" \
		|| fatal "Cannot construct query_traces request"
	assert_mcp_tool query_traces "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP trace query rejected an event-only index"
	jq -e '.result.structuredContent | .query_status.status == "ok" and .documents == []' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP did not return a complete empty trace result"
	mcp_seed_documents "${ROOT_DIR}/integration/testdata/test_mcp_traces.ndjson"

	# Cross a run-type boundary as well as tracer names while paging stored JSON.
	mcp_json_request="$(jq -nc --argjson object "${mcp_object}" '
  {
    regions: ["test"],
    object: $object,
    tracer_types: ["event", "autotracing"],
    window: {start: "2025-01-01T00:30:00Z", end: "2025-01-01T00:31:00Z"},
    page: {limit: 1}
  }
')" \
		|| fatal "Cannot construct the mixed tracing request"
	for mcp_json_id in trace-cpusys trace-memburst event-oom event-future; do
		assert_mcp_tool query_traces "${mcp_json_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP rejected mixed stored JSON"
		jq -e --arg id "${mcp_json_id}" '
  .result.structuredContent
  | (.documents | length) == 1
    and .documents[0].tracer_id == $id
    and (.documents[0].tracer_data | .future_field == {value: true}
      and .sources == ["device-a"] and .completeness == {status: "observed"}
    )
    and (if $id == "trace-cpusys" then
      (.documents[0] | .flamegraph_view_url == null and .tracer_data.flamedata[0].label == "legacy")
    else true end)
    and .query_status.status == "ok"
    and ((.next_cursor != null) == ($id != "event-future"))
' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "MCP changed a stored payload or its continuation"
		mcp_integer="$(mcp_read_tracer_integer "${MCP_RESPONSE}" counter)" \
			|| fatal "Cannot read counter. Inspect ${MCP_RESPONSE}"
		assert_eq "${mcp_integer}" 9007199254740993 "MCP generic JSON integer" \
			|| fatal "MCP rounded a stored integer"
		mcp_json_request="$(jq -c --argjson request "${mcp_json_request}" '
  .result.structuredContent.next_cursor as $cursor
  | $request
  | .page.cursor = ($cursor // "")
' "${MCP_RESPONSE}")" \
			|| fatal "Cannot construct MCP json request"
	done

	mcp_cpu_request="$(jq -nc --argjson object "${mcp_object}" '
  {
    object: $object,
    tracer_names: ["cpuidle"],
    window: {start: "2025-01-01T00:31:00Z", end: "2025-01-01T00:32:00Z"},
    page: {limit: 1}
  }
')" \
		|| fatal "Cannot construct MCP cpu request"
	for mcp_cpu_id in \
		trace-cpuidle-perf trace-cpuidle-profiler trace-cpuidle-empty-perf; do
		assert_mcp_tool query_traces "${mcp_cpu_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP CPU trace query failed"
		jq -e --arg id "${mcp_cpu_id}" '
  .result.structuredContent
  | (.documents | length) == 1
    and .query_status.status == "ok"
    and ((.next_cursor != null) == ($id != "trace-cpuidle-empty-perf"))
    and (.documents[0] | .tracer_id == $id
      and .tracer_name == "cpuidle"
      and .tracer_type == "autotracing"
      and (.tracer_data | (has("flamedata") | not) and .future_field == {value: true} and .profile_tool == (if $id == "trace-cpuidle-profiler" then "profiler" else "perf" end))
    )
' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "MCP CPU trace or cursor is incorrect for ${mcp_cpu_id}"
		mcp_cpu_view="$(mcp_read_cpu_view "${MCP_RESPONSE}")" \
			|| fatal "MCP returned an invalid CPU trace URL"
		jq -e --arg id "${mcp_cpu_id}" '
  .base == "https://profiles.example"
    and .counter == "9007199254740993"
    and if $id == "trace-cpuidle-profiler"
    then .path == "/d/continuous-profiling" and .query == {
      orgId: ["1"],
      from: ["1735691461123"],
      to: ["1735691465223"],
      "var-task_id": [$id],
      "var-region": ["test"],
      "var-hostname": ["node-a"],
      "var-container_id": ["container-cpu"],
      "var-scope": ["_exists_:container_id"],
      "var-type": ["process_cpu:cpu:nanoseconds:cpu:nanoseconds"]
    }
    else .path == "/d/autotracing-flame-redirect" and .query == {
      "var-id": [$id],
      from: [(if $id == "trace-cpuidle-perf" then "1735691460000" else "1735691462000" end)],
      to: ["1735691465223"]
    }
    end
' <<< "${mcp_cpu_view}" > /dev/null \
			|| fatal "MCP CPU trace URL or integer is incorrect for ${mcp_cpu_id}"
		local mcp_grafana_view
		mcp_grafana_view=$(curl -fsS "${CURL_TIMEOUT[@]}" -H "Authorization: Bearer ${API_TOKEN}" \
			"${APISERVER_ADDR}/v1/profiling/flamegraph/autotracing-view?kind=autotracing&region=test&id=${mcp_cpu_id}") \
			|| fatal "Grafana CPU trace lookup failed for ${mcp_cpu_id}"
		jq -e --argjson view "$mcp_grafana_view" \
			'.result.structuredContent.documents[0].flamegraph_view_url == ("https://profiles.example" + $view.rows[0].view_url)' \
			"${MCP_RESPONSE}" > /dev/null || fatal "MCP and Grafana CPU views disagree for ${mcp_cpu_id}"
		mcp_cpu_request="$(jq -c --argjson request "${mcp_cpu_request}" '
  .result.structuredContent.next_cursor as $cursor
  | $request
  | .page.cursor = ($cursor // "")
' "${MCP_RESPONSE}")" \
			|| fatal "Cannot construct MCP cpu request"
	done

	mcp_host_request="$(jq -nc --argjson object "${mcp_object}" '
  {
    object: $object,
    tracer_names: ["cpusys"],
    tracer_ids: ["trace-cpusys-profiler"],
    window: {start: "2025-01-01T00:33:00Z", end: "2025-01-01T00:34:00Z"}
  }
')" \
		|| fatal "Cannot construct MCP host request"
	assert_mcp_tool query_traces "${mcp_host_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP host CPU trace query failed"
	jq -e '
  .result.structuredContent
  | .query_status.status == "ok"
    and (.documents | length) == 1
    and (.documents[0] | .tracer_id == "trace-cpusys-profiler"
      and .tracer_name == "cpusys"
      and .tracer_type == "autotracing"
      and .container_id == null
      and (.tracer_data | .profile_tool == "profiler" and (has("flamedata") | not))
    )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP host CPU trace metadata is incorrect"
	mcp_cpu_view="$(mcp_read_cpu_view "${MCP_RESPONSE}")" \
		|| fatal "MCP returned an invalid host CPU trace URL"
	jq -e '
  .base == "https://profiles.example"
    and .path == "/d/continuous-profiling"
    and .counter == "9007199254740993"
    and .query == {
      orgId: ["1"],
      from: ["1735691583444"],
      to: ["1735691588778"],
      "var-task_id": ["trace-cpusys-profiler"],
      "var-region": ["test"],
      "var-hostname": ["node-a"],
      "var-container_id": ["$__all"],
      "var-scope": ["NOT _exists_:container_id"],
      "var-type": ["process_cpu:cpu:nanoseconds:cpu:nanoseconds"]
    }
' <<< "${mcp_cpu_view}" > /dev/null \
		|| fatal "MCP host CPU trace URL or integer is incorrect"

	mcp_perf_request="$(jq -c '.tracer_ids = ["trace-cpuidle-perf"] | del(.page.cursor)' <<< "${mcp_cpu_request}")" \
		|| fatal "Cannot construct MCP perf request"
	mcp_invalid_time_request="$(jq -c '.tracer_ids = ["trace-cpuidle-invalid-time"] | .window.end = "2025-01-01T00:33:00Z"' <<< "${mcp_perf_request}")" \
		|| fatal "Cannot construct MCP invalid time request"
	assert_mcp_tool query_traces "${mcp_invalid_time_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP rejected a trace with invalid link timestamps"
	jq -e '
  .result.structuredContent
  | .query_status.status == "partial"
    and (.documents | length) == 1
    and any(.query_status.issues[]; .path == "/documents/0/flamegraph_view_url" and .reason == "execution_failed")
    and (.documents[0] | .tracer_id == "trace-cpuidle-invalid-time"
      and (has("flamegraph_view_url") | not)
      and (.tracer_data | (has("flamedata") | not) and .profile_tool == "profiler" and .future_field == {value: true})
    )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP failed to keep the reduced trace and report its link error"
	mcp_request="$(jq -c '.tracer_types = ["autotracing"]' <<< "${mcp_perf_request}")" \
		|| fatal "Cannot construct query_events request"
	assert_mcp_tool query_events "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP event query failed for a stored CPU trace"
	jq -e '.result.structuredContent.documents[0] | .flamegraph_view_url == null and .tracer_data.flamedata[0].label == "perf"' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP event query changed the stored CPU trace"

	mcp_request="$(jq -c 'del(.page.cursor, .tracer_types) | .tracer_names = ["future_tracer"]' <<< "${mcp_json_request}")" \
		|| fatal "Cannot construct query_events request"
	assert_mcp_tool query_events "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP rejected an explicit historical tracer name"
	jq -e '
  .result.structuredContent
  | (.documents | length) == 1
    and .documents[0].tracer_name == "future_tracer"
    and .documents[0].tracer_type == "event"
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP historical tracer selection failed"

	mcp_event_request="$(mcp_event_arguments "${mcp_object}" "${MCP_WINDOW}")" \
		|| fatal "Cannot construct MCP event request"
	assert_mcp_tool query_events "${mcp_event_request}" "${MCP_RESPONSE}" \
		|| fatal "query_events returned an invalid response; inspect ${MCP_RESPONSE}"
	jq -e '
  .result.structuredContent
  | (.documents | length) == 1
    and .documents[0].tracer_id == "event-a"
    and .next_cursor != null
    and .query_status.status == "ok"
    and (
      .query_status
      | has("issues")
      | not
    )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP event primary time or pagination is incorrect"
	mcp_integer="$(mcp_read_tracer_integer "${MCP_RESPONSE}" sector)" \
		|| fatal "Cannot read sector. Inspect ${MCP_RESPONSE}"
	assert_eq "${mcp_integer}" 9007199254740993 "MCP uint64 payload" \
		|| fatal "MCP rounded payload integer"
	jq -e '
  .result.structuredContent.documents[0]
  | .region == "test"
    and .hostname == "node-a"
    and .tracer_name == "blk_device_health"
    and .tracer_type == "event"
    and (.tracer_id | strings | length > 0)
    and (has("ref") | not)
    and (has("timestamp") | not)
    and .observed_timestamp == "2025-01-01T00:01:00.000000000Z"
    and .uploaded_timestamp == "2025-01-02T00:00:00.000000000Z"
    and (.tracer_data | type) == "object"
    and (has("payload") | not)
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP event did not preserve its stored document fields"
	mcp_cursor="$(jq -r '.result.structuredContent.next_cursor' "${MCP_RESPONSE}")" \
		|| fatal "Cannot read the MCP continuation cursor"
	mcp_request="$(jq -c --arg cursor "${mcp_cursor}" '.page.cursor = $cursor' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct query_events request"
	assert_mcp_tool query_events "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "query_events returned an invalid response; inspect ${MCP_RESPONSE}"
	jq -e '
  .result.structuredContent
  | (.documents | length) == 1
    and .documents[0].tracer_id == "event-b"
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
	mcp_request="$(jq -c '.tracer_names = ["dropwatch"] | .page.limit = 10' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct query_events request"
	assert_mcp_tool query_events "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP rejected packet addresses in dropwatch output"
	jq -e '
  .result.structuredContent.documents
  | length == 3
    and any(.[]; .tracer_data.layers.ipv4.saddr == "10.0.0.1" and .tracer_data.layers.ipv4.daddr == "10.0.0.2")
    and any(.[]; .tracer_data.layers.ipv6.saddr == "2001:db8::1" and .tracer_data.layers.ipv6.daddr == "2001:db8::2")
    and any(.[]; .tracer_data.layers.arp.sender_ip == "10.0.0.1" and .tracer_data.layers.arp.target_ip == "10.0.0.2")
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP changed stored packet addresses"
	mcp_request="$(jq -c 'del(.tracer_names)' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct query_traces request"
	assert_mcp_tool query_traces "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "query_traces returned an invalid response; inspect ${MCP_RESPONSE}"
	jq -e '
  .result.structuredContent.documents[0]
  | .tracer_type == "autotracing"
    and .tracer_id == "trace-a"
    and .started_timestamp == "2025-01-01T00:03:00.000000000Z"
    and (has("timestamp") | not)
    and (.tracer_data | type) == "object"
    and (has("payload") | not)
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP AutoTracing query crossed record types"

	# The fixture includes records matching only one of the two equality filters.
	mcp_filter_request="$(jq -c '.window = {start: "2025-01-01T00:40:00Z", end: "2025-01-01T00:41:00Z"} | .page.limit = 10' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct the MCP tracing filter request"
	for mcp_tool in query_events query_traces; do
		mcp_id=event-filter-match
		mcp_tracer=blk_device_health
		if [[ ${mcp_tool} == query_traces ]]; then
			mcp_id=trace-filter-match
			mcp_tracer=iotracing
		fi
		mcp_request="$(jq -c --arg tracer "${mcp_tracer}" \
			--arg literal "${MCP_FILTER_LITERAL}" '
  .tracer_names = [$tracer]
  | .filters = [
    {
      name: "container_id", operator: "eq", values: [{kind: "string", string: $literal}]
    },
    {
      name: "container_name", operator: "eq", values: [{kind: "string", string: "worker"}]
    }
  ]
' <<< "${mcp_filter_request}")" \
			|| fatal "Cannot construct the ${mcp_tool} AND filter request"
		assert_mcp_tool "${mcp_tool}" "${mcp_request}" "${MCP_RESPONSE}" \
			|| fatal "${mcp_tool} rejected AND filters"
		jq -e --arg id "${mcp_id}" --arg literal "${MCP_FILTER_LITERAL}" '
  .result.structuredContent
  | .query_status.status == "ok"
    and (
      .documents
      | length == 1 and (.[0] | .tracer_id == $id and .container_id == $literal and .container_name == "worker")
    )
' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "${mcp_tool} did not return exactly the AND match"

		mcp_request="$(jq -c '.filters = [{name: "container_id", operator: "eq", values: [{kind: "string", string: " container.+"}]}]' <<< "${mcp_request}")" \
			|| fatal "Cannot construct the ${mcp_tool} literal filter request"
		assert_mcp_tool "${mcp_tool}" "${mcp_request}" "${MCP_RESPONSE}" \
			|| fatal "${mcp_tool} rejected a regex-shaped literal"
		jq -e '.result.structuredContent | .query_status.status == "ok" and .documents == []' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "${mcp_tool} did not return a complete empty literal match"
	done

	# Each document fits alone but exceeds the limit when duplicated as JSON text.
	jq -nc '
  ["large-a", "large-b"][]
  | {index: {_id: .}}, {
    region: "test",
    hostname: "node-a",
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
	mcp_dashboard_base_url=""
	integration_huatuo_apiserver_start write_config_apiserver_mcp
	unset mcp_dashboard_base_url
	assert_mcp_tool query_traces "${mcp_perf_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP CPU trace query failed without a Grafana URL"
	jq -e '
  .result.structuredContent
  | .query_status.status == "ok"
    and (.documents | length) == 1
    and (.documents[0] | .tracer_id == "trace-cpuidle-perf"
      and (has("flamegraph_view_url") | not)
      and (.tracer_data | (has("flamedata") | not) and .profile_tool == "perf" and .future_field == {value: true})
    )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP failed to reduce a CPU trace without a Grafana URL"
	mcp_large_request="$(jq -c '.tracer_ids = ["large-a", "large-b"] | .page = {limit: 2}' <<< "${mcp_event_request}")" \
		|| fatal "Cannot construct MCP large request"
	for mcp_large_id in large-a large-b; do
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
		if [[ ${mcp_large_id} == large-a ]]; then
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
