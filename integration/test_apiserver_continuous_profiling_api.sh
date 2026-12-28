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

# Verify the complete native CPU continuous-profiling path: apiserver creates
# a bamai Operation, profiler uploads multiple windows through Toolstream, and
# the apiserver reads the stored profiles back from Elasticsearch.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_continuous_profiling.sh"

readonly ES_PASSWORD="huatuo-integration"
readonly API_TOKEN="integration-admin"
readonly OTHER_API_TOKEN="integration-other"
readonly PROFILE_INTERVAL=5

continuous_profiling_requirements

APISERVER_PORT=$(allocate_available_port) || fatal "failed to allocate an apiserver port"
readonly APISERVER_PORT
readonly APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
readonly PROFILE_CREATE_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/create-profile.json"
readonly PROFILE_STATUS_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/profile-status.json"
readonly PROFILE_RAW_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/profiles-raw.json"
readonly PROFILE_LIST_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/profiles-list.json"

TARGET_PID=""
PROFILE_ID=""

cleanup() {
	local status=$?
	continuous_profiling_cleanup "${status}" "${TARGET_PID}"
}
trap cleanup EXIT

exercise_profile_lifecycle() {
	local curl_status=0
	local status

	wait_until 10 1 continuous_profile_status_is \
		"${PROFILE_ID}" running "${PROFILE_STATUS_RESPONSE}" \
		|| fatal "profile did not enter running state"

	status=$(curl -sS "${CURL_TIMEOUT[@]}" \
		-o "${HUATUO_BAMAI_TEST_TMPDIR}/forbidden.json" -w '%{http_code}' \
		-H "Authorization: Bearer ${OTHER_API_TOKEN}" \
		"${APISERVER_ADDR}/v1/profiling/${PROFILE_ID}")
	assert_eq "${status}" "403" "non-owner profile access" \
		|| fatal "profile was visible to a non-owner"

	wait_until 60 2 continuous_profile_completed \
		"${PROFILE_ID}" "${PROFILE_STATUS_RESPONSE}" \
		|| fatal "profile did not complete: ${continuous_profile_status_diagnostic}; last response: $(< "${PROFILE_STATUS_RESPONSE}")"
	jq -e --argjson duration "${CONTINUOUS_PROFILING_MULTI_WINDOW_SECONDS}" \
		'.data.duration_seconds == $duration
			and .data.created_at != null
			and .data.ended_at != null
			and .data.flamegraph_view_url != null
			and .data.terminal.outcome == "completed"
			and .data.terminal.reason == null
			and (.data | has("agent_task_id") | not)
			and (.data | has("tracer_args") | not)' \
		"${PROFILE_STATUS_RESPONSE}" > /dev/null \
		|| fatal "completed profile metadata is incomplete"

	wait_until 90 2 continuous_profile_windows_are_stored \
		"${PROFILE_ID}" "${PROFILE_RAW_RESPONSE}" \
		|| fatal "profiling windows were not stored: ${CONTINUOUS_PROFILE_DIAGNOSTIC}"
	# Stack frame ordering is covered by lower-level profiler tests; this test
	# verifies only the API, Job lifecycle, transport, and storage contract.

	status=$(curl -sS "${CURL_TIMEOUT[@]}" -o "${PROFILE_LIST_RESPONSE}" \
		-w '%{http_code}' -H "Authorization: Bearer ${API_TOKEN}" \
		"${APISERVER_ADDR}/v1/profiling?limit=1&offset=0") || curl_status=$?
	if [[ -r "${PROFILE_LIST_RESPONSE}" ]]; then
		log_info "list profiles response: $(< "${PROFILE_LIST_RESPONSE}")"
	else
		log_error "list profiles response file missing: ${PROFILE_LIST_RESPONSE}"
	fi
	((curl_status == 0)) \
		|| fatal "list profiles request failed with curl status ${curl_status}"
	assert_eq "${status}" "200" "list completed profiles" \
		|| fatal "list completed profiles status ${status}, want 200"
	jq -e --arg id "${PROFILE_ID}" \
		'.data.limit == 1
			and .data.offset == 0
			and .data.has_more == false
			and (.data.items | length) == 1
			and .data.items[0].request_id == $id' \
		"${PROFILE_LIST_RESPONSE}" > /dev/null \
		|| fatal "profile list did not return the completed Job"
}

exercise_profile_zero_limit() {
	local path=$1 status
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -o "${PROFILE_LIST_RESPONSE}" -w '%{http_code}' \
		-H "Authorization: Bearer ${API_TOKEN}" "${APISERVER_ADDR}${path}?limit=0")
	assert_eq "${status}" 400 "zero limit" || fatal "zero limit response: $(< "${PROFILE_LIST_RESPONSE}")"
	jq -e '.error.code == "invalid_request"' \
		"${PROFILE_LIST_RESPONSE}" > /dev/null || fatal "zero limit must return invalid_request: $(< "${PROFILE_LIST_RESPONSE}")"
}

continuous_profiling_start_stack

continuous_profiling_start_native_cpu_fixture TARGET_PID
continuous_profile_create_cpu "${PROFILE_CREATE_RESPONSE}" "${CONTINUOUS_PROFILING_MULTI_WINDOW_SECONDS}"
PROFILE_ID=$(jq -er '.data.request_id' "${PROFILE_CREATE_RESPONSE}") \
	|| fatal "profile creation response has no Job request ID"
exercise_profile_lifecycle
exercise_profile_zero_limit "/v1/profiling"
exercise_profile_zero_limit "/v1/profiling/${PROFILE_ID}/raw"
assert_log_has_no_failure \
	"${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "huatuo-bamai"
assert_log_has_no_failure \
	"${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log" "huatuo-apiserver"
