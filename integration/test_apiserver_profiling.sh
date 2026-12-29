#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Verify task limits, failure responses and sample-label queries through live services.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"
require_commands python3

assert_sample_label_filters() {
	local job_id=$1 profile_type=process_cpu:cpu:nanoseconds:cpu:nanoseconds
	local selector request_json pid total filtered_total expression
	local result="${HUATUO_BAMAI_TEST_TMPDIR}/sample-labels.json"
	selector=$(jq -nr --arg id "$job_id" --arg type "$profile_type" --arg comm "$(< "/proc/$TARGET_PID/comm")" '
		"{scope=\"host\",tracer_task_id=" + ($id|tojson) + ",__profile_type__=" + ($type|tojson) + ",comm=" + ($comm|tojson) + "}"')
	request_json=$(jq -nc --arg selector "$selector" '{matchers:[$selector],end:"4102444800000"}')
	assert_profile_query "$APISERVER_ADDR" "$API_TOKEN" LabelNames "$request_json" "$result"
	for expression in pid comm cpu; do
		assert_eq "$(jq --arg name "$expression" '.names | index($name) != null' "$result")" \
			true "sample label $expression" || fatal "sample label $expression is missing"
	done
	request_json=$(jq -nc --arg selector "$selector" '{name:"pid",matchers:[$selector],end:"4102444800000"}')
	assert_profile_query "$APISERVER_ADDR" "$API_TOKEN" LabelValues "$request_json" "$result"
	pid=$(jq -er '.names[0] // empty' "$result") || fatal "PID label missing for the sampling fixture"
	total=$(jq -er '.flamegraph.total' "${HUATUO_BAMAI_TEST_TMPDIR}/flamegraph-${job_id}.json")
	for expression in "pid=\"${pid}\"" 'future_label="unrecorded"'; do
		request_json=$(jq -nc --arg type "$profile_type" --arg id "$job_id" --arg filter "$expression" '
			{profileTypeID:$type,labelSelector:("{scope=\"host\",tracer_task_id="+($id|tojson)+","+$filter+"}"),end:"4102444800000"}')
		assert_profile_query "$APISERVER_ADDR" "$API_TOKEN" SelectMergeStacktraces "$request_json" "$result"
		filtered_total=$(jq -er '.flamegraph.total' "$result")
		assert_eq "$(jq -n --argjson total "$total" --argjson filtered "$filtered_total" \
			'$filtered >= 0 and $filtered <= $total')" true "filtered sample weight" \
			|| fatal "filtered weight exceeds the unfiltered weight"
		if [[ $expression == future_label=* ]]; then
			assert_eq "$filtered_total" 0 "unknown sample label" || fatal "unknown label matched samples"
		else
			assert_eq "$(jq --argjson total "$filtered_total" -n '$total > 0')" true "selected PID sample weight" || fatal "selected PID has no samples"
		fi
	done
}

assert_raw_profile_page_bytes() {
	local completed=$1 index=$2
	local -a CURL_TIMEOUT=(--connect-timeout 2 --max-time 60)
	local i large_profile="${HUATUO_BAMAI_TEST_TMPDIR}/large-window.json" merge_request
	for i in 1 2 3; do
		local window_id="d00000000000000050${i}0"
		jq -c --arg task "$completed" --arg window "$window_id" '.[0] | .tracer_task_id=$task | .tracer_id=$window
		    | .uploaded_timestamp="2099-02-01T00:00:00Z" | .started_timestamp=.uploaded_timestamp
		    | .observed_timestamp=.uploaded_timestamp | .profile_data.profile.string_table += [" " * (22*1024*1024)]' \
			"$ROOT_DIR/integration/testdata/test_apiserver_profile_samples.json" > "$large_profile"
		storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/seed-window-$i.json" -X PUT -H 'Content-Type: application/json' \
			--data-binary "@$large_profile" "${STORAGE_ADDR}/${index}/_doc/$window_id?refresh=true" || fatal "cannot seed large profiling window $i"
	done
	request GET "/v1/profiling/$completed/raw?limit=3" 413
	assert_error_code result_too_large
	request GET "/v1/profiling/$completed/raw?limit=2" 200
	jq -e '.data.has_more and (.data.items|length)==2' "$RESPONSE" > /dev/null || fatal "lookahead consumed the raw profile page budget"
	request GET "/v1/profiling/$completed/raw?limit=1&offset=3" 200
	jq -e '.data.items[0].tracer_id=="independentindo00000"' "$RESPONSE" > /dev/null || fatal "skipped windows consumed the raw profile page budget"
	merge_request=$(jq -nc --arg task "$completed" '{profileTypeID:"process_cpu:cpu:nanoseconds:cpu:nanoseconds",
        labelSelector:("{scope=\"host\",tracer_task_id="+($task|tojson)+"}"),
        start:(("2099-02-01T00:00:00Z"|fromdateiso8601)*1000|tostring),end:(("2099-02-02T00:00:00Z"|fromdateiso8601)*1000|tostring)}')
	assert_profile_query "$APISERVER_ADDR" "$API_TOKEN" SelectMergeStacktraces "$merge_request" "$HUATUO_BAMAI_TEST_TMPDIR/large-merge.json"
	jq -e '.flamegraph.total=="21"' "$HUATUO_BAMAI_TEST_TMPDIR/large-merge.json" > /dev/null || fatal "merge did not include all three large windows"
	# Later lifecycle checks read this task under the normal request timeout.
	for i in 1 2 3; do
		storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/remove-window-$i.json" -X DELETE \
			"${STORAGE_ADDR}/${index}/_doc/d00000000000000050${i}0?refresh=true" || fatal "cannot remove large profiling window $i"
	done
}

check_oncpu_result() {
	local job_id=$1 profile_type=process_cpu:cpu:nanoseconds:cpu:nanoseconds
	wait_job "$job_id" completed
	profiling_results_fetch "$job_id" "$HUATUO_BAMAI_TEST_TMPDIR" "$profile_type" \
		|| fatal "failed to fetch profiling results"
	jq -e .data "$HUATUO_BAMAI_TEST_TMPDIR/raw-$job_id.json" | assert_profile_windows - 2 "$profile_type" \
		|| fatal "invalid profiling windows; inspect $HUATUO_BAMAI_TEST_TMPDIR/raw-$job_id.json"
	assert_profile_flamegraph "$HUATUO_BAMAI_TEST_TMPDIR/flamegraph-$job_id.json" \
		|| fatal "profiling flamegraph validation failed"
}

functional_cases() {
	local quota first
	for quota in host global; do
		CURRENT_CASE="apiserver-${quota}-quota"
		huatuo_apiserver_stop
		MAX_HOST=3
		MAX_TOTAL=500
		if [[ $quota == host ]]; then MAX_HOST=1; else MAX_TOTAL=1; fi
		start_server
		create 60
		first=$JOB_ID
		request POST /v1/profiling 429 '{"hostname":"127.0.0.1","duration_seconds":12,"scope":"host","type":"cpu","language":"c","mode":"oncpu"}'
		assert_error_code quota_exceeded
		stop_job "$first"
		pass
	done
	huatuo_apiserver_stop
	MAX_HOST=3
	MAX_TOTAL=500
	start_server

	CURRENT_CASE=node-capacity
	huatuo_bamai_stop
	NODE_CAPACITY=1
	start_node
	create 60
	first=$JOB_ID
	wait_job "$first" running
	create 12
	wait_job "$JOB_ID" failed
	assert_terminal_reason "$JOB_ID" execution_capacity_exceeded
	stop_job "$first"
	pass

	CURRENT_CASE=invalid-requests
	# Pagination validation needs a completed task after lifecycle cases moved to e2e.
	create "${CONTINUOUS_PROFILING_MULTI_WINDOW_SECONDS}"
	local completed=$JOB_ID
	check_oncpu_result "$completed"
	CURRENT_CASE=sample-label-filters
	assert_sample_label_filters "$completed"
	pass
	CURRENT_CASE=profiling-task-type-isolation
	local index window sibling
	index=$(storage_test_index huatuo_continuous_profiling_test)
	window=$(jq -c --arg id "$completed" '.[0] | .tracer_task_id=$id | .tracer_id="independentindo00000" |
	    .uploaded_timestamp="2099-01-01T00:00:00Z" | .started_timestamp=.uploaded_timestamp |
	    .observed_timestamp=.uploaded_timestamp' "$ROOT_DIR/integration/testdata/test_apiserver_profile_samples.json")
	for sibling in "$window" "$(jq -c --arg id "$completed" '.tracer_id=$id | .tracer_type="tracing" | del(.profile_data)' <<< "$window")"; do
		storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/mixed-window.json" -X PUT -H 'Content-Type: application/json' \
			--data-binary "$sibling" "${STORAGE_ADDR}/${index}/_doc/$(jq -r .tracer_id <<< "$sibling")?refresh=true" || fatal "cannot seed shared index"
	done
	request GET "/v1/profiling/$completed/raw?limit=1" 200
	jq -e --arg id "$completed" '.data.has_more and .data.items[0].tracer_task_id==$id and .data.items[0].tracer_id=="independentindo00000"' \
		"$RESPONSE" > /dev/null || fatal "profiling did not select its window by task ID and type"
	pass
	CURRENT_CASE=invalid-requests
	local extra body
	for extra in '{"duration_seconds":0}' '{"duration_seconds":-1}' '{"duration_seconds":9223372036854775807}' \
		'{"language":"python","type":"memory","mode":"object_alloc"}' '{"mode":"object_alloc"}' \
		'{"target_cpu_list":"1"}' '{"host_cpu_list":"3-1"}' '{"host_cpu_list":"1,,2"}' '{"host_cpu_list":"-1"}' '{"scope":"container"}' '{"hostname":""}' '{"type":"memory","mode":"virtual_alloc"}' '{"language":"java"}'; do
		body=$(jq -nc --argjson extra "$extra" '{hostname:"127.0.0.1",duration_seconds:12,scope:"host",type:"cpu",language:"c",mode:"oncpu"}+$extra')
		request POST /v1/profiling 400 "$body"
		assert_error_code invalid_request
	done
	request POST /v1/profiling 400 '{'
	request GET '/v1/profiling?limit=0' 400
	request GET "/v1/profiling/$completed/raw?limit=0" 400
	request GET /v1/profiling/doesnoteist000000000 404
	create 43200
	wait_job "$JOB_ID" running
	stop_job "$JOB_ID"
	pass

	CURRENT_CASE=cpu-list-range
	local cpu_list
	cpu_list=$(cat /sys/devices/system/cpu/online)
	create "${CONTINUOUS_PROFILING_MULTI_WINDOW_SECONDS}" \
		"$(jq -nc --arg cpus "${cpu_list}" '{host_cpu_list:$cpus}')"
	local cpu_job=$JOB_ID
	check_oncpu_result "$cpu_job"
	request GET "/v1/profiling/${cpu_job}" 200
	jq -e --arg cpus "${cpu_list}" '.data.host_cpu_list == $cpus' "$RESPONSE" > /dev/null || fatal "CPU range was not preserved"
	pass

	CURRENT_CASE=unsupported-cpu-targets
	local spec
	for spec in \
		'{"type":"cpu","language":"java","mode":"oncpu"}' \
		'{"type":"cpu","language":"python","mode":"oncpu"}' \
		'{"type":"memory","language":"c","mode":"virtual_alloc"}'; do
		create 12 "$(jq -nc --argjson spec "$spec" '$spec + {scope:"container",container_id:("a" * 64),host_cpu_list:"1"}')"
		wait_job "$JOB_ID" failed
		assert_terminal_reason "$JOB_ID" execution_start_failed
		jq -e '.data.terminal.message | contains("CPU targeting is not supported")' \
			"${HUATUO_BAMAI_TEST_TMPDIR}/status-${JOB_ID}.json" > /dev/null || fatal "unsupported CPU target was ignored"
	done
	pass

	CURRENT_CASE=missing-container
	create 12 '{"scope":"container","container_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}'
	wait_job "$JOB_ID" failed
	assert_terminal_reason "$JOB_ID" execution_start_failed
	pass
	CURRENT_CASE=unreachable-host
	# No server is bound here; avoids DNS and external network dependencies.
	create 12 '{"hostname":"127.0.0.2"}'
	wait_job "$JOB_ID" failed
	assert_terminal_reason "$JOB_ID" node_unavailable
	pass
	CURRENT_CASE=node-offline-before-create
	huatuo_bamai_stop
	create
	wait_job "$JOB_ID" failed
	assert_terminal_reason "$JOB_ID" node_unavailable
	start_node
	pass

	CURRENT_CASE=node-request-timeout
	create 12
	wait_job "$JOB_ID" running
	(
		node_pid=$(< "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid")
		trap 'kill -CONT "$node_pid"' EXIT
		# Keep the listener open so the HTTP request expires while the Job supervisor is live.
		kill -STOP "$node_pid"
		wait_job "$JOB_ID" failed
		assert_terminal_reason "$JOB_ID" node_unavailable
	)
	pass

	# Other profiling cases query this index and should see only their own windows.
	CURRENT_CASE=raw-page-bytes
	assert_raw_profile_page_bytes "$completed" "$index"
	pass

	CURRENT_CASE=unknown-profiling
	mark_test_job_unknown "$completed"
	request GET "/v1/profiling/$completed/raw?limit=1" 200
	request GET "/v1/tracing/$completed/raw" 404
	pass

	CURRENT_CASE=task-and-window-selectors
	# Later windows with this task ID share the existing publication marker.
	local fixtures="$HUATUO_BAMAI_TEST_TMPDIR/window-selectors.ndjson" selector response="$HUATUO_BAMAI_TEST_TMPDIR/window-selectors.json"
	jq -c --arg task "$completed" '.[0] as $window |
	    (1,2,3) as $i | ("d00000000000000052"+($i|tostring)+"0") as $id | {index:{_id:$id}}, ($window |
	    .uploaded_timestamp="2099-12-01T00:00:00Z" | .observed_timestamp=.uploaded_timestamp |
	    .started_timestamp=.uploaded_timestamp | .tracer_task_id=(if $i==3 then "othertask00000000000" else $task end) |
	    .tracer_id=$id)' \
		"$ROOT_DIR/integration/testdata/test_apiserver_profile_samples.json" > "$fixtures"
	storage_request "$response" -X POST -H 'Content-Type: application/x-ndjson' --data-binary "@$fixtures" \
		"$STORAGE_ADDR/$index/_bulk?refresh=true" || fatal "cannot seed independent windows"
	jq -e '.errors==false' "$response" > /dev/null || fatal "window fixture was rejected"
	request GET "/v1/profiling/$completed/raw?limit=2" 200
	jq -e --arg task "$completed" '.data.items | map(.tracer_id)==["d0000000000000005210","d0000000000000005220"]
        and all(.[]; .tracer_task_id==$task and (has("request_id")|not))' "$RESPONSE" > /dev/null || fatal "wrong raw window identity or order"
	for selector in "tracer_task_id=\"$completed\"" 'tracer_id="d0000000000000005210"'; do
		body=$(jq -nc --arg selector "$selector" '{profileTypeID:"process_cpu:cpu:nanoseconds:cpu:nanoseconds",
		    labelSelector:("{scope=\"host\","+ $selector +"}"), start:"4097088000000",end:"4102444800000"}')
		assert_profile_query "$APISERVER_ADDR" "$API_TOKEN" SelectMergeStacktraces "$body" "$response"
		local weight=14
		if [[ $selector == tracer_id=* ]]; then weight=7; fi
		jq -e --arg weight "$weight" '.flamegraph.total==$weight' "$response" > /dev/null || fatal "wrong sample total for $selector"
	done
	pass

	CURRENT_CASE=damaged-profile-lookahead
	window=$(jq -nc --arg task "$completed" '{tracer_task_id:$task,tracer_type:"profiling",tracer_id:"damaged0000000000000",
	    uploaded_timestamp:"2099-11-01T00:00:00Z"}')
	storage_request "$response" -X PUT -H 'Content-Type: application/json' --data-binary "$window" \
		"$STORAGE_ADDR/$index/_doc/damaged0000000000000?refresh=true" || fatal "cannot seed damaged window"
	request GET "/v1/profiling/$completed/raw?limit=2" 200
	jq -e '.data.has_more and (.data.items|length)==2' "$RESPONSE" > /dev/null || fatal "damaged probe affected profile page"
	request GET "/v1/profiling/$completed/raw?limit=1&offset=2" 503
	pass

	CURRENT_CASE=unknown-without-publication
	storage_request "$response" -X DELETE "$STORAGE_ADDR/$index/_doc/profiling-publication:$completed?refresh=true" \
		|| fatal "cannot remove test task publication"
	request GET "/v1/profiling/$completed/raw" 404
	assert_error_code result_not_found
	pass
}

CURRENT_CASE=stack-startup
start_test_storage
start_node
start_server
continuous_profiling_start_native_cpu_fixture TARGET_PID "${ROOT_DIR}/integration/testdata/test_profiling_workload.c"
functional_cases
assert_no_runtime_panics || fatal "service runtime log validation failed"
cat "$SUMMARY"
