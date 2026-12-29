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
    and (.series | length) == 1
    and (.series[0] | .name == "mcp_value" and (.id | test("^[A-Za-z0-9_-]{22}$")))
    and (.series[0] | keys) == ["id", "labels", "name", "points", "statistic_changes", "statistics"]
    and (.series[0].statistics | map({key: .function, value: .value}) | from_entries)
      == {min: 10, max: 50, count: 8, avg: 30, stddev: 20}
    and (.series[0].statistic_changes | length) == 1
    and (.series[0].statistic_changes[0].description.patterns | index("jump_up")) != null
    and (.series[0].statistic_changes[0].description | (has("sample_count") or has("minimum") or has("maximum") or has("mean") or has("stddev")) | not)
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
	jq -e --arg shape "${mcp_shape}" --arg pattern "${mcp_expected_pattern}" '
  .result.structuredContent.series
  | length == 1 and (.[0]
    | .labels == {region: "test", hostname: "node-a", shape: $shape}
      and (.statistic_changes[0].description.patterns | index($pattern) != null)
      and (.statistics | map({key: .function, value: .value}) | from_entries
        | if $shape == "trend" then
            .avg == 45 and (.stddev > 22.912878 and .stddev < 22.912879)
          else
            .avg != null and .stddev != null
          end))
' "${MCP_RESPONSE}" > /dev/null \
		|| fatal "MCP returned incorrect statistics or pattern for ${mcp_shape}"
done
mcp_request="$(jq -c '
  .names = ["mcp_shape"]
  | .filters += [{name: "shape", operator: "eq", values: [{kind: "string", string: "small"}]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | .query_status.status == "ok" and .series == []' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP read second-round data for an unchanged series"
mcp_request="$(jq -c '
  .names = ["mcp_shape"]
  | .filters += [{name: "shape", operator: "eq", values: [{kind: "string", string: "missing"}]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent.series[0]
  | any(.statistics[]; .function == "count" and .value == 7)
    and .statistic_changes[0].description.missing_reasons.patterns == "sample_count_insufficient"
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP inferred complete samples from the display grid"
mcp_request="$(jq -c '.names = ["mcp_counter_total"]' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent.series[0]
  | any(.statistics[]; .function == "min" and .value == 10)
    and any(.statistics[]; .function == "max" and .value == 600)
    and (.statistic_changes[0].description.patterns | index("jump_down")) != null
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP silently corrected a raw counter reset"
mcp_request="$(jq -c '.mode = "summary" | del(.names)' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e --argjson window "${MCP_WINDOW}" '
  .result.structuredContent
  | [.definitions[].name] as $names
  | ($names | length) == 3 and (.series | length) > 0
    and all(.series[]; .name as $name | ($names | index($name)) != null
      and (.statistics | length) == 5 and (keys == ["id", "labels", "name", "statistics"]))
    and .window == $window and (has("step_seconds") | not)
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP full-name summary discovery is incorrect"
mcp_request="$(jq -c '.mode="time_series"' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct query_metrics request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '
  .result.structuredContent
  | (.series[0].points | length) == 8 and all(.series[]; keys == ["id", "labels", "name", "points"])
' "${MCP_RESPONSE}" > /dev/null \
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
  | .query_status.status == "ok"
    and (if $side == "baseline" then
      (.series | length) == 1
      and (.series[0].comparisons | length) == 1
      and (.series[0].comparisons[0] | .baseline_id == "missing" and (has("baseline_series_id") | not)
	and (.statistic_changes | length) == 5
	and all(.statistic_changes[]; has("primary_value") and .missing_reason == "comparison_data_missing"
	  and ((has("baseline_value") or has("value_change") or has("value_change_ratio")) | not)))
    else
      .series == [] and .definitions == []
      and any(.query_status.issues[]; .reason == "comparison_data_missing" and .impact == "limitation"
	and .name == "mcp_value" and .request_path == "/baselines/0/windows/0")
    end)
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
  .result.structuredContent
  | .query_status.status == "ok" and (.series | length) > 1
    and all(.series[]; .name == "mcp_shape" and (.statistics | length) == 5 and (has("comparisons") | not))
    and any(.query_status.issues[]; .name == "mcp_shape" and .reason == "comparison_ambiguous"
      and .impact == "limitation" and .request_path == "/baselines/0/windows/0" and (has("series_id") | not))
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
    and all($shapes[]; (.statistic_changes | length) == 1 and (.statistics | length) == 5)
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
  .result.structuredContent
  | (.series | length) == 1 and .series[0].labels.hostname == "node-a"
    and all(.series[0].comparisons[0].statistic_changes[]; .missing_reason == "comparison_data_missing")
    and any(.query_status.issues[]; .name == "mcp_value" and .labels.hostname == "node-b"
      and .reason == "comparison_data_missing" and .request_path == "/baselines/0/windows/0")
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP did not apply the metric baseline filters"

mcp_request="$(jq -c '
  .mode = "comparison"
  | {start: .window.start, end: "2025-01-01T00:04:00Z"} as $first
  | {start: $first.end, end: .window.end} as $last
  | .baselines = [{id: "halves", windows: [$first, $last]}, {id: "same", windows: [.window]}]
' <<< "${mcp_metric_request}")" \
	|| fatal "Cannot construct multi-window comparison request"
assert_mcp_tool query_metrics "${mcp_request}" "${MCP_RESPONSE}" \
	|| fatal "MCP rejected multiple baselines and windows"
jq -e --argjson request "${mcp_request}" '
  .result.structuredContent
  | .window == $request.window and (.series | length) == 1
    and (.series[0] | .id as $id
      | .comparisons | length == 3
	and [.[].baseline_id] == ["halves", "halves", "same"]
	and [.[].baseline_window_index] == [0, 1, 0]
	and [.[].baseline_window] == [$request.baselines[].windows[]]
	and all(.[]; .baseline_series_id == $id and (.statistic_changes | length) == 5)
	and [.[].statistic_changes[] | select(.function == "avg") | .baseline_value] == [10, 50, 30]
	and all(.[].statistic_changes[]; has("primary_value") and has("baseline_value")
	  and .missing_reason == "comparison_incompatible"
	  and ((has("value_change") or has("value_change_ratio")) | not)))
    and any(.query_status.issues[]; .reason == "definition_unavailable")
' "${MCP_RESPONSE}" > /dev/null \
	|| fatal "MCP comparison lost baseline windows, values or the imported metadata limitation"
