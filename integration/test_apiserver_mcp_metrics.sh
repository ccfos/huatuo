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

# Verify metric queries and exact filters against real Prometheus.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

require_commands curl jq ss

require_mcp_docker
mcp_prepare
mcp_start_prometheus
integration_huatuo_apiserver_start write_config_apiserver_mcp

mcp_metric_request="$(mcp_metric_arguments "${MCP_WINDOW}")" \
	|| fatal "Cannot construct MCP metric request"
assert_mcp_tool query_metrics "${mcp_metric_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e --argjson window "${MCP_WINDOW}" '
  .result.structuredContent
  | .window == $window and .step_seconds == 60
    and (.definitions | length) == 1
    and (.definitions[0] | .name == "mcp_value" and (has("id") | not))
    and (.changes | length) == 1
    and .changes[0].description.sample_count == 8
    and .changes[0].description.minimum == 10
    and .changes[0].description.maximum == 50
    and (.changes[0].description.patterns | index("jump_up")) != null
    and (.series | length) == 1
    and (.series[0] | .name == "mcp_value" and (.id | test("^[A-Za-z0-9_-]{22}$")))
    and (.series[0] | (has("help") or has("unit") or has("objects") or has("window") or has("step_seconds")) | not)
    and .changes[0].series_id == .series[0].id
    and (.changes[0] | (has("name") or has("labels") or has("region") or has("window")) | not)
    and (.series[0].points | length == 8 and all(.[]; .sample_time == null))
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP change statistics or time evidence is incorrect"
for mcp_shape in trend pulse fall fluctuation; do
	case ${mcp_shape} in
	trend) mcp_expected_pattern=trend_up ;;
	pulse) mcp_expected_pattern=pulse_up ;;
	fall) mcp_expected_pattern=jump_down ;;
	fluctuation) mcp_expected_pattern=fluctuation ;;
	esac
	mcp_request="$(jq -c --arg shape "${mcp_shape}" '
  .names = ["mcp_shape"]
  | .filters += [{name: "shape", operator: "eq", values: [{kind: "string", string: $shape}]}]
' <<< "${mcp_metric_request}")" \
		|| fatal "Cannot construct query_metrics request"
	assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
	jq -e --arg pattern "${mcp_expected_pattern}" '.result.structuredContent.changes[0].description.patterns | index($pattern) != null' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP did not identify ${mcp_expected_pattern}"
done
mcp_request="$(jq -c '
  .names = ["mcp_shape"]
  | .filters += [{name: "shape", operator: "eq", values: [{kind: "string", string: "small"}]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | .query_status.status == "ok" and .changes == [] and .series == []' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP read second-round data for an unchanged series"
mcp_request="$(jq -c '
  .names = ["mcp_shape"]
  | .filters += [{name: "shape", operator: "eq", values: [{kind: "string", string: "missing"}]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.changes[0].description | .sample_count == 7 and .missing_reasons.patterns == "sample_count_insufficient"' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP inferred complete samples from the display grid"
mcp_request="$(jq -c '.names = ["mcp_counter_total"]' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.changes[0].description | .minimum == 10 and .maximum == 600 and (.patterns | index("jump_down")) != null' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP silently corrected a raw counter reset"
mcp_request="$(jq -c '.mode = "summary" | del(.names)' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent
  | [.definitions[].name] as $names
  | ($names | length) == 3 and (.series | length) == 0
    and (.statistics | length) > 0
    and all(.statistics[]; .name as $name | ($names | index($name)) != null)
    and all(.statistics[]; has("unit") | not)
    and ((has("window") or has("step_seconds")) | not)
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP full-name summary discovery is incorrect"
mcp_request="$(jq -c '.mode="time_series"' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | (.series[0].points | length) == 8 and (.changes | length) == 0 and (.statistics | length) == 0' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP time_series mode returned the wrong collections"
jq -e '
  .result.structuredContent.query_status
  | .status == "ok"
    and any(.issues[]; .reason == "sample_timestamp_unavailable" and .impact == "limitation")
    and all(.issues[]; .impact == "limitation")
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP timestamp limitation changed query status"
mcp_request="$(jq -c '.regions=["test","other"]' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool_error query_metrics "${mcp_request}" invalid_argument "${MCP_RESPONSE}" \
	|| fatal "Unexpected query_metrics error. Inspect ${MCP_RESPONSE}"

for mcp_missing_side in baseline target; do
	mcp_request="$(jq -c --arg side "${mcp_missing_side}" '
  .mode = "comparison"
  | .baselines = [{id: "missing", windows: [.window], filters: .filters}]
  | if $side == "baseline" then
      .baselines[0].filters[0].values[0].string = "absent"
    else
      .filters[0].values[0].string = "absent"
    end
' <<< "${mcp_metric_request}")" \
		|| fatal "Cannot construct query_metrics request"
	assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP comparison rejected missing ${mcp_missing_side} data"
	jq -e --arg side "${mcp_missing_side}" '
  .result.structuredContent
  | (.definitions | map(.name)) == ["mcp_value"]
    and (.comparisons | length) > 0
    and all(.comparisons[]; .name == "mcp_value" and .comparable == false
      and .reason == "comparison_data_missing"
      and (all(.baseline, .target; (has("name") or has("unit")) | not))
      and (.[$side] | .labels == {} and .objects == [] and (has("sources") | not) and .value == null)
    )
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP comparison did not preserve missing ${mcp_missing_side} data"
done
mcp_request="$(jq -c '
  .mode = "comparison"
  | .names = ["mcp_shape"]
  | .baselines = [{id: "ambiguous", windows: [.window]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP comparison rejected ambiguous series"
jq -e '
  .result.structuredContent.comparisons
  | length > 0
    and all(.[]; .name == "mcp_shape" and .comparable == false
      and .reason == "comparison_ambiguous"
      and .target.labels == {} and .baseline.labels == {}
    )
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP comparison did not preserve ambiguous series"

for mcp_literal in 'node-.*' ' node-a ' NODE-A; do
	mcp_request="$(jq -c --arg value "${mcp_literal}" '.mode = "time_series" | .filters[0].values[0].string = $value' <<< "${mcp_metric_request}")" \
		|| fatal "Cannot construct query_metrics request"
	assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
		|| fatal "MCP rejected a literal metric label"
	jq -e '.result.structuredContent | .query_status.status == "ok" and .series == []' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP changed metric label whitespace, case, or regex meaning"
done
mcp_request="$(jq -c '
  .mode = "time_series"
  | .filters[0].values[0].string = "node.*"
  | .max_series = 1
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP regex-shaped equality matched other nodes"
jq -e '
  .result.structuredContent
  | (.series | length) == 1
    and .series[0].labels.hostname == "node.*"
    and (.series[0].points | length > 0 and all(.[]; .value == 7))
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP did not match the stored regex-shaped label literally"

for mcp_mode in time_series summary changes comparison; do
	for mcp_names in omitted empty; do
		mcp_all_metrics_request="$(jq -c --arg mode "${mcp_mode}" \
			--arg names "${mcp_names}" '
  .mode = $mode
  | if $names == "omitted" then del(.names) else .names = [] end
  | if $mode == "comparison" then .baselines = [{id: "same", windows: [.window]}] else . end
' <<< "${mcp_metric_request}")" \
			|| fatal "Cannot construct MCP all metrics request"
		assert_mcp_tool query_metrics "${mcp_all_metrics_request}" "${MCP_RESPONSE}" \
			|| fatal "MCP ${mcp_mode} lost the ${mcp_names} names query"
		jq -e '.result.structuredContent.definitions | map(.name) | sort == ["mcp_counter_total", "mcp_shape", "mcp_value"]' "${MCP_RESPONSE}" > /dev/null \
			|| fatal "MCP full-name query ignored its exact node filter"
		if [[ ${mcp_mode} == changes ]]; then
			jq -e '
  .result.structuredContent
  | (.series | map(select(.name == "mcp_shape"))) as $shapes
  | ($shapes | length) >= 2
    and (($shapes | map(.id) | unique | length) == ($shapes | length))
    and ([.series[].id] as $ids | all(.changes[]; .series_id as $id | ($ids | index($id)) != null))
' "${MCP_RESPONSE}" > /dev/null \
				|| fatal "MCP changes did not identify distinct series for one metric"
		fi
	done
done
mcp_request="$(jq -c '
  .mode = "summary"
  | .regions = []
  | .filters += [{name: "region", operator: "eq", values: [{kind: "string", string: "test"}]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP did not resolve an equality region filter"
mcp_request="$(jq -c '.filters += [{name: "region", operator: "eq", values: [{kind: "string", string: "other"}]}]' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool_error query_metrics "${mcp_request}" invalid_argument "${MCP_RESPONSE}" \
	|| fatal "MCP accepted a conflicting region filter"
mcp_request="$(jq -c '
  .mode = "comparison"
  | .baselines = [{id: "other-node", windows: [.window], filters: [{name: "hostname", operator: "eq", values: [{kind: "string", string: "node-b"}]}]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP rejected baseline equality filters"
jq -e '
  .result.structuredContent.statistics
  | (map(.labels.hostname) | unique) == ["node-a", "node-b"]
    and (
      map(select(.labels.hostname == "node-b"))
      | length == 5 and (map({key: .function, value: .value}) | from_entries) == {min: 1, max: 1, avg: 1, count: 8, stddev: 0}
    )
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP did not apply the metric baseline filters"
