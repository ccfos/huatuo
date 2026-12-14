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

# Verify the generated Node configuration API and persisted update.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

readonly CURL_TIMEOUT=(--connect-timeout 2 --max-time 3)

require_commands curl jq ss

config_response_file=""
config_error_file=""
config_curl_status=0
config_http_status=""

cleanup() {
	huatuo_bamai_stop
}
trap cleanup EXIT

write_config_bamai_config_api() {
	write_config_enabled_modules tracing_status
	write_config_bamai_auth
	write_config_bamai_http
}

request_config_api() {
	local label=$1 path=$2 content_type=$3 request_body=$4 authenticated=$5
	local auth_args=()
	config_response_file="${HUATUO_BAMAI_TEST_TMPDIR}/${label}.body"
	config_error_file="${HUATUO_BAMAI_TEST_TMPDIR}/${label}.curl-error"
	config_curl_status=0
	config_http_status=""
	if [[ "${authenticated}" == "true" ]]; then
		auth_args=(-H "Authorization: Bearer ${INTEGRATION_NODE_API_TOKEN}")
	fi

	config_http_status=$(curl -sS "${CURL_TIMEOUT[@]}" \
		-o "${config_response_file}" -w '%{http_code}' -X PUT \
		-H "Content-Type: ${content_type}" "${auth_args[@]}" \
		"${HUATUO_BAMAI_ADDR}${path}" -d "${request_body}" \
		2> "${config_error_file}") || config_curl_status=$?
	report_http_response "${label}" "${config_response_file}" "${config_error_file}"
}

assert_config_error() {
	local label=$1 path=$2 content_type=$3 request_body=$4 expected_status=$5
	local expected_code=$6 authenticated=$7

	request_config_api "${label}" "${path}" "${content_type}" \
		"${request_body}" "${authenticated}"
	if [[ ${config_curl_status} -ne 0 ]]; then
		fatal "${label}: curl exited ${config_curl_status}"
	fi
	assert_eq "${config_http_status}" "${expected_status}" "${label} status" \
		|| fatal "${label} returned status ${config_http_status}, expected ${expected_status}"
	jq -e --arg expected_code "${expected_code}" \
		'.error.code == $expected_code' "${config_response_file}" > /dev/null \
		|| fatal "${label} did not return ${expected_code}: $(< "${config_response_file}")"
}

assert_openapi_contract() {
	local response_file="${HUATUO_BAMAI_TEST_TMPDIR}/node-openapi.json"
	local error_file="${HUATUO_BAMAI_TEST_TMPDIR}/node-openapi.curl-error"
	local curl_status=0 status

	status=$(curl -sS "${CURL_TIMEOUT[@]}" \
		"${HUATUO_BAMAI_ADDR}/openapi.json" -o "${response_file}" \
		-w '%{http_code}' 2> "${error_file}") || curl_status=$?
	if [[ ${curl_status} -ne 0 || "${status}" != "200" ]]; then
		report_http_response "GET /openapi.json" "${response_file}" "${error_file}"
		fatal "GET /openapi.json: curl exited ${curl_status}, status ${status:-unavailable}"
	fi
	jq -e '
        .paths["/v1/config"].put as $operation
        | .components.schemas.UpdateConfigRequest as $request
        | ($operation.security[0].BearerAuth == [])
          and ($operation.requestBody.required == true)
          and ($operation.responses["204"].description != null)
          and ($request.additionalProperties == false)
          and ($request.required == ["config"])
          and ($request.properties.config.minProperties == 1)
          and ($request.properties.config.additionalProperties["x-go-type"]
            == "json.RawMessage")
    ' "${response_file}" > /dev/null \
		|| fatal "Node OpenAPI omitted the configuration update contract"
}

assert_persisted_config() {
	assert_toml_values "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf" '{
		"EnabledModules": ["tracing_status", "cpu_stat"],
		"BlackList": ["dropwatch", "netdev_hw"],
		"Runtime.CPULimitCores": 1.5,
		"Runtime.MemoryLimitMiB": 1024,
		"AutoTracing.MemoryThresholdSnapshot.IntervalTracing": 60,
		"AutoTracing.MemoryThresholdSnapshot.RunTracingToolTimeout": 3,
		"AutoTracing.MemoryThresholdSnapshot.MaxMemoryObjectEntries": 7
	}'
}

assert_config_updated() {
	[[ ${config_curl_status} -eq 0 ]] || fatal "update-config: curl exited ${config_curl_status}"
	assert_eq "${config_http_status}" "204" "update-config status" \
		|| fatal "update-config returned status ${config_http_status}, expected 204"
	[[ ! -s "${config_response_file}" ]] \
		|| fatal "update-config returned a non-empty response: $(< "${config_response_file}")"
	assert_persisted_config
}

integration_huatuo_bamai_start write_config_bamai_config_api
assert_openapi_contract
assert_config_error missing-auth /v1/config application/json \
	'{"config":{"Runtime.MemoryLimitMiB":1024}}' 401 unauthenticated false
assert_config_error unsupported-media /v1/config text/plain \
	'{"config":{"Runtime.MemoryLimitMiB":1024}}' 415 unsupported_media_type true
assert_config_error empty-config /v1/config application/json \
	'{"config":{}}' 400 invalid_request true
assert_config_error unknown-key /v1/config application/json \
	'{"config":{"NotExist":1}}' 400 invalid_request true
assert_config_error invalid-tracing-interval /v1/config application/json \
	'{"config":{"AutoTracing.MemoryThresholdSnapshot.IntervalTracing":0}}' 400 invalid_request true
assert_config_error invalid-tracing-tool-timeout /v1/config application/json \
	'{"config":{"AutoTracing.MemoryThresholdSnapshot.RunTracingToolTimeout":0}}' 400 invalid_request true
assert_config_error invalid-max-memory-object-entries /v1/config application/json \
	'{"config":{"AutoTracing.MemoryThresholdSnapshot.MaxMemoryObjectEntries":101}}' 400 invalid_request true
assert_config_error unknown-module /v1/config application/json \
	'{"config":{"EnabledModules":["missing"]}}' 400 invalid_request true
assert_config_error empty-module-name /v1/config application/json \
	'{"config":{"EnabledModules":[""]}}' 400 invalid_request true
assert_config_error invalid-module-type /v1/config application/json \
	'{"config":{"EnabledModules":"cpu_stat"}}' 400 invalid_request true
assert_config_error legacy-route /config application/json \
	'{"config":{"Runtime.MemoryLimitMiB":1024}}' 404 route_not_found true

request_config_api update-config /v1/config application/json \
	'{"config":{
        "EnabledModules":["tracing_status","cpu_stat"],
        "BlackList":["dropwatch","netdev_hw"],
        "Runtime.CPULimitCores":1.5,
        "Runtime.MemoryLimitMiB":1024,
        "AutoTracing.MemoryThresholdSnapshot.IntervalTracing":60,
        "AutoTracing.MemoryThresholdSnapshot.RunTracingToolTimeout":3,
        "AutoTracing.MemoryThresholdSnapshot.MaxMemoryObjectEntries":7
    }}' true
assert_config_updated
huatuo_bamai_collect_metrics
assert_metrics "module selection waits for restart" -- 'scrape_collector_success\{.*collector="cpu_stat"'
assert_huatuo_bamai_shutdown
integration_huatuo_bamai_start :
huatuo_bamai_collect_metrics
assert_metrics "module selection after restart" 'scrape_collector_success\{.*collector="cpu_stat"'
assert_log_has_no_failure "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" huatuo-bamai
