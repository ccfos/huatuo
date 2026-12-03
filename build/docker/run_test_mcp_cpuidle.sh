#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Run Rally against a test Pod, then verify the resulting AutoTracing record using MCP.
set -euo pipefail

if [[ ${1:-} == --help || ${1:-} == -h ]]; then
	printf '%s\n' 'Usage: bash build/docker/run_test_mcp_cpuidle.sh' \
		'Run make compose-dev-up first. Starts a Rally workload and verifies cpuidle through MCP.' \
		'Optional inputs: MCP_API_URL, MCP_API_TOKEN, MCP_METRIC_NAME.' \
		'MCP_METRIC_NAME defaults to huatuo_bamai_cpu_util_total; select a metric with one series on the node.'
	exit 0
fi
if (($#)); then
	printf 'Unexpected argument: %s; use --help.\n' "$1" >&2
	exit 2
fi

readonly MCP_SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
readonly MCP_API_URL=${MCP_API_URL:-http://127.0.0.1:12740/v1/mcp}
readonly MCP_API_TOKEN=${MCP_API_TOKEN:-huatuo-dev-api-token}
readonly MCP_METRIC_NAME=${MCP_METRIC_NAME:-huatuo_bamai_cpu_util_total}
readonly MCP_PROFILE_TYPE='process_cpu:cpu:nanoseconds:cpu:nanoseconds'
readonly MCP_CURL_TIMEOUT=(--connect-timeout 2 --max-time 40)
readonly MCP_IDLE_SECONDS=30
readonly MCP_TRACE_WAIT_SECONDS=45

for mcp_command in curl jq mktemp tee; do
	command -v "$mcp_command" > /dev/null || {
		printf 'Install %s before running the MCP examples.\n' "$mcp_command" >&2
		exit 1
	}
done

mcp_log_finish() {
	local status=$?
	# Close the pipe back to tee before waiting for it to flush the run log.
	exec >&"$mcp_console_stdout" 2>&"$mcp_console_stderr"
	if ! wait "$mcp_log_pid"; then
		printf 'Failed to save MCP output to %s/mcp.log.\n' "$mcp_output_dir" >&2
		if ((status == 0)); then status=1; fi
	fi
	exit "$status"
}

mcp_output_dir=$(mktemp -d "${TMPDIR:-/tmp}/huatuo-mcp.XXXXXX")
exec {mcp_console_stdout}>&1 {mcp_console_stderr}>&2
# Keep the archive writable even if a downstream console reader closes its pipe.
exec > >(tee -p -- "${mcp_output_dir}/mcp.log") 2>&1
mcp_log_pid=$!
trap mcp_log_finish EXIT

printf 'MCP endpoint: %s\nRequests and responses: %s\nRun log: %s/mcp.log\n' "$MCP_API_URL" "$mcp_output_dir" "$mcp_output_dir"

mcp_request() {
	local name=$1 method=$2 params=$3 status curl_status=0
	local request_file="${mcp_output_dir}/${name}.request.json"
	local response_file="${mcp_output_dir}/${name}.response.json"
	jq -n --arg method "$method" --argjson params "$params" \
		'{jsonrpc:"2.0",id:1,method:$method,params:$params}
         | if .method == "notifications/initialized" then del(.id) else . end' > "$request_file" || return 1
	printf '\n>>> %s\nPOST %s\n' "$name" "$MCP_API_URL"
	cat "$request_file"
	: > "$response_file" || return 1
	status=$(curl -sS "${MCP_CURL_TIMEOUT[@]}" \
		-H "Authorization: Bearer ${MCP_API_TOKEN}" \
		-H 'Content-Type: application/json' \
		-H 'Accept: application/json, text/event-stream' \
		-H 'MCP-Protocol-Version: 2025-11-25' \
		--data-binary "@${request_file}" -o "$response_file" -w '%{http_code}' \
		"$MCP_API_URL") || curl_status=$?
	printf '\n<<< HTTP %s\n' "$status"
	if [[ -s $response_file ]]; then
		cat "$response_file" || return 1
		printf '\n'
	fi
	if ((curl_status != 0)); then
		printf 'MCP transport failed (curl %s); run make compose-dev-up and inspect %s.\n' "$curl_status" "$response_file" >&2
		return 1
	fi
	if [[ -s $response_file ]] && ! jq empty "$response_file"; then
		printf 'MCP response is not JSON; inspect %s.\n' "$response_file" >&2
		return 1
	fi
	if [[ $method == notifications/initialized ]]; then
		[[ $status == 202 || $status == 204 ]] && return 0
	elif [[ $status == 200 ]] && jq -e \
		'.error == null and .result != null and (.result.isError // false) == false' "$response_file" > /dev/null; then
		return 0
	fi
	printf 'MCP %s failed; inspect %s.\n' "$name" "$response_file" >&2
	return 1
}

mcp_query_cpuidle() {
	local scope=$1 container_id=$2 params count deadline=$((SECONDS + MCP_TRACE_WAIT_SECONDS))
	local response_file="${mcp_output_dir}/query_traces.response.json"
	params=$(jq -nc --argjson scope "$scope" --arg container_id "$container_id" '
 {name:"query_traces",arguments:($scope + {tracer_names:["cpuidle"],page:{limit:2},
  filters:[{name:"container_id",operator:"eq",values:[{kind:"string",string:$container_id}]}]})}') || return 1
	while :; do
		mcp_request query_traces tools/call "$params" || return 1
		count=$(jq -er '.result.structuredContent | select(.query_status.status == "ok") | .documents | arrays | length' "$response_file") || {
			printf 'Expected query_traces documents with status ok; inspect %s.\n' "$response_file" >&2
			return 1
		}
		if ((count > 0)); then break; fi
		if ((SECONDS >= deadline)); then
			printf 'Rally completed, but no cpuidle record was published for %s; inspect %s and %s.\n' \
				"$container_id" "$response_file" "$mcp_workload_file" >&2
			return 1
		fi
		sleep 3 || return 1
	done
	jq -e --arg container_id "$container_id" '
 any(.result.structuredContent.documents[];
   .container_id == $container_id and .tracer_name == "cpuidle" and .tracer_type == "autotracing"
   and (.tracer_id | strings | length > 0)
   and (.tracer_data | type == "object" and (has("flamedata") | not)
     and (.profile_tool == "perf" or .profile_tool == "profiler"))
   and (.flamegraph_view_url | strings | length > 0))' "$response_file" > /dev/null || {
		printf 'Expected a cpuidle trace for %s with a tracer ID, profiling tool and view URL; inspect %s.\n' \
			"$container_id" "$response_file" >&2
		return 1
	}
}

mcp_workload_file="${mcp_output_dir}/workload.json"
if ! bash "${MCP_SCRIPT_DIR}/run_test_elasticsearch_profiling.sh" \
	--load-only --with-idle-time "$MCP_IDLE_SECONDS" > "$mcp_workload_file"; then
	printf 'Elasticsearch workload failed; inspect %s.\n' "$mcp_workload_file" >&2
	exit 1
fi
if ! read -r mcp_region mcp_hostname mcp_container_id < <(jq -er '
 select(.status == "passed") | [.region,.hostname,.container_id]
 | select(all(.[]; strings and length > 0)) | @tsv' "$mcp_workload_file"); then
	printf 'Elasticsearch workload result is missing its region, node or container ID; inspect %s.\n' "$mcp_workload_file" >&2
	exit 1
fi
mcp_window=$(jq -ce '.window | select((.start | fromdateiso8601) < (.end | fromdateiso8601))' "$mcp_workload_file") || {
	printf 'Elasticsearch workload result has an invalid time window; inspect %s.\n' "$mcp_workload_file" >&2
	exit 1
}

mcp_request initialize initialize \
	'{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"huatuo-compose-example","version":"1.0"}}'
mcp_request initialized notifications/initialized '{}'
mcp_request tools_list tools/list '{}'

mcp_baseline_window=$(jq -c '
 (.start | fromdateiso8601) as $window_start | (.end | fromdateiso8601) as $window_end
 | .end = (($window_start + (($window_end - $window_start) / 2 | floor)) | todateiso8601)' <<< "$mcp_window")
mcp_target_window=$(jq -c --argjson baseline "$mcp_baseline_window" '.start=$baseline.end' <<< "$mcp_window")

mcp_request search_objects tools/call "$(jq -nc \
	--arg region "$mcp_region" --arg hostname "$mcp_hostname" --argjson window "$mcp_window" \
	'{name:"search_objects",arguments:{regions:[$region],scope:{hostname:$hostname},window:$window,page:{limit:1}}}')"
mcp_object=$(jq -ce '.result.structuredContent.objects[0].object.ref // empty' \
	"${mcp_output_dir}/search_objects.response.json") || {
	printf 'No observations found for %s/%s during the Rally workload; inspect %s/search_objects.response.json.\n' \
		"$mcp_region" "$mcp_hostname" "$mcp_output_dir" >&2
	exit 1
}
mcp_scope=$(jq -nc --arg region "$mcp_region" --argjson object "$mcp_object" --argjson window "$mcp_window" \
	'{regions:[$region],object:$object,window:$window}')

mcp_trace_status=0
mcp_query_cpuidle "$mcp_scope" "$mcp_container_id" || mcp_trace_status=$?

mcp_request search_observations tools/call "$(jq -nc --argjson scope "$mcp_scope" \
	'{name:"search_observations",arguments:($scope + {forms:["event","autotracing","profile"],page:{limit:20}})}')"
for mcp_mode in time_series summary changes comparison; do
	mcp_request "query_metrics_${mcp_mode}" tools/call "$(jq -nc \
		--arg region "$mcp_region" --arg hostname "$mcp_hostname" --arg mode "$mcp_mode" \
		--arg name "$MCP_METRIC_NAME" --argjson window "$mcp_window" \
		--argjson baseline "$mcp_baseline_window" --argjson target "$mcp_target_window" '
 {name:"query_metrics",arguments:{regions:[$region],names:[$name],window:$window,mode:$mode,
  filters:[{name:"hostname",operator:"eq",values:[{kind:"string",string:$hostname}]}],
  max_series:1}}
 | if $mode == "time_series" or $mode == "changes" then .arguments.step_seconds=30 else . end
 | if $mode == "comparison" then
     .arguments.window=$target | .arguments.baselines=[{id:"first_half",windows:[$baseline]}]
   else . end')"
done

for mcp_comparison_side in baseline target; do
	mcp_series_params=$(jq -ce --arg side "$mcp_comparison_side" '
  .params
  | if $side == "baseline" then
      .arguments.window = .arguments.baselines[0].windows[0]
    else . end
  | .arguments |= (del(.baselines) + {mode:"time_series",step_seconds:15})
' "${mcp_output_dir}/query_metrics_comparison.request.json")
	mcp_request "query_metrics_comparison_${mcp_comparison_side}_time_series" tools/call "$mcp_series_params"
done

mcp_request query_events tools/call "$(jq -c --argjson scope "$mcp_scope" '
 {name:"query_events",arguments:($scope + {page:{limit:2},tracer_names:[
   .result.structuredContent.observations[] | select(.query_tool=="query_events") | .query_arguments.tracer_names[]
 ]})}' "${mcp_output_dir}/search_observations.response.json")"

mcp_selector=$(jq -c --arg type "$MCP_PROFILE_TYPE" '. + {profile_type_id:$type}' <<< "$mcp_scope")
mcp_request query_profiles tools/call "$(jq -nc --argjson selector "$mcp_selector" \
	'{name:"query_profiles",arguments:{selector:$selector,top_n:5,sort_by:"total"}}')"
mcp_request compare_profiles tools/call "$(jq -nc --argjson selector "$mcp_selector" \
	--argjson baseline "$mcp_baseline_window" --argjson target "$mcp_target_window" \
	'{name:"compare_profiles",arguments:{baseline:($selector|.window=$baseline),target:($selector|.window=$target),
      method:"both",normalization:"none",match_by:"stack",top_n:5}}')"

printf '\nRequests and complete responses saved in %s\n' "$mcp_output_dir"
exit "$mcp_trace_status"
