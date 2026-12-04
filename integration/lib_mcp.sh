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

# MCP requests and transport assertions use the integration harness's timeout and diagnostics.
mcp_tool_request() {
	local tool=$1 arguments=$2
	jq -nc --arg name "$tool" --argjson arguments "$arguments" '
		{jsonrpc: "2.0", id: 1, method: "tools/call", params: {name: $name, arguments: $arguments}}
	'
}

assert_mcp_http() {
	local endpoint=$1 expected_status=$2 token=$3 request=$4 response_file=$5
	local status curl_status=0
	local -a headers=(
		-H 'Content-Type: application/json'
		-H 'Accept: application/json, text/event-stream'
		-H 'MCP-Protocol-Version: 2025-11-25'
	)
	if [[ -n $token ]]; then
		headers+=(-H "Authorization: Bearer ${token}")
	fi

	: > "$response_file" || return 1
	status=$(curl -sS "${CURL_TIMEOUT[@]}" "${headers[@]}" \
		-d "$request" -o "$response_file" -w '%{http_code}' "$endpoint") || curl_status=$?
	log_info "MCP HTTP ${status}: response=${response_file}" >&2
	if [[ -s $response_file ]]; then
		log_info "MCP response: $(< "$response_file")" >&2
	fi
	assert_eq "$curl_status" 0 "MCP transport" || return 1
	assert_eq "$status" "$expected_status" "MCP HTTP status" || return 1
}
