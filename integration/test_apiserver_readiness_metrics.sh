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

# Verify huatuo-apiserver exposes its public readiness and metrics APIs.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

# The config writer reads the token from the calling test's scope.
readonly API_TOKEN="integration-admin"

require_commands curl jq ss

APISERVER_PORT=$(allocate_available_port) || fatal "failed to allocate an apiserver port"
readonly APISERVER_PORT
readonly APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"

cleanup() {
	huatuo_apiserver_stop
}
trap cleanup EXIT

assert_curl_succeeded() {
	local label=$1 response_file=$2 curl_status=$3
	[[ ${curl_status} -ne 0 ]] || return 0

	if [[ -r "${response_file}" ]]; then
		log_error "${label} response: $(< "${response_file}")"
	else
		log_error "${label} response file missing: ${response_file}"
	fi
	fatal "${label}: curl exited ${curl_status}"
}

assert_metrics_endpoint() {
	local body="${HUATUO_BAMAI_TEST_TMPDIR}/metrics.txt"
	local headers="${HUATUO_BAMAI_TEST_TMPDIR}/metrics.headers"
	local curl_status=0 status
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -D "${headers}" -o "${body}" \
		-w '%{http_code}' "${APISERVER_ADDR}/metrics") || curl_status=$?
	assert_curl_succeeded "GET /metrics" "${body}" "${curl_status}"

	assert_eq "${status}" "200" "GET /metrics status" \
		|| fatal "/metrics returned status ${status}"
	grep -qi '^Content-Type: text/plain' "${headers}" \
		|| fatal "/metrics did not return a Prometheus text content type"
	grep -q '^huatuo_apiserver_go_goroutines[{ ]' "${body}" \
		|| fatal "/metrics omitted huatuo-apiserver runtime metrics"
	grep -q '^huatuo_http_server_requests_total{method="GET",route="/readyz",status="204"} ' "${body}" \
		|| fatal "/metrics omitted the /readyz HTTP request counter"
	assert_metric_help "${body}" huatuo_http_server_requests_total \
		'cumulative HTTP server requests by route, method and status code.' || fatal "HTTP request HELP differs"
	assert_metric_help "${body}" huatuo_apiserver_build_info \
		'API server build information in labels; always 1.' || fatal "API server build HELP differs"
}

integration_huatuo_apiserver_start write_config_apiserver_base \
	--log-level debug
assert_readiness_endpoint "${APISERVER_ADDR}/readyz" "${HUATUO_BAMAI_TEST_TMPDIR}/readyz" \
	|| fatal "apiserver readiness contract failed"
assert_metrics_endpoint
assert_build_info "${APISERVER_ADDR}" huatuo_apiserver "" ""
assert_log_has_no_failure "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log" huatuo-apiserver

huatuo_apiserver_stop
write_config_apiserver_base > "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.conf"
cat >> "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.conf" << 'EOF'
[APIServer.RequestRateLimit]
    RequestsPerSecond = 1
    Burst = 1
EOF
integration_huatuo_apiserver_start : --log-level debug

# A request burst checks HTTP limiting independently of Job quotas.
readonly READINESS_RATE_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/rate-limit.json"
readonly READINESS_RATE_ERROR="${HUATUO_BAMAI_TEST_TMPDIR}/rate-limit.err"
readiness_rate_status=""
for readiness_rate_attempt in {1..20}; do
	readiness_rate_curl_status=0
	readiness_rate_status=$(curl -sS "${CURL_TIMEOUT[@]}" \
		-H "Authorization: Bearer ${API_TOKEN}" \
		-o "${READINESS_RATE_RESPONSE}" -w '%{http_code}' \
		"${APISERVER_ADDR}/v1/profiling/capabilities" 2> "${READINESS_RATE_ERROR}") || readiness_rate_curl_status=$?
	if [[ ${readiness_rate_curl_status} -ne 0 ]]; then
		report_http_response "rate limit request" "${READINESS_RATE_RESPONSE}" "${READINESS_RATE_ERROR}"
		fatal "rate limit request failed: curl exited ${readiness_rate_curl_status}"
	fi
	if [[ ${readiness_rate_status} == 429 ]]; then break; fi
	assert_eq "${readiness_rate_status}" 200 "capabilities before rate limit" \
		|| fatal "capabilities returned HTTP ${readiness_rate_status}; inspect ${READINESS_RATE_RESPONSE}"
done
report_http_response "rate limit response" "${READINESS_RATE_RESPONSE}" "${READINESS_RATE_ERROR}"
assert_eq "${readiness_rate_status}" 429 "HTTP request rate limit" \
	|| fatal "request burst did not reach the configured HTTP rate limit"
jq -e '.error.code == "rate_limited"' "${READINESS_RATE_RESPONSE}" > /dev/null \
	|| fatal "HTTP rate limit did not return rate_limited"
assert_log_has_no_failure "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log" huatuo-apiserver
