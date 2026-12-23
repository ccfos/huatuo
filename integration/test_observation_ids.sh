#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Check task and record IDs at the Node, toolstream and storage boundaries.

set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver_tracing.sh"

readonly OBSERVATION_PROBE="${ROOT_DIR}/_output/tests/profiling-probe"

task_documents_are_visible() {
	local task=$1 query=$2
	storage_request "$TRACING_RESPONSE" -H 'Content-Type: application/json' --data-binary "$query" \
		"${STORAGE_ADDR}/${TRACING_INDEX}/_search" || return 1
	jq -e --arg id "$task" '([.hits.hits[]._source | select(.tracer_task_id==$id) | .tracer_type // empty] | sort)==["profiling","tracing"]' \
		"$TRACING_RESPONSE" > /dev/null
}

reject_profile_commit() {
	if "$OBSERVATION_PROBE" "$@" > "$TRACING_RESPONSE" 2>&1; then
		fatal "profiling accepted $1 for task $2 with an invalid identity"
	fi
	grep -Fq 'remote commit failed' "$TRACING_RESPONSE" || fatal "missing profiling commit rejection: $(< "$TRACING_RESPONSE")"
}

main() {
	local task window empty_task rejected_task node_body profile_window query id published
	start_tracing_stack

	task=d0000000000000000010
	window=d0000000000000000020
	empty_task=d0000000000000000030
	rejected_task=d0000000000000000040
	node_body='{"kind":"tracing","scope":"host","execution_timeout_seconds":30,"spec":{"cli":"tracing-fixture","args":["--events","1"]}}'
	post_node_operation 202 "$(jq -c --arg id "$task" '.request_id=$id' <<< "$node_body")"

	profile_window=$(jq -nc --arg id "$window" '{"tracer_id":$id,"started_unix_nano":1700000000000000000,"profile_type":"process_cpu:cpu:nanoseconds:cpu:nanoseconds","aggregated":{"time_nanos":1700000001000000000,"frames":[{"name":"main"}],"stacks":[[0]],"samples":[{"user_stack":1,"value":[1]}]}}')
	"$OBSERVATION_PROBE" submit-window "$task" <<< "$profile_window" || fatal "profiling rejected a valid task XID"
	query=$(jq -nc --arg id "$task" '{query:{term:{"tracer_task_id.keyword":$id}}}')
	wait_until 20 0.2 task_documents_are_visible "$task" "$query" || fatal "exact task lookup did not return both observations: $(< "$TRACING_RESPONSE")"

	# Invalid inputs must fail before either a window or a publication is stored.
	for id in 'nightly#12' 'nightly#13' All 00000000000000000000 d0000000000000000011; do
		post_node_operation 400 "$(jq -c --arg id "$id" '.request_id=$id' <<< "$node_body")"
		jq -e '.error.code=="invalid_request"' "$TRACING_RESPONSE" > /dev/null || fatal "unexpected Node rejection: $(< "$TRACING_RESPONSE")"
		if "${TRACING_TOOLS_DIR}/tracing-fixture" --output-format stream --output-path /var/run/huatuo-toolstream.sock \
			--output-sync-mode sync --tracer-task-id "$id" --events 1 > "$TRACING_RESPONSE" 2>&1; then
			fatal "tracing store accepted invalid task ID $id"
		fi
		grep -Fq 'remote commit' "$TRACING_RESPONSE" || fatal "missing tracing commit rejection: $(< "$TRACING_RESPONSE")"
		reject_profile_commit submit-window "$id" <<< "$profile_window"
		reject_profile_commit commit-empty "$id"
		reject_profile_commit submit-window "$rejected_task" <<< "$(jq -c --arg id "$id" '.tracer_id=$id' <<< "$profile_window")"
	done
	reject_profile_commit submit-window "$rejected_task" <<< "$(jq -c --arg id "profiling-publication:$task" '.tracer_id=$id' <<< "$profile_window")"
	"$OBSERVATION_PROBE" commit-empty "$empty_task" || fatal "profiling rejected an empty task"
	for published in "$task" "$empty_task"; do
		storage_request "$TRACING_RESPONSE" "$STORAGE_ADDR/$TRACING_INDEX/_doc/profiling-publication:$published" || fatal "cannot read task marker"
		jq -e --arg id "$published" '._version==1 and ._source.tracer_task_id==$id and (._source.published_at|type)=="string"' \
			"$TRACING_RESPONSE" > /dev/null || fatal "invalid publication marker for $published"
	done
	storage_request "$TRACING_RESPONSE" -H 'Content-Type: application/json' --data-binary '{"query":{"match_all":{}}}' \
		"$STORAGE_ADDR/$TRACING_INDEX/_search" || fatal "cannot check stored identities"
	jq -e --arg task "$task" --arg window "$window" '.hits.total.value==4 and
		any(.hits.hits[]; ._id==$window and ._source.tracer_id==$window and ._source.tracer_task_id==$task)' \
		"$TRACING_RESPONSE" > /dev/null || fatal "unexpected documents after rejected writes and empty publication: $(< "$TRACING_RESPONSE")"
}

main
