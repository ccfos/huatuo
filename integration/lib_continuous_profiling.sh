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

set -euo pipefail

if [[ -n "${__HUATUO_LIB_CONTINUOUS_PROFILING_SH_LOADED:-}" ]]; then
	return 0
fi
readonly __HUATUO_LIB_CONTINUOUS_PROFILING_SH_LOADED=1

# Leave more than two aggregation intervals for sample processing on busy CI VMs.
readonly CONTINUOUS_PROFILING_MULTI_WINDOW_SECONDS=25

CONTINUOUS_PROFILE_DIAGNOSTIC="no raw profile request made"
continuous_profile_status_diagnostic="no job status request made"

continuous_profiling_requirements() {
	require_commands docker
	docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
	require_commands jq ss timeout
	[[ -r /proc/sys/kernel/perf_event_paranoid ]] \
		|| skip "perf_event is unavailable"

	local paranoid
	paranoid=$(< /proc/sys/kernel/perf_event_paranoid)
	[[ "${paranoid}" -le 2 ]] \
		|| skip "kernel.perf_event_paranoid=${paranoid} blocks sampling"
}

continuous_profiling_cleanup() {
	local status=$1 target_pid=${2:-}

	[[ -n "${target_pid}" ]] && stop_by_pid "${target_pid}" 5 || true
	huatuo_apiserver_stop
	huatuo_bamai_stop "${HUATUO_BAMAI_TEST_TMPDIR}" || true
	if [[ -n "${STORAGE_CONTAINER_ID}" ]]; then
		if [[ ${status} -ne 0 ]]; then
			storage_dump_logs || true
		fi
		storage_stop || true
	fi
}

continuous_profiling_start_native_cpu_fixture() {
	local output_variable=$1
	local fixture_source=${2:-"${ROOT_DIR}/integration/testdata/test_profiler_callchain.user.c"}
	local fixture_bin="${HUATUO_BAMAI_TEST_TMPDIR}/callchain"
	local fixture_pid

	compile_user_fixture "${fixture_source}" "${fixture_bin}" -pthread
	"${fixture_bin}" > "${HUATUO_BAMAI_TEST_TMPDIR}/fixture.out" \
		2> "${HUATUO_BAMAI_TEST_TMPDIR}/fixture.err" &
	fixture_pid=$!
	kill -0 "${fixture_pid}" 2> /dev/null \
		|| fatal "CPU fixture exited immediately"
	printf -v "${output_variable}" '%s' "${fixture_pid}"
}

continuous_profile_create_cpu() {
	local response_file=$1 duration=$2
	local description=${3:-"create native CPU profile"}
	local status curl_status=0

	status=$(curl -sS "${CURL_TIMEOUT[@]}" -o "${response_file}" \
		-w '%{http_code}' -X POST \
		-H "Authorization: Bearer ${API_TOKEN}" \
		-H 'Content-Type: application/json' \
		"${APISERVER_ADDR}/v1/profiling" \
		-d "{\"hostname\":\"127.0.0.1\",\"duration_seconds\":${duration},\"scope\":\"host\",\"type\":\"cpu\",\"language\":\"c\",\"mode\":\"oncpu\"}") \
		|| curl_status=$?
	if [[ -r "${response_file}" ]]; then
		log_info "${description} response: $(< "${response_file}")"
	else
		log_error "${description} response file missing: ${response_file}"
	fi
	[[ ${curl_status} -eq 0 ]] \
		|| fatal "${description} request failed with curl exit code ${curl_status}"
	assert_eq "${status}" "201" "${description}" \
		|| fatal "${description} failed: $(< "${response_file}")"
}

continuous_profile_fetch_status() {
	local profile_id=$1 response_file=$2
	local status curl_status=0 error_file="${response_file%.json}.curl-error"

	# Truncate the previous response even if curl fails before receiving a body.
	: > "${response_file}" || return 1
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -H "Authorization: Bearer ${API_TOKEN}" \
		-o "${response_file}" -w '%{http_code}' \
		"${APISERVER_ADDR}/v1/profiling/${profile_id}" 2> "${error_file}") || curl_status=$?
	continuous_profile_status_diagnostic="curl exit=${curl_status}, HTTP status=${status}"
	[[ ${curl_status} -eq 0 && ${status} == 200 ]]
}

continuous_profile_status_matches() {
	local expected_status=$1 response_file=$2
	jq -es --arg expected_status "${expected_status}" \
		'length == 1 and (.[0] |
		 if ($expected_status == "completed" or
			$expected_status == "failed" or
			$expected_status == "stopped")
		 then .data.status == "terminal"
			and .data.terminal.outcome == $expected_status
		 else .data.status == $expected_status
		 end)' "${response_file}" > /dev/null 2>&1
}

continuous_profile_status_is() {
	local profile_id=$1 expected_status=$2 response_file=$3
	continuous_profile_fetch_status "${profile_id}" "${response_file}" || return 1
	continuous_profile_status_matches "${expected_status}" "${response_file}"
}

continuous_profile_completed() {
	local profile_id=$1 response_file=$2
	continuous_profile_fetch_status "${profile_id}" "${response_file}" || return 1
	continuous_profile_status_matches completed "${response_file}" && return 0
	if continuous_profile_status_matches terminal "${response_file}"; then
		# The public Job redacts execution errors; include the matching Node diagnostics.
		grep -F "${profile_id}" "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" \
			| tail -n 20 >&2 || true
		fatal "profile ${profile_id} finished without completing: ${continuous_profile_status_diagnostic}; last response: $(< "${response_file}")"
	fi
	return 1
}

continuous_profile_windows_are_stored() {
	local profile_id=$1 response_file=$2
	local status count

	status=$(
		curl -sS "${CURL_TIMEOUT[@]}" -o "${response_file}" -w '%{http_code}' \
			-H "Authorization: Bearer ${API_TOKEN}" \
			"${APISERVER_ADDR}/v1/profiling/${profile_id}/raw"
	) || {
		CONTINUOUS_PROFILE_DIAGNOSTIC="raw profile request failed before receiving an HTTP response"
		return 1
	}
	count=$(jq -er --arg id "${profile_id}" '
		.data.items
        | if (map(.started_timestamp) | unique | length) > 1
          then error("windows have different execution starts") else . end
        | if (map(.tracer_id) | unique | length) != length then error("duplicate window ID") else . end
        | map(
            has("uploaded_timestamp")
			and (.started_timestamp | type == "string")
			and (.observed_timestamp | type == "string")
			and has("profile_type")
			and has("profile")
			and .tracer_task_id == $id
 and (.tracer_id | type == "string" and length > 0) and .tracer_id != $id
 and .tracer_name == "profiler"
			and (has("profile_data") | not)
		)
		| if all then length else error("invalid raw profile contract") end
	' "${response_file}" 2> /dev/null) || {
		CONTINUOUS_PROFILE_DIAGNOSTIC="raw profile response status=${status}; invalid profile metadata; inspect ${response_file}"
		return 1
	}
	CONTINUOUS_PROFILE_DIAGNOSTIC="raw profile response status=${status}, windows=${count}"
	[[ "${status}" == "200" && "${count}" -ge 2 ]]
}

continuous_profiling_start_storage() {
	local index response="${HUATUO_BAMAI_TEST_TMPDIR}/create-index.json"
	storage_start "$@"
	index=$(storage_test_index huatuo_continuous_profiling_test)
	# Allocate the primary before the first timed profile commit on a cold node.
	storage_request "${response}" --max-time 65 -X PUT "${STORAGE_ADDR}/${index}" \
		-H 'Content-Type: application/json' --data '{"settings":{"number_of_replicas":0}}'
	jq -e '.acknowledged and .shards_acknowledged' "${response}" > /dev/null \
		|| fatal "profiling index ${index} has no acknowledged primary shard; see ${response}"
}

continuous_profiling_start_stack() {
	continuous_profiling_start_storage
	integration_huatuo_bamai_start \
		write_config_bamai_continuous_profiling \
		--region integration \
		--disable-kubelet \
		--log-level debug
	integration_huatuo_apiserver_start \
		write_config_apiserver_continuous_profiling \
		"$@"
}

profiling_window_json() {
	local id=$1 value=$2 sample_type=${3:-cpu}
	# jq 1.6 can print epoch nanoseconds as 1.7e+18, which Go rejects for int64.
	cat << EOF
{"tracer_id":"$id","started_unix_nano":1700000000000000000,
 "profile_name":"process_$sample_type","sample_types":[{"type":"$sample_type","unit":"nanoseconds"}],
 "aggregated":{"time_nanos":1700000001000000000,"frames":[{"name":"duplicate_window_fixture"}],
 "stacks":[[0]],"samples":[{"user_stack":1,"value":[$value]}]}}
EOF
}

profiling_publication_ready() {
	local index_pattern=$1 tracer_task_id=$2 profile_type=$3 output_dir=$4
	jq -nc --arg id "$tracer_task_id" '
 {}, {query:{bool:{filter:[
  {term:{"tracer_task_id.keyword":$id}}, {term:{"tracer_type.keyword":"profiling"}}
 ]}}}, {}, {query:{ids:{values:["profiling-publication:"+$id]}}}' \
		> "${output_dir}/profiling-publication-request.ndjson" || return 1
	storage_curl --fail -H 'Content-Type: application/x-ndjson' \
		"${STORAGE_ADDR}/${index_pattern}/_msearch" \
		--data-binary "@${output_dir}/profiling-publication-request.ndjson" \
		> "${output_dir}/profiling-publication.json" || return 1
	jq -e --arg type "$profile_type" '
 .responses | length == 2 and all(.[]; .error == null) and
 (.[0].hits.hits | length > 0 and all(.[]._source;
  .tracer_name == "profiler" and .profile_data.profile_type == $type and
  .profile_data.profile.time_nanos > 0 and .profile_data.profile.duration_nanos > 0 and
  (.profile_data.profile.sample | length > 0))) and
 (.[1].hits.hits | length == 1)' "${output_dir}/profiling-publication.json" > /dev/null
}
