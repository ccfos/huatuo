#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Replay a window through toolstream and verify its original contents and raw page.

set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver.sh"

main() {
	local task index first="d0000000000000005110" second="d0000000000000005120" other="d0000000000000005130"
	local window changed before stored retained marker
	start_test_storage
	start_node
	start_server
	create "$PROFILE_INTERVAL"
	task=$JOB_ID
	wait_job "$task" completed
	index=$(storage_test_index huatuo_continuous_profiling_test)

	window=$(jq -nc --arg id "$first" '{tracer_id:$id,started_unix_nano:1700000000000000000,
		profile_name:"process_cpu",sample_types:[{type:"cpu",unit:"nanoseconds"}],
		aggregated:{time_nanos:1700000001000000000,
		frames:[{name:"duplicate_window_fixture"}],stacks:[[0]],samples:[{user_stack:1,value:[7]}]}}')
	"$PROBE" submit-window "$task" <<< "$window" || fatal "first window was rejected"
	jq -c --arg id "$second" '.tracer_id=$id' <<< "$window" | "$PROBE" submit-window "$task" || fatal "second window was rejected"
	request GET "/v1/profiling/$task/raw?limit=2" 200
	before=$RESPONSE
	jq -e --arg first "$first" --arg second "$second" '.data.items | (map(.tracer_id)|sort)==[$first,$second]' "$before" > /dev/null \
		|| fatal "fixture windows did not occupy the first raw page"
	stored="$HUATUO_BAMAI_TEST_TMPDIR/first-window.json"
	storage_request "$stored" "$STORAGE_ADDR/$index/_doc/$first" || fatal "cannot read the first stored window"

	changed=$(jq -c '.aggregated.samples[0].value[0]=19' <<< "$window")
	"$PROBE" submit-window "$task" <<< "$window" || fatal "identical replay blocked publication"
	"$PROBE" submit-window "$task" <<< "$changed" || fatal "changed replay blocked publication"
	"$PROBE" submit-window "$other" <<< "$changed" || fatal "cross-task duplicate blocked publication"
	marker="$HUATUO_BAMAI_TEST_TMPDIR/duplicate-task-publication.json"
	storage_request "$marker" "$STORAGE_ADDR/$index/_doc/profiling-publication:$other" || fatal "missing duplicate-only task publication"
	jq -e --arg task "$other" '._source.tracer_task_id == $task' "$marker" > /dev/null || fatal "duplicate-only task published the wrong ID"
	request GET "/v1/profiling/$task/raw?limit=2" 200
	jq -e --slurpfile before "$before" '.data == $before[0].data' "$RESPONSE" > /dev/null || fatal "duplicate changed the raw page"
	retained="$HUATUO_BAMAI_TEST_TMPDIR/retained-window.json"
	storage_request "$retained" "$STORAGE_ADDR/$index/_doc/$first" || fatal "cannot read the retained window"
	jq -e --slurpfile first "$stored" '._source == $first[0]._source and ._version == $first[0]._version' "$retained" > /dev/null \
		|| fatal "duplicate modified the first stored window"
	grep -Fq 'profiling window skipped: tracer_id already exists' "$HUATUO_BAMAI_TEST_TMPDIR/huatuo.log" \
		|| fatal "duplicate window warning missing from the node log"
}

main
