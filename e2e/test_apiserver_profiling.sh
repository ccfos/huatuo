#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver.sh"

# The e2e runner starts a baseline daemon; this case needs profiling storage.
huatuo_bamai_stop
start_test_storage
start_node
start_server
continuous_profiling_start_native_cpu_fixture TARGET_PID "${ROOT_DIR}/integration/testdata/test_profiling_workload.c"

CURRENT_CASE=lifecycle-list-raw-metrics
create
completed=$JOB_ID
create
second=$JOB_ID
wait_job "$completed" completed
profiling_results_fetch "$completed" "$HUATUO_BAMAI_TEST_TMPDIR" 'process_cpu:cpu:nanoseconds:cpu:nanoseconds' \
	|| fatal "failed to fetch profiling results"
jq -e .data "$HUATUO_BAMAI_TEST_TMPDIR/raw-$completed.json" | assert_profile_windows - 2 'process_cpu:cpu:nanoseconds:cpu:nanoseconds' \
	|| fatal "invalid profiling windows; inspect $HUATUO_BAMAI_TEST_TMPDIR/raw-$completed.json"
assert_profile_flamegraph "$HUATUO_BAMAI_TEST_TMPDIR/flamegraph-$completed.json" \
	|| fatal "profiling flamegraph validation failed"
wait_job "$second" completed
profiling_results_fetch "$second" "$HUATUO_BAMAI_TEST_TMPDIR" 'process_cpu:cpu:nanoseconds:cpu:nanoseconds' \
	|| fatal "failed to fetch profiling results"
jq -e .data "$HUATUO_BAMAI_TEST_TMPDIR/raw-$second.json" | assert_profile_windows - 2 'process_cpu:cpu:nanoseconds:cpu:nanoseconds' \
	|| fatal "invalid profiling windows; inspect $HUATUO_BAMAI_TEST_TMPDIR/raw-$second.json"
assert_profile_flamegraph "$HUATUO_BAMAI_TEST_TMPDIR/flamegraph-$second.json" \
	|| fatal "profiling flamegraph validation failed"
# A valid on-CPU result must not satisfy an off-CPU matrix entry.
if jq -e .data "$HUATUO_BAMAI_TEST_TMPDIR/raw-$completed.json" \
	| assert_profile_windows - 2 process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds; then
	fatal 'on-CPU result accepted as off-CPU'
fi
for offset in 0 1; do
	if ((offset == 0)); then expected=$second; else expected=$completed; fi
	request GET "/v1/profiling?limit=1&offset=$offset" 200
	jq -e --arg id "$expected" --argjson offset "$offset" '
		(.data.items | length) == 1 and .data.items[0].request_id == $id and
		.data.limit == 1 and .data.offset == $offset and .data.has_more == ($offset == 0)
	' "$RESPONSE" > /dev/null || fatal "incorrect job page at offset $offset"
done
raw="${HUATUO_BAMAI_TEST_TMPDIR}/raw-${completed}.json"
jq -e --arg id "$completed" '.data.items | all(.[]; .tracer_task_id == $id and (.tracer_id | type == "string" and length > 0))
	and (map(.tracer_id) | unique | length) == length
	and .[0].uploaded_timestamp != .[1].uploaded_timestamp' "$raw" > /dev/null || fatal 'invalid raw window IDs or timestamps for pagination'
for offset in 0 1; do
	request GET "/v1/profiling/$completed/raw?limit=1&offset=$offset" 200
	cp "$RESPONSE" "${HUATUO_BAMAI_TEST_TMPDIR}/raw-${completed}-page-${offset}.json"
	jq -e --slurpfile full "$raw" --argjson offset "$offset" '
		.data.limit == 1 and .data.offset == $offset and
		.data.has_more == (($full[0].data.items | length) > ($offset + 1)) and
		.data.items == [$full[0].data.items[$offset]]
	' "$RESPONSE" > /dev/null || fatal "incorrect raw page at offset $offset"
done
request GET /metrics 200
grep -Eq '^huatuo_apiserver_agent_requests_total\{.*\} [1-9]' "$RESPONSE" || fatal 'agent request counter did not increase'
grep -Eq '^huatuo_apiserver_agent_request_duration_seconds_count\{.*\} [1-9]' "$RESPONSE" || fatal 'agent latency observations missing'
assert_log_has_no_failure "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log" apiserver
pass
cat "$SUMMARY"
