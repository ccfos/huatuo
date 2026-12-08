#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Share identical local and Elasticsearch checks across all dload phases.
set -euo pipefail

dload_status() {
	local enabled=1
	[[ ${dload_disabled} != true ]] || enabled=0
	assert_cpu_tracing_status dload "${enabled}"
}

assert_dload_query() {
	local enabled=1
	[[ ${dload_disabled} != true ]] || enabled=0
	assert_cpu_tracing_metrics dload "${enabled}" "$1"
}

dload_concurrent_status() {
	cpu_metrics_query_batch "${dload_work}" 3 3 assert_dload_query \
		|| fatal "concurrent dload metrics queries failed; inspect query files"
	cpu_metrics_read "${dload_work}/metrics.json"
}

assert_dload_logs() {
	[[ -r ${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log ]] \
		|| fatal "dload daemon log is not readable: ${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
	assert_huatuo_bamai_log_clean || fatal "dload daemon logged an unexpected failure"
	# Kernel creation hints can precede kubelet metadata; discovery is awaited.
	# CSS sample loss requests a full refresh; discovery and dload data are checked.
	! grep -iE 'level="?warn|"level":"warn"' "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" \
		| grep -v 'creation is not yet reflected by kubelet' \
		| grep -vE 'msg="lost BPF perf event samples".*func="internal/pod\.cgroupCssEventSyncHandler\.func1"' \
		| grep -q . \
		|| fatal "dload daemon logged an unexpected warning"
}

dload_local_events() {
	if [[ -s ${HUATUO_BAMAI_TEST_TMPDIR}/events/dload ]]; then
		jq -s --arg id "${dload_id}" --argjson debug "${dload_debug}" \
			'[.[] | select($debug or .container_id == $id)]' \
			"${HUATUO_BAMAI_TEST_TMPDIR}/events/dload"
	else
		printf '[]\n'
	fi
}

dload_local_ready() {
	dload_local_events > "${dload_work}/local.json" || return 1
	jq -e --argjson count "${1:-1}" 'length >= $count' "${dload_work}/local.json" > /dev/null
}

dload_debug_ready() {
	dload_local_events > "${dload_work}/local.json" || return 1
	jq -e --argjson cooldown "${dload_cooldown}" '
		def event_time:
			capture("^(?<seconds>[^.]+)(?<fraction>\\.[0-9]+)?Z$") |
			(.seconds + "Z" | fromdateiso8601) + ((.fraction // "0") | tonumber);
		any(.[]; .tracer_data.dload_avg <= .tracer_data.threshold)
		and (group_by(.container_id) | any(.[];
			map(.started_timestamp | event_time) | sort |
			. as $times | any(range(1; length); . as $i |
				($times[$i] - $times[$i - 1]) as $elapsed | $elapsed > 0 and $elapsed < $cooldown)))
	' "${dload_work}/local.json" > /dev/null 2> "${dload_work}/debug-check.err"
}

dload_remote_events() {
	local query
	if [[ ${dload_debug} == true ]]; then
		# Other phases share the index; only this instance's local IDs belong here.
		query=$(dload_local_events | jq '
			{size: 1000, query: {bool: {filter: [{term: {"tracer_name.keyword": "dload"}}, {ids: {values: map(.tracer_id)}}]}}}')
	else
		query=$(jq -n --arg id "${dload_id}" \
			'{size: 1000, query: {bool: {filter: [{term: {"tracer_name.keyword": "dload"}}, {term: {"container_id.keyword": $id}}]}}}')
	fi
	storage_request "${dload_work}/search.json" -X POST "${STORAGE_ADDR}/${DLOAD_INDEX}/_search" \
		-H 'Content-Type: application/json' --data "${query}" \
		|| return 1
	jq -e '._shards.failed == 0 and .timed_out == false and .hits.total.relation == "eq"
		and .hits.total.value == (.hits.hits | length)
		and all(.hits.hits[]; ._id == ._source.tracer_id)' "${dload_work}/search.json" > /dev/null || return 1
	jq '[.hits.hits[]._source]' "${dload_work}/search.json" > "${dload_work}/remote.json"
}

dload_remote_ready() {
	dload_remote_events || return 1
	jq -e 'length > 0' "${dload_work}/remote.json" > /dev/null
}

dload_log_events() {
	local phase=$1 line
	jq -r --arg phase "${phase}" '
		sort_by(.started_timestamp)[] |
		"dload event: phase=\($phase) pod=\(.container_hostname) tracer_id=\(.tracer_id) " +
		"started_at=\(.started_timestamp) nr_uninterruptible=\(.tracer_data.nr_uninterruptible) " +
		"dload_avg=\(.tracer_data.dload_avg) threshold=\(.tracer_data.threshold) " +
		"known_issue=\(.tracer_data.known_issue)"
	' "${dload_work}/local.json" | while IFS= read -r line; do
		log_info "${line}"
	done
}

dload_log_reference() {
	log_info "$(jq -r --arg phase "$1" --arg pod "${dload_pod}" '
		"dload reference: phase=\($phase) pod=\($pod) " +
		"nr_uninterruptible=\(.stats.nr_uninterruptible) " +
		"proc_D=\([.tasks[] | select(.state == "D")] | length)"
	' "${dload_work}/blocked.json")"
}

assert_dload_storage() {
	local phase=$1
	dload_local_events > "${dload_work}/local.json"
	dload_log_events "${phase}"
	storage_request "${dload_work}/refresh.json" -X POST "${STORAGE_ADDR}/${DLOAD_INDEX}/_refresh"
	jq -e '._shards.failed == 0' "${dload_work}/refresh.json" > /dev/null || fatal "ES refresh failed"
	dload_remote_events || fatal "cannot query dload events from ES; inspect search.json/search.json.err"
	jq -e --slurpfile remote "${dload_work}/remote.json" '
		(length == (map(.tracer_id) | unique | length))
		and (sort_by(.tracer_id) == ($remote[0] | sort_by(.tracer_id)))
	' "${dload_work}/local.json" > /dev/null || fatal "local/ES dload event IDs or contents differ"
	log_info "dload storage: phase=${phase} pods=$(jq -c 'map(.container_hostname) | unique' "${dload_work}/local.json") local=$(jq length "${dload_work}/local.json") ES=$(jq length "${dload_work}/remote.json")"
}

dload_baseline_ready() {
	local file=$1
	dload_snapshot "${file}" || return 1
	jq -e '.stats.nr_uninterruptible == 0 and (.tasks | length > 0)
		and all(.tasks[]; .state != "D")' "${file}" > /dev/null
}

assert_dload_debug_idle() {
	local file=$1 count
	count=$(jq -er '.stats.nr_uninterruptible' "${file}")
	assert_eq "${count}" 0 "debug-mode D task count" \
		|| fatal "debug test unexpectedly generated D tasks: expected=0 actual=${count}; inspect ${file}"
}

assert_dload_event_count() {
	local phase=$1 expected=$2 count
	count=$(jq -er 'length' "${dload_work}/local.json")
	assert_eq "${count}" "${expected}" "${phase} event count" \
		|| fatal "${phase}: expected=${expected} events actual=${count}; inspect ${dload_work}/local.json"
}

assert_dload_events() {
	local issue=$1
	jq -e --arg id "${dload_id}" --arg pod "${dload_pod}" --arg ns "${DLOAD_NS}" \
		--arg host "$(hostname)" --arg issue "${issue}" --argjson threshold "${dload_threshold}" \
		--argjson debug "${dload_debug}" '
		def count: type == "number" and . >= 0 and floor == .;
		def text: type == "string" and length > 0;
		def timestamp: type == "string" and test("^[0-9]{4}-.*Z$");
		length > 0 and all(.[];
			.tracer_name == "dload" and .tracer_type == "autotracing"
			and (if $debug then
				[.container_id, .container_hostname, .container_namespace] | all(.[]; text)
			else .container_id == $id and .container_hostname == $pod and .container_namespace == $ns end)
			and .hostname == $host and .region == "e2e"
			and (.tracer_id | type == "string" and length > 0)
			and (.container_type | type == "string" and length > 0)
			and (.container_qos | type == "string" and length > 0)
			and (.started_timestamp | timestamp) and (.uploaded_timestamp | timestamp)
			and .uploaded_timestamp >= .started_timestamp
			and (.tracer_data |
				.threshold == $threshold
				and (if $debug then .known_issue | text else .known_issue == $issue end)
				and ([.nr_sleeping, .nr_running, .nr_stopped, .nr_uninterruptible, .nr_iowait] | all(.[]; count))
				and (.load_avg | type == "number" and . >= 0)
				and (.dload_avg | type == "number" and . >= 0)
				and ($debug or .dload_avg > $threshold)
				and (.stack | type == "string")))
	' "${dload_work}/local.json" > /dev/null || fatal "invalid dload event metadata or data; inspect local.json"
	if [[ ${dload_debug} != true ]]; then
		jq -e --slurpfile blocked "${dload_work}/blocked.json" '
			any(.[]; .tracer_data |
				.nr_uninterruptible > 0 and (.stack | split("stacktrace of D task in host:") |
					length == 2 and (.[0] | contains("stacktrace of D task in cgroup:") and contains("Comm: stress-ng-hdd"))
					and (.[1] as $host | any($blocked[0].tasks[] | select(.state == "D");
						.tid as $tid | $host | contains("Comm: stress-ng-hdd\tPid: \($tid)\n")))))
		' "${dload_work}/blocked-events.json" > /dev/null \
			|| fatal "no pre-release event captured a blocked stress-ng worker in container and host stacks"
	fi
}

dload_new_remote_event() {
	dload_remote_events || return 1
	jq -e --slurpfile before "${dload_work}/before-restart.json" '
		map(.tracer_id) - ($before[0] | map(.tracer_id)) | length > 0
	' "${dload_work}/remote.json" > /dev/null
}

assert_dload_idle() {
	dload_snapshot "${dload_work}/idle-sample.json" || return 1
	jq -e '.stats.nr_uninterruptible == 0' "${dload_work}/idle-sample.json" > /dev/null || return 1
	dload_local_events > "${dload_work}/baseline-events.json" || return 1
	jq -e 'length == 0' "${dload_work}/baseline-events.json" > /dev/null || return 1
	dload_remote_events || return 1
	jq -e 'length == 0' "${dload_work}/remote.json" > /dev/null || return 1
	dload_status
}
