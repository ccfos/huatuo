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

# Read the existing Compose stack and retain requests and responses for replay.
set -euo pipefail

if [[ ${1:-} == --help || ${1:-} == -h ]]; then
	printf 'Usage: bash build/docker/run_test_mcp.sh\nRun make compose-dev-up first. Prints MCP requests and responses for all seven tools.\nOptional inputs: MCP_API_URL, MCP_API_TOKEN, MCP_REGION, MCP_HOSTNAME, MCP_METRIC_NAME, MCP_START, MCP_END.\nMCP_METRIC_NAME defaults to huatuo_bamai_cpu_util_total; select a metric with one series on the node.\nMCP_START and MCP_END use UTC seconds, for example 2026-11-27T09:00:00Z. Default: last 10 minutes.\n'
	exit 0
fi
if (($#)); then
	printf 'Unexpected argument: %s; use --help.\n' "$1" >&2
	exit 2
fi

readonly MCP_API_URL=${MCP_API_URL:-http://127.0.0.1:12740/v1/mcp}
readonly MCP_API_TOKEN=${MCP_API_TOKEN:-huatuo-dev-api-token}
readonly MCP_REGION=${MCP_REGION:-pre-test}
readonly MCP_HOSTNAME=${MCP_HOSTNAME:-huatuo-dev-node}
readonly MCP_METRIC_NAME=${MCP_METRIC_NAME:-huatuo_bamai_cpu_util_total}
readonly MCP_PROFILE_TYPE='process_cpu:cpu:nanoseconds:cpu:nanoseconds'
readonly MCP_CURL_TIMEOUT=(--connect-timeout 2 --max-time 40)

for mcp_command in curl jq mktemp; do
	command -v "$mcp_command" > /dev/null || {
		printf 'Install %s before running the MCP examples.\n' "$mcp_command" >&2
		exit 1
	}
done
mcp_output_dir=$(mktemp -d "${TMPDIR:-/tmp}/huatuo-mcp.XXXXXX")
printf 'MCP endpoint: %s\nRequests and responses: %s\n' "$MCP_API_URL" "$mcp_output_dir"

mcp_request() {
	local name=$1 method=$2 params=$3 status curl_status=0
	local request_file="${mcp_output_dir}/${name}.request.json"
	local response_file="${mcp_output_dir}/${name}.response.json"
	jq -n --arg method "$method" --argjson params "$params" \
		'{jsonrpc:"2.0",id:1,method:$method,params:$params}
         | if .method == "notifications/initialized" then del(.id) else . end' > "$request_file" || return 1
	printf '\n>>> %s\nPOST %s\n' "$name" "$MCP_API_URL"
	cat "$request_file"
	status=$(curl -sS "${MCP_CURL_TIMEOUT[@]}" \
		-H "Authorization: Bearer ${MCP_API_TOKEN}" \
		-H 'Content-Type: application/json' \
		-H 'Accept: application/json, text/event-stream' \
		-H 'MCP-Protocol-Version: 2025-11-25' \
		--data-binary "@${request_file}" -o "$response_file" -w '%{http_code}' \
		"$MCP_API_URL") || curl_status=$?
	printf '\n<<< HTTP %s\n' "$status"
	if [[ -s $response_file ]]; then
		jq . "$response_file" || {
			cat "$response_file"
			printf '\nMCP response is not JSON; inspect %s.\n' "$response_file" >&2
			return 1
		}
	fi
	if ((curl_status != 0)); then
		printf 'MCP transport failed (curl %s); run make compose-dev-up and inspect %s.\n' "$curl_status" "$response_file" >&2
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

mcp_request initialize initialize \
	'{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"huatuo-compose-example","version":"1.0"}}'
mcp_request initialized notifications/initialized '{}'
mcp_request tools_list tools/list '{}'

mcp_window=$(jq -nc --arg window_start "${MCP_START:-}" --arg window_end "${MCP_END:-}" '
 now | floor | {
   start:(if $window_start == "" then (. - 600 | todateiso8601) else $window_start end),
   end:(if $window_end == "" then todateiso8601 else $window_end end)
 }')
mcp_baseline_window=$(jq -c '
 (.start | fromdateiso8601) as $window_start | (.end | fromdateiso8601) as $window_end
 | .end = (($window_start + (($window_end - $window_start) / 2 | floor)) | todateiso8601)' <<< "$mcp_window")
mcp_target_window=$(jq -c --argjson baseline "$mcp_baseline_window" '.start=$baseline.end' <<< "$mcp_window")

mcp_request search_objects tools/call "$(jq -nc \
	--arg region "$MCP_REGION" --arg hostname "$MCP_HOSTNAME" --argjson window "$mcp_window" \
	'{name:"search_objects",arguments:{regions:[$region],scope:{hostname:$hostname},window:$window,page:{limit:1}}}')"
mcp_object=$(jq -ce '.result.structuredContent.objects[0].object.ref // empty' \
	"${mcp_output_dir}/search_objects.response.json") || {
	printf 'No observations found for %s/%s. Wait for a Prometheus scrape (15s), then retry or set MCP_START/MCP_END.\n' "$MCP_REGION" "$MCP_HOSTNAME" >&2
	exit 1
}
mcp_scope=$(jq -nc --arg region "$MCP_REGION" --argjson object "$mcp_object" --argjson window "$mcp_window" \
	'{regions:[$region],object:$object,window:$window}')

mcp_request search_observations tools/call "$(jq -nc --argjson scope "$mcp_scope" \
	'{name:"search_observations",arguments:($scope + {forms:["event","autotracing","profile"],page:{limit:20}})}')"
for mcp_mode in time_series summary changes comparison; do
	mcp_request "query_metrics_${mcp_mode}" tools/call "$(jq -nc \
		--arg region "$MCP_REGION" --arg hostname "$MCP_HOSTNAME" --arg mode "$mcp_mode" \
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

for mcp_tool in query_events query_traces; do
	mcp_request "$mcp_tool" tools/call "$(jq -c --arg name "$mcp_tool" --argjson scope "$mcp_scope" '
 {name:$name,arguments:($scope + {page:{limit:2},tracer_names:[
   .result.structuredContent.observations[] | select(.query_tool==$name) | .query_arguments.tracer_names[]
 ]})}' "${mcp_output_dir}/search_observations.response.json")"
done

mcp_selector=$(jq -c --arg type "$MCP_PROFILE_TYPE" '. + {profile_type_id:$type}' <<< "$mcp_scope")
mcp_request query_profiles tools/call "$(jq -nc --argjson selector "$mcp_selector" \
	'{name:"query_profiles",arguments:{selector:$selector,top_n:5,sort_by:"total"}}')"
mcp_request compare_profiles tools/call "$(jq -nc --argjson selector "$mcp_selector" \
	--argjson baseline "$mcp_baseline_window" --argjson target "$mcp_target_window" \
	'{name:"compare_profiles",arguments:{baseline:($selector|.window=$baseline),target:($selector|.window=$target),
      method:"both",normalization:"none",match_by:"stack",top_n:5}}')"

printf '\nRequests and complete responses saved in %s\n' "$mcp_output_dir"
