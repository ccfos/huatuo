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

# Read and validate local events from the Dload workload.
set -euo pipefail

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

assert_dload_profile_states() {
	local events=$1 expected=$2
	jq -e --arg expected "$expected" '
		def ready: .tracer_data.profile_status == "ready" and
			(.tracer_data.profile_error // "") == "";
		all(.[]; (.tracer_id | length > 0) and
			(.tracer_data | (has("profile_id") or has("profile_from_ms") or has("profile_to_ms")) | not)) and
		if $expected == "disabled" then
			length > 0 and all(.[]; .tracer_data.profile_status == "disabled" and
				(.tracer_data.profile_error // "") == "")
		elif $expected == "failed" then
			def rejected: .tracer_data.profile_error | startswith("dload profile commit:");
			(map(select(rejected)) | length) >= 2 and
			all(.[]; .tracer_data.profile_status == "failed" and
				(rejected or (.tracer_data.profile_error | contains("context canceled"))))
		elif $expected == "ready" then
			any(.[]; ready) and all(.[]; ready or (
				(.tracer_data | (.profile_status == "empty" and (.profile_error // "") == "") or
				(.profile_status == "failed" and (.profile_error | contains("context canceled"))))))
		else false
		end
	' "$events" > /dev/null || return 1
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
				and (.task_stacks | type == "array" and all(.[];
					(.scope == "container" or .scope == "host") and (.tid | count)
					and (.comm | type == "string")
					and ((.raw_stack | text) or (.stack | type == "array" and
						all(.[]; length == 1 and (.[0].name | text))))))))
	' "${dload_work}/local.json" > /dev/null || fatal "invalid dload event metadata or data; inspect local.json"
	if [[ ${dload_debug} != true ]]; then
		jq -e --slurpfile blocked "${dload_work}/blocked.json" '
			any(.[]; .tracer_data |
				.nr_uninterruptible > 0 and (.task_stacks as $tasks |
					any($tasks[]; .scope == "container" and .comm == "stress-ng-hdd") and
					any($blocked[0].tasks[] | select(.state == "D"); .tid as $tid |
						any($tasks[]; .scope == "host" and .comm == "stress-ng-hdd" and .tid == ($tid|tonumber)))))
		' "${dload_work}/blocked-events.json" > /dev/null \
			|| fatal "no pre-release event captured a blocked stress-ng worker in container and host stacks"
	fi
}
