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
# Verify tracing admission, CLI output, and node lifecycle.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver_tracing.sh"

# Read ES directly because unsuccessful jobs cannot serve raw results.
tracing_visible_sequences_are() {
	local id=$1 sequences=$2 query result="${HUATUO_BAMAI_TEST_TMPDIR}/tracing-sequences.json"
	query=$(jq -nc --arg id "${id}" '{query:{term:{"tracer_task_id.keyword":$id}},size:10,_source:["tracer_data.sequence"]}')
	storage_request "${result}" -H 'Content-Type: application/json' --data-binary "${query}" \
		"${STORAGE_ADDR}/${TRACING_INDEX}/_search" || return 1
	jq -e --argjson expected "${sequences}" '([.hits.hits[]._source.tracer_data.sequence]|sort)==$expected' "${result}" > /dev/null
}

# Reject reserved names during startup, before starting the test storage service.
write_config_apiserver_admin "${TRACING_API_TOKEN}" > "${HUATUO_BAMAI_TEST_TMPDIR}/reserved.conf"
cat >> "${HUATUO_BAMAI_TEST_TMPDIR}/reserved.conf" << 'CONFIG'
[Agent.Auth]
BearerToken = "node"
[Tracing]
Tools = ["irqtracing"]
CONFIG
if timeout 5 "${HUATUO_APISERVER_BIN}" --config-dir "${HUATUO_BAMAI_TEST_TMPDIR}" --config reserved.conf \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/reserved.log" 2>&1; then
	fatal "apiserver accepted a reserved tool in Tracing.Tools"
fi
rg -q 'Tracing.Tools.*irqtracing.*must use /v1/profiling' "${HUATUO_BAMAI_TEST_TMPDIR}/reserved.log" \
	|| fatal "missing configuration error: $(< "${HUATUO_BAMAI_TEST_TMPDIR}/reserved.log")"
start_tracing_stack dropwatch iotracing

# Node admission cannot override the apiserver's dedicated API ownership.
for tracing_cli in profiler irqtracing; do
	tracing_body=$(jq -nc --arg cli "${tracing_cli}" \
		'{hostname:"127.0.0.1",cli:$cli,args:[],execution_timeout_seconds:30}')
	tracing_request POST /v1/tracing 400 "${tracing_body}"
	jq -e '.error.code=="invalid_request" and (.error.message|contains("must use /v1/profiling"))' \
		"${TRACING_RESPONSE}" > /dev/null || fatal "reserved CLI did not return the admission error"
done
for tracing_arg in help h --help -h --h=true --version -v; do
	tracing_body=$(jq -nc --arg arg "${tracing_arg}" \
		'{hostname:"127.0.0.1",cli:"iotracing",args:[$arg],execution_timeout_seconds:30}')
	tracing_request POST /v1/tracing 400 "${tracing_body}"
	jq -e '.error.code=="invalid_request"' "${TRACING_RESPONSE}" > /dev/null || fatal "missing admission error for ${tracing_arg}"
done

# Each argument fits the character limit. The encoded cli and args occupy 1 MiB plus one byte.
tracing_request_file="${HUATUO_BAMAI_TEST_TMPDIR}/oversized-spec.json"
jq -nc '{hostname:"127.0.0.1",cli:"iotracing",args:([range(85) | "界" * 4096] + ["a" * 3811]),execution_timeout_seconds:30}' \
	> "${tracing_request_file}"
tracing_request POST /v1/tracing 400 "@${tracing_request_file}"
jq -e '.error.code=="invalid_request" and (.error.message|contains("encoded job specification is 1048577 bytes (maximum 1048576 bytes)"))' \
	"${TRACING_RESPONSE}" > /dev/null || fatal "missing encoded job specification size or limit"
tracing_request GET /v1/tracing 200
jq -e '.data.items==[]' "${TRACING_RESPONSE}" > /dev/null || fatal "rejected request created a Job"

post_node_operation 400 '{"request_id":"helponl0000000000000","kind":"tracing","scope":"host","execution_timeout_seconds":30,"spec":{"cli":"iotracing","args":["help"]}}'
jq -e '.error.code=="invalid_request"' "${TRACING_RESPONSE}" > /dev/null || fatal "missing node admission error"
tracing_node_status=$(curl -sS "${CURL_TIMEOUT[@]}" -o "${TRACING_RESPONSE}" -w '%{http_code}' \
	-H "Authorization: Bearer ${TRACING_NODE_TOKEN}" "${HUATUO_BAMAI_ADDR}/v1/operations/helponl0000000000000") || fatal "cannot query node operation"
[[ ${tracing_node_status} == 404 ]] && jq -e '.error.code=="operation_not_found"' "${TRACING_RESPONSE}" > /dev/null \
	|| fatal "rejected node operation returned ${tracing_node_status}: $(< "${TRACING_RESPONSE}")"

tracing_operation='{"request_id":"noderetr000000000000","kind":"tracing","scope":"host","execution_timeout_seconds":30,"spec":{"cli":"tracing-fixture","args":["--events","0"]}}'
post_node_operation 202 "${tracing_operation}"
tracing_created_at=$(jq -er '.data.created_at' "${TRACING_RESPONSE}") || fatal "missing node operation creation time"
for change in '.spec.args=["--events","1"]' '.kind="profiling" | .spec={duration_seconds:1,type:"cpu",mode:"oncpu",language:"c"}'; do
	post_node_operation 409 "$(jq -c "${change}" <<< "${tracing_operation}")"
	jq -e '.error.code=="request_id_conflict" and (.error.message | contains("kind") and contains("parameters"))' \
		"${TRACING_RESPONSE}" > /dev/null || fatal "incomplete node conflict error: $(< "${TRACING_RESPONSE}")"
done
post_node_operation 200 "${tracing_operation}"
jq -e --arg created "${tracing_created_at}" '.data | .request_id=="noderetr000000000000" and .kind=="tracing" and .created_at==$created' \
	"${TRACING_RESPONSE}" > /dev/null || fatal "retry did not return the original node operation"

# Only the CLI knows that --duration consumes 3 and leaves help as a positional argument.
tracing_create iotracing '["--duration","3","help"]'
tracing_wait "${tracing_job_id}" failed
jq -e '.data.terminal.reason=="execution_failed"' "${TRACING_STATUS}" > /dev/null || fatal "unexpected CLI failure reason"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 409
jq -e '.error.code=="result_unavailable"' "${TRACING_RESPONSE}" > /dev/null || fatal "failed capture exposed raw data"

# A taskless event stream self-correlates each record. An on-demand stream allocates one task.
for run_type in event tracing; do
	"${TRACING_TOOLS_DIR}/tracing-fixture" --output-format stream --output-path /var/run/huatuo-toolstream.sock \
		--tracer-type "$run_type" --output-sync-mode sync --events 2 --payload-bytes 5 || fatal "standalone $run_type failed"
	query=$(jq -nc --arg kind "$run_type" '{query:{bool:{filter:[{term:{"tracer_type.keyword":$kind}},{term:{"tracer_name.keyword":"tracing-fixture"}},{term:{"tracer_data.padding.keyword":"xxxxx"}}]}}}')
	storage_request "${TRACING_RESPONSE}" -H 'Content-Type: application/json' --data-binary "$query" \
		"${STORAGE_ADDR}/${TRACING_INDEX}/_search" || fatal "cannot read $run_type records"
	jq -e --arg kind "$run_type" '.hits.hits | length==2 and all(.[]; ._id==._source.tracer_id)
  and (map(._id)|unique|length)==2 and
  (if $kind=="event" then all(.[]; ._id==._source.tracer_task_id)
   else (map(._source.tracer_task_id)|unique|length)==1 and all(.[]; (._source.tracer_task_id | type=="string" and length>0) and ._id!=._source.tracer_task_id) end)' \
		"${TRACING_RESPONSE}" > /dev/null || fatal "incorrect record or task identities for $run_type"
done

# A standalone synchronous invocation has no Job, but must confirm its business writes.
"${TRACING_TOOLS_DIR}/tracing-fixture" --output-format stream --output-path /var/run/huatuo-toolstream.sock \
	--tracer-task-id standalonesnc0000000 --output-sync-mode sync --events 3 \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/standalone-sync.out" 2> "${HUATUO_BAMAI_TEST_TMPDIR}/standalone-sync.err" \
	|| fatal "standalone synchronous output failed"
tracing_standalone_query=$(jq -nc '{query:{term:{"tracer_task_id.keyword":"standalonesnc0000000"}},size:10}')
storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/standalone-sync-search.json" \
	-H 'Content-Type: application/json' --data-binary "${tracing_standalone_query}" \
	"${STORAGE_ADDR}/${TRACING_INDEX}/_search" || fatal "cannot read confirmed standalone results"
jq -e '(.hits.hits|length)==3 and all(.hits.hits[]; ._source.tracer_type=="tracing") and ([.hits.hits[]._source.started_timestamp]|unique|length)==1 and (.hits.hits[0]._source.started_timestamp|type)=="string"' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/standalone-sync-search.json" > /dev/null \
	|| fatal "standalone Commit did not confirm all three event writes"
if "${TRACING_TOOLS_DIR}/tracing-fixture" --output-format stream --output-path /var/run/huatuo-toolstream.sock \
	--tracer-task-id standalonerejected00 --output-sync-mode sync --mode invalid-storage \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/standalone-rejected.out" 2> "${HUATUO_BAMAI_TEST_TMPDIR}/standalone-rejected.err"; then
	fatal "standalone synchronous output ignored the ES rejection"
fi
tracing_visible_sequences_are standalonerejected00 '[0,1]' || fatal "failed Commit lost earlier confirmed observations"
tracing_request GET /v1/tracing/standalonesnc0000000 404
tracing_request GET /v1/tracing/standalonesnc0000000/raw 404

# Invalid connection metadata must fail both sample and empty-stream commits.
tracing_metadata_id=0
for tracing_events in 0 1; do
	for tracing_metadata in 'null' '{"tracer_type":"tracing"}' '{"tracer_type":"event","started_unix_nano":1}'; do
		tracing_metadata_id=$((tracing_metadata_id + 1))
		tracing_invalid_id="d00000000000000053${tracing_metadata_id}0"
		if "${TRACING_TOOLS_DIR}/tracing-fixture" --output-format stream --output-path /var/run/huatuo-toolstream.sock \
			--tracer-task-id "${tracing_invalid_id}" --output-sync-mode sync --events "${tracing_events}" \
			--stream-metadata "${tracing_metadata}" \
			> "${HUATUO_BAMAI_TEST_TMPDIR}/invalid-metadata.out" 2> "${HUATUO_BAMAI_TEST_TMPDIR}/invalid-metadata.err"; then
			fatal "invalid metadata was committed with ${tracing_events} samples"
		fi
		rg -Fxq "remote commit failed: failed data frames: ${tracing_events}" "${HUATUO_BAMAI_TEST_TMPDIR}/invalid-metadata.err" \
			|| fatal "missing remote metadata rejection: $(< "${HUATUO_BAMAI_TEST_TMPDIR}/invalid-metadata.err")"
		tracing_visible_sequences_are "${tracing_invalid_id}" '[]' || fatal "invalid metadata persisted a sample"
	done
done

tracing_create tracing-fixture '["--events","3"]'
tracing_completed_id=${tracing_job_id}
tracing_wait "${tracing_job_id}" completed
tracing_request GET "/v1/tracing/${tracing_job_id}" 200
jq -e '.data | has("flamegraph_view_url") | not' "${TRACING_RESPONSE}" > /dev/null \
	|| fatal "tracing Job exposes a flamegraph URL"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=2" 200
jq -e --arg id "${tracing_job_id}" '
 .data.limit==2 and .data.has_more and (.data.items|length)==2
 and all(.data.items[]; .tracer_task_id==$id and .tracer_name=="tracing-fixture" and .tracer_data.value==9007199254740993
   and (has("request_id")|not) and (has("flamegraph_view_url")|not) and (has("profile")|not))
 and ([.data.items[].started_timestamp]|unique|length)==1
 and ([.data.items[].observed_timestamp]|unique|length)==2
 and ([.data.items[].tracer_id]|unique|length)==2
' "${TRACING_RESPONSE}" > /dev/null || fatal "invalid tracing business page"
rg -q '"value":9007199254740993' "${TRACING_RESPONSE}" || fatal "raw result lost integer precision"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=2&offset=2" 200
jq -e '(.data.items|length)==1 and (.data.has_more|not)' "${TRACING_RESPONSE}" > /dev/null || fatal "invalid final tracing page"
tracing_request GET "/v1/tracing/${tracing_job_id}" 403 '' "${TRACING_READER_TOKEN}"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 403 '' "${TRACING_READER_TOKEN}"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 401 '' invalid-token

# Compare the native payload returned by the API with the same CLI's manual output.
tracing_request GET "/v1/tracing/${tracing_completed_id}/raw?limit=3" 200
jq -e --slurpfile manual "${HUATUO_BAMAI_TEST_TMPDIR}/standalone-sync-search.json" '
 def native_values: map(.tracer_data | del(.observed_timestamp)) | sort_by(.sequence);
 def preserved_times: all(.[]; .observed_timestamp == .tracer_data.observed_timestamp);
 .data.items as $api | [$manual[0].hits.hits[]._source] as $cli |
 ($api | preserved_times) and ($cli | preserved_times) and
 (($api | native_values) == ($cli | native_values))
' "${TRACING_RESPONSE}" > /dev/null || fatal "manual and API sync produced different native payloads"

# The completed Job and later CLI runs can share a correlation ID.
for tracing_mode in sync async; do
	"${TRACING_TOOLS_DIR}/tracing-fixture" --output-format stream --output-path /var/run/huatuo-toolstream.sock \
		--tracer-task-id "${tracing_completed_id}" --output-sync-mode "${tracing_mode}" --events 1 --payload-bytes 17 \
		|| fatal "manual ${tracing_mode} output failed for the shared task ID"
done
tracing_shared_results_visible() {
	tracing_request GET "/v1/tracing/${tracing_completed_id}/raw" 200
	jq -e --arg id "${tracing_completed_id}" '
		(.data.items|length)==5 and all(.data.items[]; .tracer_task_id==$id)
		and ([.data.items[].tracer_id]|unique|length)==5
		and ([.data.items[]|select((.tracer_data.padding|length)==17)]|length)==2
	' "${TRACING_RESPONSE}" > /dev/null
}
wait_until 30 0.2 tracing_shared_results_visible || fatal "missing correlated observations: $(< "${TRACING_RESPONSE}")"

for tracing_args in '["--tracer-type","event"]' '["--tracer-type=autotracing"]' '["--output-sync-mode=async"]' '["--output-path=/tmp/forbidden"]' '["--output-format=text"]'; do
	tracing_create tracing-fixture "${tracing_args}"
	tracing_wait "${tracing_job_id}" failed
	tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 409
done

# The last value exceeds the inferred ES signed-long mapping.
tracing_create tracing-fixture '["--mode","invalid-storage","--events","2"]'
tracing_wait "${tracing_job_id}" failed
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 409
tracing_visible_sequences_are "${tracing_job_id}" '[0]' || fatal "expected only the first accepted observation"

tracing_create tracing-fixture '["--mode","fail","--events","1"]'
tracing_wait "${tracing_job_id}" failed
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 409
wait_until 15 0.2 tracing_visible_sequences_are "${tracing_job_id}" '[0]' || fatal "disconnect lost the received observation"

tracing_create tracing-fixture '["--delay","10s"]' 1
tracing_wait "${tracing_job_id}" failed
jq -e '.data.terminal.reason=="execution_timed_out"' "${TRACING_STATUS}" > /dev/null || fatal "node did not enforce the execution deadline"

tracing_create tracing-fixture '["--delay","10s"]'
tracing_wait "${tracing_job_id}" running
tracing_request POST "/v1/tracing/${tracing_job_id}/stop" 200
tracing_wait "${tracing_job_id}" stopped
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 409

# A manual custom tool may append a sample to an existing API task.
tracing_create tracing-fixture '["--events","0"]'
tracing_wait "${tracing_job_id}" completed
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 200
jq -e '.data.items==[] and (.data.has_more|not)' "${TRACING_RESPONSE}" > /dev/null || fatal "expected an empty committed capture"
for tracing_lang in en zh; do
	tracing_metadata=$(rg '^\{"tracer_type":"tracing","started_unix_nano":' "${ROOT_DIR}/docs/reference/tracing-api_${tracing_lang}.md")
	tracing_frame=$(rg '^\{"sequence":1,"observed_timestamp":' "${ROOT_DIR}/docs/reference/tracing-api_${tracing_lang}.md")
	"${TRACING_TOOLS_DIR}/tracing-fixture" --mode stdin --output-sync-mode sync --tracer-task-id "${tracing_job_id}" \
		--output-format stream --output-path /var/run/huatuo-toolstream.sock --stream-metadata "${tracing_metadata}" <<< "${tracing_frame}" || fatal "cannot commit ${tracing_lang} reference frame"
done
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 200
jq -e '(.data.items|length)==2 and all(.data.items[];
	.tracer_data.sequence==1 and .tracer_data.observed_timestamp=="2026-12-21T00:00:01Z"
	and .observed_timestamp=="2026-12-21T00:00:01.000000000Z"
	and .started_timestamp=="2026-12-21T00:00:00.000000000Z")' "${TRACING_RESPONSE}" > /dev/null || fatal "custom CLI example did not round-trip"

# The native iotracing tool emits one snapshot even for a quiet interval.
tracing_create iotracing '["--duration","3"]'
tracing_wait "${tracing_job_id}" completed
tracing_io_id=${tracing_job_id}
tracing_io_count_is() {
	local expected=$1
	tracing_request GET "/v1/tracing/${tracing_io_id}/raw" 200
	jq -e --arg id "${tracing_io_id}" --argjson n "${expected}" '
		(.data.items|length)==$n and all(.data.items[];
			.tracer_task_id==$id and .tracer_name=="iotracing" and (.started_timestamp|type)=="string"
			and (.tracer_data|has("process_file_io_stats") and has("io_schedule_timeout_stacks"))
			and .tracer_data.reason_snapshot==null)
	' "${TRACING_RESPONSE}" > /dev/null
}
tracing_io_count_is 1 || fatal "API iotracing did not persist its native snapshot"
for tracing_mode in sync async; do
	"${TRACING_TOOLS_DIR}/iotracing" --duration 1 \
		--output-format stream --output-path /var/run/huatuo-toolstream.sock --tracer-task-id "${tracing_io_id}" --output-sync-mode "${tracing_mode}" \
		|| fatal "manual iotracing ${tracing_mode} failed"
	if [[ ${tracing_mode} == sync ]]; then
		tracing_io_count_is 2 || fatal "manual synchronous snapshot was not visible after ACK"
	else
		wait_until 30 0.2 tracing_io_count_is 3 || fatal "manual asynchronous snapshot was not stored"
	fi
done

# An exact API list permits the fixture and rejects another node-enabled tool.
huatuo_apiserver_stop
tracing_api_tools='["tracing-fixture"]'
integration_huatuo_apiserver_start write_config_apiserver_tracing
tracing_request POST /v1/tracing 400 \
	'{"hostname":"127.0.0.1","cli":"dropwatch","args":[],"execution_timeout_seconds":30}'
jq -e '.error.code=="invalid_request" and (.error.message|contains("Tracing.Tools"))' "${TRACING_RESPONSE}" > /dev/null \
	|| fatal "API accepted a tool outside its exact list"

for tracing_node_tools in '["tracing-fixture"]' '[]'; do
	tracing_config_body=$(jq -nc --argjson tools "${tracing_node_tools}" '{config:{"Tracing.Tools":$tools}}')
	tracing_config_status=$(curl -sS "${CURL_TIMEOUT[@]}" -X PUT \
		-H "Authorization: Bearer ${TRACING_NODE_TOKEN}" -H 'Content-Type: application/json' \
		--data-binary "${tracing_config_body}" -o "${TRACING_RESPONSE}" -w '%{http_code}' \
		"${HUATUO_BAMAI_ADDR}/v1/config") || fatal "cannot update node Tracing.Tools"
	[[ ${tracing_config_status} == 204 ]] || fatal "updating Tracing.Tools returned ${tracing_config_status}: $(< "${TRACING_RESPONSE}")"
	tracing_create tracing-fixture '[]'
	if [[ ${tracing_node_tools} == '[]' ]]; then
		tracing_wait "${tracing_job_id}" failed
		jq -e '.data.terminal.message|contains("Tracing.Tools")' "${TRACING_STATUS}" > /dev/null \
			|| fatal "node did not report its admission failure"
	else
		tracing_wait "${tracing_job_id}" completed
	fi
done

huatuo_apiserver_stop
tracing_api_tools='[]'
integration_huatuo_apiserver_start write_config_apiserver_tracing
tracing_request POST /v1/tracing 400 \
	'{"hostname":"127.0.0.1","cli":"tracing-fixture","args":[],"execution_timeout_seconds":30}'
jq -e '.error.code=="invalid_request" and (.error.message|contains("Tracing.Tools"))' \
	"${TRACING_RESPONSE}" > /dev/null || fatal "empty API list allowed a new Job"
tracing_request GET "/v1/tracing/${tracing_completed_id}" 200
tracing_request GET "/v1/tracing/${tracing_completed_id}/raw" 200
jq -e --arg id "${tracing_completed_id}" '(.data.items | length)==5 and all(.data.items[]; .tracer_task_id==$id)' \
	"${TRACING_RESPONSE}" > /dev/null || fatal "old Job results unavailable after changing admission"

log_info 'Tracing API, toolstream, business storage, lifecycle, and admission checks passed'
