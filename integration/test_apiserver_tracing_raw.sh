#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Verify concurrent ownership and raw pagination through the API and Elasticsearch.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver_tracing.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"
require_commands python3

tracing_assert_raw_page_bytes() {
	local -a CURL_TIMEOUT=(--connect-timeout 2 --max-time 60)
	# A scroll may read more than 64 MiB while the requested page fits.
	tracing_create tracing-fixture '["--events","18","--payload-bytes","4194304"]' 90
	wait_until 90 0.2 tracing_status_is "${tracing_job_id}" completed || fatal "large tracing result did not complete"
	tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=16" 413
	jq -e '.error.code=="result_too_large" and (has("data")|not)' "${TRACING_RESPONSE}" > /dev/null \
		|| fatal "oversized raw page did not return a complete error response"
	tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=15" 200
	jq -e '.data.has_more and (.data.items|length)==15' "${TRACING_RESPONSE}" > /dev/null \
		|| fatal "lookahead document consumed the raw page budget"
	tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=1&offset=17" 200
	jq -e '(.data.items|length)==1 and (.data.items[0].tracer_data.padding|length)==4194304 and (.data.has_more|not)' \
		"${TRACING_RESPONSE}" > /dev/null || fatal "skipped documents consumed the raw page budget"
}

start_tracing_stack

# Overlap two processes on one node and verify their result counts and identities.
tracing_create tracing-fixture '["--events","2","--delay","5s"]'
tracing_first_id=${tracing_job_id}
tracing_wait "${tracing_first_id}" running
tracing_create tracing-fixture '["--events","5"]'
tracing_second_id=${tracing_job_id}
for tracing_id in "${tracing_first_id}" "${tracing_second_id}"; do
	tracing_expected=2
	if [[ ${tracing_id} == "${tracing_second_id}" ]]; then tracing_expected=5; fi
	tracing_wait "${tracing_id}" completed
	tracing_request GET "/v1/tracing/${tracing_id}/raw" 200
	jq -e --arg id "${tracing_id}" --argjson count "${tracing_expected}" \
		'(.data.items | length)==$count and all(.data.items[]; .tracer_task_id==$id)' "${TRACING_RESPONSE}" > /dev/null \
		|| fatal "concurrent tasks mixed their results"
done

tracing_create tracing-fixture '["--events","0"]'
tracing_wait "${tracing_job_id}" completed
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 200
jq -e '.data.items==[] and .data.limit==20' "${TRACING_RESPONSE}" > /dev/null || fatal "zero events are not an empty page"

mark_test_job_unknown "${tracing_job_id}"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 200
jq -e '.data.items == [] and (.data.has_more|not)' "${TRACING_RESPONSE}" > /dev/null || fatal "unknown job lost its empty page"
tracing_request GET "/v1/profiling/${tracing_job_id}/raw" 404

tracing_count_query=$(jq -nc --arg id "${tracing_job_id}" '{query:{term:{"tracer_task_id.keyword":$id}}}')
storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/empty-task-count.json" \
	-H 'Content-Type: application/json' --data-binary "${tracing_count_query}" \
	"${STORAGE_ADDR}/${TRACING_INDEX}/_count" || fatal "cannot inspect zero-event storage"
jq -e '.count==0' "${HUATUO_BAMAI_TEST_TMPDIR}/empty-task-count.json" > /dev/null \
	|| fatal "CLI invocation created an extra ES document"

# Only on-demand tracing documents count towards the Job’s pages.
tracing_profile=$(jq -nc --arg id "${tracing_job_id}" '{tracer_task_id:$id,tracer_id:"miedindo000000000000",tracer_type:"profiling",
    tracer_name:"profiler",uploaded_timestamp:"2026-01-01T00:00:00Z",started_timestamp:"2026-01-01T00:00:00Z",observed_timestamp:"2026-01-01T00:00:00Z",
    profile_data:{profile_type:"process_cpu:cpu:nanoseconds:cpu:nanoseconds",profile:{}}}')
storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/mixed-profile.json" -X PUT -H 'Content-Type: application/json' \
	--data-binary "${tracing_profile}" "${STORAGE_ADDR}/${TRACING_INDEX}/_doc/miedindo000000000000?refresh=true" || fatal "cannot seed profiling window"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=1" 200
jq -e '.data.items==[] and (.data.has_more|not)' "${TRACING_RESPONSE}" > /dev/null || fatal "profiling window counted as a tracing sample"
for tracing_class in tracing event autotracing tracing; do
	tracing_task_args=()
	if [[ $tracing_class != event ]]; then tracing_task_args=(--tracer-task-id "${tracing_job_id}"); fi
	"${TRACING_TOOLS_DIR}/tracing-fixture" --output-format stream --output-path /var/run/huatuo-toolstream.sock "${tracing_task_args[@]}" \
		--tracer-type "${tracing_class}" --output-sync-mode sync --events 1 || fatal "cannot store ${tracing_class} fixture"
done
tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=1" 200
jq -e '(.data.items|length)==1 and .data.has_more' "${TRACING_RESPONSE}" > /dev/null || fatal "invalid first mixed-index page"
tracing_first_event=$(jq -er '.data.items[0].tracer_id' "${TRACING_RESPONSE}")
tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=1&offset=1" 200
jq -e --arg first "${tracing_first_event}" '(.data.items|length)==1 and (.data.has_more|not) and .data.items[0].tracer_id!=$first' \
	"${TRACING_RESPONSE}" > /dev/null || fatal "invalid last mixed-index page"

# A damaged observation fails its own page even when it was the previous page's probe.
tracing_broken=$(jq -nc --arg id "${tracing_job_id}" '{tracer_task_id:$id,tracer_id:"damaged0000000000000",tracer_type:"tracing",
    tracer_name:"fixture",uploaded_timestamp:"2000-01-01T00:00:00Z",observed_timestamp:"2000-01-01T00:00:00Z",
    started_timestamp:"2000-01-01T00:00:00Z"}')
storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/damaged-trace.json" -X PUT -H 'Content-Type: application/json' \
	--data-binary "${tracing_broken}" "${STORAGE_ADDR}/${TRACING_INDEX}/_doc/damaged0000000000000?refresh=true" || fatal "cannot seed damaged observation"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=2" 200
jq -e '.data.has_more and (.data.items | length)==2' "${TRACING_RESPONSE}" > /dev/null || fatal "damaged probe affected tracing page"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw?limit=1&offset=2" 503

jq -e '.error.code == "service_unavailable" and (.error.message | contains("tracer_data") | not)' \
	"${TRACING_RESPONSE}" > /dev/null || fatal "raw query exposed the storage error"
awk -v id="${tracing_job_id}" 'index($0,id) && /tracing raw query failed/ && /missing tracer_data/ {seen++}
	END {exit seen != 1}' "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log" || fatal "expected one storage diagnostic for ${tracing_job_id}"

tracing_assert_raw_page_bytes
