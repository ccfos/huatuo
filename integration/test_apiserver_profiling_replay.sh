#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Replay a window through toolstream and verify its original contents and raw page.

set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"
require_commands python3
readonly HIT_PROFILE_TYPE=process_cpu:cpu:nanoseconds:cpu:nanoseconds

# Older jq versions emit nanosecond timestamps in scientific notation,
# which the probe cannot decode into int64 fields.
replay_window() {
	cat << EOF
{"tracer_id":"$1","started_unix_nano":1700000000000000000,
 "profile_name":"process_${3:-cpu}","sample_types":[{"type":"${3:-cpu}","unit":"nanoseconds"}],
 "aggregated":{"time_nanos":1700000001000000000,"frames":[{"name":"duplicate_window_fixture"}],
 "stacks":[[0]],"samples":[{"user_stack":1,"value":[$2]}]}}
EOF
}

assert_hit_weight() {
	local actual
	actual=$(jq -er '.flamegraph.total' "$1") || return 1
	assert_eq "$actual" "$2" "selected hit weight"
}

query_and_verify_flamegraph() {
	local selector=$1 start=$2 end=$3 expected_weight=$4 expected_status=${5:-200} scope=${6:-host}
	local body result="$HUATUO_BAMAI_TEST_TMPDIR/hit-flamegraph.json"
	body=$(jq -nc --arg type "$HIT_PROFILE_TYPE" --arg s "{scope=\"$scope\",$selector}" \
		--arg start "17000000000$start" --arg end_ms "17000000000$end" \
		'{profileTypeID:$type,labelSelector:$s,start:$start,end:$end_ms}')
	assert_profile_query "$APISERVER_ADDR" "$API_TOKEN" SelectMergeStacktraces "$body" "$result" "$expected_status"
	if [[ $expected_status == 200 ]]; then
		assert_hit_weight "$result" "$expected_weight" || fatal "wrong weight for $body"
	fi
}

# Submit out-of-order hits through the Agent so SaveSync derives both bounds.
replay_and_verify_hit_selection() {
	local task=d0000000000000005140 first=d0000000000000005150 second=d0000000000000005160
	local id ms selector body name
	local result="$HUATUO_BAMAI_TEST_TMPDIR/hit-selection.json"
	for id in "$first" "$second"; do
		ms=1700000000020
		if [[ $id == "$second" ]]; then ms=1700000000030; fi
		"$PROBE" submit-window "$task" << EOF
{"tracer_id":"$id","started_unix_nano":1700000000000000000,"profile_name":"process_cpu",
 "sample_types":[{"type":"cpu","unit":"nanoseconds"}],
 "aggregated":{"time_nanos":1700000001000000000,"frames":[{"name":"hit"}],"stacks":[[0]],
 "label_sets":[[{"name":"__ts_ms","kind":2,"number_value":$ms},{"name":"pid","kind":1,"string_value":"123"}],
  [{"name":"__ts_ms","kind":2,"number_value":1700000000010},{"name":"pid","kind":1,"string_value":"456"}]],
 "samples":[{"user_stack":1,"label_set":1,"value":[7]},{"user_stack":1,"label_set":2,"value":[11]}]}}
EOF
	done

	local by_task="tracer_task_id=\"$task\"" by_window="tracer_id=\"$first\""
	for selector in "$by_task" "$by_window" "$by_task,$by_window"; do
		for ms in 1700000000020 1700000000015 1700000000040; do
			for name in hostname pid; do
				body=$(jq -nc --arg name "$name" --arg m "{scope=\"host\",__profile_type__=\"$HIT_PROFILE_TYPE\",$selector}" --arg t "$ms" \
					'{name:$name,matchers:[$m],start:$t,end:$t}')
				assert_profile_query "$APISERVER_ADDR" "$API_TOKEN" LabelValues "$body" "$result"
				if [[ $ms == 1700000000020 ]]; then
					jq -e --arg name "$name" 'if $name=="pid" then .names==["123"] else (.names|length)==1 end' "$result" > /dev/null || fatal "missing $name at hit"
				else
					jq -e '.names==[]' "$result" > /dev/null || fatal "unexpected $name in gap"
				fi
			done
		done
	done

	query_and_verify_flamegraph "$by_task" 10 20 22
	query_and_verify_flamegraph "$by_task" 20 30 7
	for selector in "$by_task" "$by_window" "$by_task,$by_window"; do
		query_and_verify_flamegraph "$selector" 15 16 0
		query_and_verify_flamegraph "$selector" 40 41 0
	done
	query_and_verify_flamegraph 'tracer_task_id="d0000000000000005170"' 40 41 0 404
	query_and_verify_flamegraph 'tracer_id="d0000000000000005170"' 40 41 0 404
	query_and_verify_flamegraph "$by_task,tracer_id=\"d0000000000000005170\"" 40 41 0 404
	query_and_verify_flamegraph "$by_task,hostname=\"wrong-host\"" 40 41 0 404
	query_and_verify_flamegraph "$by_task,region=\"wrong-region\"" 10 20 0 404
	query_and_verify_flamegraph "$by_task" 40 41 0 404 container
	replay_window d0000000000000005180 7 offcpu | "$PROBE" submit-window d0000000000000005190
	query_and_verify_flamegraph 'tracer_task_id="d0000000000000005190"' 40 41 0 404
	"$PROBE" commit-empty d0000000000000005200
	query_and_verify_flamegraph 'tracer_task_id="d0000000000000005200"' 40 41 0
}

main() {
	local task index first="d0000000000000005110" second="d0000000000000005120" other="d0000000000000005130"
	local window changed before stored retained marker
	start_test_storage
	start_node
	start_server
	replay_and_verify_hit_selection
	create "$PROFILE_INTERVAL"
	task=$JOB_ID
	wait_job "$task" completed
	index=$(storage_test_index huatuo_continuous_profiling_test)

	window=$(replay_window "$first" 7)
	"$PROBE" submit-window "$task" <<< "$window" || fatal "first window was rejected"
	replay_window "$second" 7 | "$PROBE" submit-window "$task" || fatal "second window was rejected"
	request GET "/v1/profiling/$task/raw?limit=2" 200
	before=$RESPONSE
	jq -e --arg first "$first" --arg second "$second" '.data.items | (map(.tracer_id)|sort)==[$first,$second]' "$before" > /dev/null \
		|| fatal "fixture windows did not occupy the first raw page"
	stored="$HUATUO_BAMAI_TEST_TMPDIR/first-window.json"
	storage_request "$stored" "$STORAGE_ADDR/$index/_doc/$first" || fatal "cannot read the first stored window"

	changed=$(replay_window "$first" 19)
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
