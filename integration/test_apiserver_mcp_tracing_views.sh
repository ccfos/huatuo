#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"

readonly DLOAD_VIEW_PROFILE_TYPE=dload:tasks:count:tasks:count
readonly DLOAD_VIEW_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-dload-view.json"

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

verify_mcp_cpu_views() {
	local mcp_object=$1 mcp_cpu_request mcp_cpu_id mcp_cpu_view
	local mcp_host_request mcp_perf_request mcp_invalid_time_request mcp_request mcp_dashboard_base_url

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
		tracecpuidleperf0000 tracecpuidleprofile0 tracecpuidleemptper0; do
		assert_mcp_tool query_traces "${mcp_cpu_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP CPU trace query failed"
		jq -e --arg id "${mcp_cpu_id}" '
  .result.structuredContent
  | (.documents | length) == 1
    and .query_status.status == "ok"
    and ((.next_cursor != null) == ($id != "tracecpuidleemptper0"))
    and (.documents[0] | .tracer_id == $id
      and .tracer_name == "cpuidle"
      and .tracer_type == "autotracing"
      and (has("flamegraph_view_url") == ($id != "tracecpuidleemptper0"))
      and (.tracer_data | (has("flamedata") | not) and .future_field == {value: true} and .profile_tool == (if $id == "tracecpuidleprofile0" then "profiler" else "perf" end))
    )
' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "MCP CPU trace or cursor is incorrect for ${mcp_cpu_id}"
		if [[ ${mcp_cpu_id} == tracecpuidleemptper0 ]]; then
			break
		fi
		mcp_cpu_view="$(mcp_read_cpu_view "${MCP_RESPONSE}")" \
			|| fatal "MCP returned an invalid CPU trace URL"
		jq -e --arg id "${mcp_cpu_id}" '
  .base == "https://profiles.example"
    and .counter == "9007199254740993"
    and if $id == "tracecpuidleprofile0"
    then .path == "/d/huatuo-continuous-profiling" and .query == {
      orgId: ["1"],
      from: ["1735691461123"],
      to: ["1735691465223"],
      "var-tracer_task_id": [$id],
      "var-tracer_id": ["$__all"],
      "var-region": ["test"],
      "var-hostname": ["node-a"],
      "var-container_id": ["container-cpu"],
      "var-scope": ["_exists_:container_id"],
      "var-type": ["process_cpu:cpu:nanoseconds:cpu:nanoseconds"]
    }
    else .path == "/d/autotracing-flame-redirect" and .query == {
      "var-id": [$id],
      from: ["1735691460000"],
      to: ["1735691465223"]
    }
    end
' <<< "${mcp_cpu_view}" > /dev/null \
			|| fatal "MCP CPU trace URL or integer is incorrect for ${mcp_cpu_id}"
		if [[ ${mcp_cpu_id} == tracecpuidleprofile0 ]]; then
			local mcp_grafana_view="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-cpu-view.json"
			fetch_autotracing_views "${APISERVER_ADDR}" "${API_TOKEN}" cpuidle test "$mcp_grafana_view" \
				|| fatal "Grafana CPU trace lookup failed for ${mcp_cpu_id}"
			jq -e --arg id "${mcp_cpu_id}" --slurpfile view "$mcp_grafana_view" '
				.result.structuredContent.documents[0].flamegraph_view_url as $url
				| any($view[0].rows[]; ._id == $id and $url == ("https://profiles.example/" + .view_url))
			' "${MCP_RESPONSE}" > /dev/null || fatal "MCP and Grafana CPU views disagree for ${mcp_cpu_id}"
		fi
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
    tracer_ids: ["tracecpussprofiler00"],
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
    and (.documents[0] | .tracer_id == "tracecpussprofiler00"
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
    and .path == "/d/huatuo-continuous-profiling"
    and .counter == "9007199254740993"
    and .query == {
      orgId: ["1"],
      from: ["1735691583444"],
      to: ["1735691588778"],
      "var-tracer_task_id": ["tracecpussprofiler00"],
      "var-tracer_id": ["$__all"],
      "var-region": ["test"],
      "var-hostname": ["node-a"],
      "var-container_id": ["$__all"],
      "var-scope": ["NOT _exists_:container_id"],
      "var-type": ["process_cpu:cpu:nanoseconds:cpu:nanoseconds"]
    }
' <<< "${mcp_cpu_view}" > /dev/null \
		|| fatal "MCP host CPU trace URL or integer is incorrect"

	mcp_perf_request="$(jq -c '.tracer_ids = ["tracecpuidleperf0000"] | del(.page.cursor)' <<< "${mcp_cpu_request}")" \
		|| fatal "Cannot construct MCP perf request"
	mcp_invalid_time_request="$(jq -c '.tracer_ids = ["tracecpuidleinvalid0"] | .window.end = "2025-01-01T00:33:00Z"' <<< "${mcp_perf_request}")" \
		|| fatal "Cannot construct MCP invalid time request"
	assert_mcp_tool query_traces "${mcp_invalid_time_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP rejected a trace with invalid link timestamps"
	jq -e '
  .result.structuredContent
  | .query_status.status == "partial"
    and (.documents | length) == 1
    and any(.query_status.issues[]; .path == "/documents/0/flamegraph_view_url" and .reason == "execution_failed")
    and (.documents[0] | .tracer_id == "tracecpuidleinvalid0"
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

	huatuo_apiserver_stop
	mcp_dashboard_base_url=''
	integration_huatuo_apiserver_start write_config_apiserver_mcp
	assert_mcp_tool query_traces "${mcp_perf_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP CPU trace query failed without a Grafana URL"
	jq -e '
  .result.structuredContent
  | .query_status.status == "ok"
    and (.documents | length) == 1
    and (.documents[0] | .tracer_id == "tracecpuidleperf0000"
      and (has("flamegraph_view_url") | not)
      and (.tracer_data | (has("flamedata") | not) and .profile_tool == "perf" and .future_field == {value: true})
    )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP failed to reduce a CPU trace without a Grafana URL"
}

verify_mcp_dload_views() {
	local dload_view_request dload_view_window
	dload_view_request=$(jq -nc --argjson object "${MCP_NODE_REF}" --argjson window "${MCP_WINDOW}" '
	  {regions: ["test"], object: $object, window: $window, tracer_names: ["dload"],
	   tracer_ids: ["dloadread00000000000", "dloaddisabled0000000", "dloadempt00000000000", "dloadfailed000000000"]}
	')
	assert_mcp_tool query_traces "${dload_view_request}" "${MCP_RESPONSE}" || fatal "Dload query_traces failed"
	jq -e '
	  .result.structuredContent.documents as $documents
	  | ($documents | length == 4)
	    and any($documents[]; .tracer_id == "dloadread00000000000" and (.flamegraph_view_url | type == "string"))
	    and ([ $documents[] | select(.tracer_id != "dloadread00000000000" and (has("flamegraph_view_url") | not))
	       | .tracer_data.profile_status ] | sort == ["disabled", "empty", "failed"])
	' "${MCP_RESPONSE}" > /dev/null || fatal "unexpected Dload links in ${MCP_RESPONSE}"

	fetch_autotracing_views "${APISERVER_ADDR}" "${API_TOKEN}" dload test "${DLOAD_VIEW_RESPONSE}"
	dload_view_window=$(profile_view_window "$(< "${DLOAD_VIEW_RESPONSE}")" dloadread00000000000 "${DLOAD_VIEW_PROFILE_TYPE}") \
		|| fatal "Dload view has the wrong dashboard, task or profile type. Inspect ${DLOAD_VIEW_RESPONSE}"
	jq -e '. == {from:"1735689601123", to:"1735689605223"}' <<< "${dload_view_window}" > /dev/null \
		|| fatal "Dload view did not use the event timestamps. Inspect ${DLOAD_VIEW_RESPONSE}"
	jq -e --slurpfile view "${DLOAD_VIEW_RESPONSE}" '
	  .result.structuredContent.documents[]
	  | select(.tracer_id == "dloadread00000000000")
	  | .flamegraph_view_url == ("https://profiles.example/" + $view[0].rows[0].view_url)
	' "${MCP_RESPONSE}" > /dev/null || fatal "MCP and Grafana Dload views disagree"

	jq -e '(.rows | map(._id)) == ["dloadread00000000000"]' "${DLOAD_VIEW_RESPONSE}" > /dev/null \
		|| fatal "Dload results must contain only the valid ready event. Inspect ${DLOAD_VIEW_RESPONSE}"
}

verify_grafana_perf_views() {
	local panel query response="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-perf-views.json"
	for panel in 116 122; do
		query=$(jq -ce --argjson panel "$panel" '
			.. | objects | select(.id? == $panel and has("targets"))
			| .targets[] | select(.refId == "C") | .url_options.data | fromjson
			| .query = {ids:{values:["tracecpuidleperf0000","tracecpuidleemptper0","tracecpuidlelegacpe0"]}}
		' "${ROOT_DIR}/build/docker/grafana/dashboards/autotracing-event.json") \
			|| fatal "cannot read Grafana perf link query for panel ${panel}"
		storage_request "$response" -X POST "${STORAGE_ADDR}/${MCP_INDEX}/_search" \
			-H 'Content-Type: application/json' --data "$query" \
			|| fatal "Grafana perf link query failed for panel ${panel}. Inspect ${response}"
		jq -e '
			(.hits.hits | length) == 3 and
			([.hits.hits[] | select(.fields.view_url[0] != null) | {id:._id, url:.fields.view_url[0]}]
			 == [{id:"tracecpuidleperf0000",url:"d/autotracing-flame-redirect?var-id=tracecpuidleperf0000&from=1735691460000&to=1735691465223"}])
		' "$response" > /dev/null \
			|| fatal "Grafana perf links are incorrect for panel ${panel}. Inspect ${response}"
	done
}

verify_mcp_irq_views() {
	local request response="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-irq-view.json"
	request=$(jq -nc --argjson object "${MCP_NODE_REF}" --argjson window "${MCP_WINDOW}" '
		{regions:["test"], object:$object, window:$window, tracer_names:["irqtracing"],
		 tracer_ids:["irqread0000000000000","irqfailed00000000000"]}')
	assert_mcp_tool query_traces "$request" "${MCP_RESPONSE}" || fatal "IRQ query_traces failed"
	fetch_autotracing_views "${APISERVER_ADDR}" "${API_TOKEN}" irqtracing test "$response"
	profile_view_window "$(< "$response")" irqread0000000000000 'irqtracing:irq:count:irq:count' > /dev/null \
		|| fatal "IRQ view is missing its task, profile type or time bounds. Inspect $response"
	jq -e --slurpfile view "$response" '
		($view[0].rows | map(._id)) == ["irqread0000000000000"] and
		(.result.structuredContent.documents as $documents |
		 ($documents | length) == 2 and
		 any($documents[]; .tracer_id == "irqread0000000000000" and .tracer_data.irq_percent == 65 and
		     .tracer_data.mode == "spike" and
		     .tracer_data.profile_cpu == 0 and
		     .tracer_data.profile_should_cpus == [{cpu:0, previous_usage:10, current_usage:65, delta_usage:55}] and
		     .tracer_data.irq_cpus_threshold == 1 and
		     .flamegraph_view_url == ("https://profiles.example/" + $view[0].rows[0].view_url)) and
		 any($documents[]; .tracer_id == "irqfailed00000000000" and .tracer_data.irq_percent == 95 and
		     .tracer_data.mode == "sustained" and
		     .tracer_data.profile_should_cpus == [{cpu:0, previous_usage:85, current_usage:95, delta_usage:10}] and
		     .tracer_data.irq_sample_threshold == 10 and (has("flamegraph_view_url") | not)))
	' "${MCP_RESPONSE}" > /dev/null || fatal "IRQ event data or flame graph links are incorrect. Inspect ${MCP_RESPONSE} and $response"
}

require_commands curl docker jq ss python3
require_mcp_docker
mcp_prepare
storage_start
# Keep a malformed timestamp in _source to test the resolver's read path.
storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/tracing-index.json" -X PUT "${STORAGE_ADDR}/${MCP_INDEX}" \
	-H 'Content-Type: application/json' --data '{"mappings":{"properties":{"started_timestamp":{"type":"date_nanos","ignore_malformed":true}}}}' \
	|| fatal "cannot create MCP trace index"
mcp_seed_documents "${ROOT_DIR}/integration/testdata/test_mcp_autotracing_views.ndjson"
mcp_seed_documents "${ROOT_DIR}/integration/testdata/test_mcp_traces.ndjson"
integration_huatuo_apiserver_start write_config_apiserver_mcp
verify_mcp_dload_views
verify_mcp_irq_views
verify_mcp_cpu_views "${MCP_NODE_REF}"
verify_grafana_perf_views
