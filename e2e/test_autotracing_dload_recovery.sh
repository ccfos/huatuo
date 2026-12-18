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

# Verify Dload uploads across restarts and Pod replacement.
set -euo pipefail

readonly CURL_TIMEOUT=(--connect-timeout 2 --max-time 5)
source "${ROOT_DIR}/e2e/lib_dload_fixture.sh"
source "${ROOT_DIR}/e2e/lib_dload_observations.sh"
source "${ROOT_DIR}/e2e/lib_dload_workload.sh"
source "${ROOT_DIR}/e2e/lib_dload_storage.sh"

cleanup() {
	local status=$?
	dload_fixture_cleanup || status=1
	storage_dump_logs || status=1
	storage_stop || status=1
	exit "${status}"
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

dload_new_remote_event() {
	dload_remote_events || return 1
	jq -e --slurpfile before "${dload_work}/before-restart.json" '
		map(.tracer_id) - ($before[0] | map(.tracer_id)) | length > 0
	' "${dload_work}/remote.json" > /dev/null
}

run_dload_restart_case() (
	local name=$1 signal=$2
	dload_cooldown=60
	dload_case_start "${name}"
	dload_observe_idle
	dload_sample_workload
	dload_block_workload
	wait_until 20 0.5 dload_local_ready || fatal "${name}: D tasks did not trigger a local event before restart"
	wait_until 30 0.5 dload_remote_ready || fatal "${name}: events did not reach ES before restart"
	dload_concurrent_status
	cp "${dload_work}/remote.json" "${dload_work}/before-restart.json"
	dload_stop "${signal}"
	cp "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "${HUATUO_BAMAI_TEST_TMPDIR}/before-restart.log"
	dload_start
	wait_until 20 0.5 dload_new_remote_event || fatal "${name}: restarted bamai did not resume dload uploads"
	jq -e --slurpfile before "${dload_work}/before-restart.json" \
		'($before[0] | map(.tracer_id)) - map(.tracer_id) | length == 0' \
		"${dload_work}/remote.json" > /dev/null || fatal "${name}: restart lost previously uploaded events"
	dload_finish_workload
	dload_verify_storage ready
	assert_dload_events none || fatal "${name}: invalid event after restart; inspect local.json"
	log_info "PASS: dload ${name}"
)

dload_change_profile_refresh() {
	local interval=$1 result="${dload_work}/profile-refresh.json"
	storage_request "$result" -X PUT "${STORAGE_ADDR}/${dload_index}/_settings" \
		-H 'Content-Type: application/json' --data "{\"index\":{\"refresh_interval\":$interval}}" || return 1
	jq -e '.acknowledged == true' "$result" > /dev/null || return 1
}

dload_profile_index_count() {
	local result=$1
	storage_request "$result" "${STORAGE_ADDR}/${dload_index}/_stats/indexing" || return 1
	jq -er '._all.primaries.indexing.index_total | select(type == "number")' "$result"
}

dload_profile_waiting_for_refresh() {
	local baseline=$1 current
	# The single sampler must have selected this Pod before the index write counts.
	awk -v id="$dload_id" '
		index($0, "msg=\"dload threshold exceeded\"") &&
			index($0, "container_id=\"" id "\"") { found = 1; exit }
		END { exit !found }
	' "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" || return 1
	current=$(dload_profile_index_count "${dload_work}/pending-profile-index.json") || return 1
	((current > baseline)) || return 1
	dload_local_events > "${dload_work}/before-profile-ack.json" || return 1
	jq -e 'length == 0' "${dload_work}/before-profile-ack.json" > /dev/null
}

dload_pod_case_cleanup() {
	local status=$1
	if [[ ${dload_refresh_paused} == true ]]; then
		dload_change_profile_refresh null || status=1
	fi
	dload_case_cleanup "${status}"
}

run_dload_pod_lifecycle_case() (
	local profile_index_count old_id started_ms
	dload_case_start pod-lifecycle
	dload_observe_idle
	# Hold the profiling visibility barrier until the captured Pod is gone.
	dload_refresh_paused=true
	trap 'dload_pod_case_cleanup "$?"' EXIT
	dload_change_profile_refresh '"-1"' || fatal "cannot pause profile index refresh"
	profile_index_count=$(dload_profile_index_count "${dload_work}/profile-index-baseline.json") \
		|| fatal "cannot read the profile index baseline"
	dload_block_workload
	wait_until 8 0.25 dload_profile_waiting_for_refresh "${profile_index_count}" \
		|| fatal "profile did not reach storage before the ACK; inspect pending-profile-index.json"
	dload_blocked || fatal "stress-ng workers were no longer blocked before Pod deletion"
	old_id=${dload_id}
	started_ms=$(unix_time_millis)
	kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" "${dload_pod}" --timeout=20s \
		> "${dload_work}/delete.log" 2>&1
	printf 'deletion_elapsed_ms=%s\n' "$(($(unix_time_millis) - started_ms))" | tee "${dload_work}/deletion.txt"
	dload_workers_gone || fatal "stress-ng worker survived Pod deletion"
	assert_huatuo_bamai_containers_absent 'deleted dload container' "${old_id}"
	dload_change_profile_refresh null || fatal "cannot resume profile index refresh"
	dload_refresh_paused=false
	dload_delay 0
	wait_until 15 0.5 dload_local_ready || fatal "captured text event was lost after Pod deletion"
	dload_concurrent_status
	dload_local_events > "${dload_work}/blocked-events.json"
	dload_verify_storage ready
	assert_dload_events none || fatal "invalid event after Pod deletion; inspect local.json"

	dload_create_pod replacement
	[[ ${dload_id} != "${old_id}" ]] || fatal "replacement Pod reused the old container ID"
	dload_block_workload
	wait_until 20 0.5 dload_local_ready || fatal "replacement container did not trigger dload"
	wait_until 30 0.5 dload_remote_ready || fatal "replacement event did not reach ES"
	dload_finish_workload
	dload_verify_storage ready
	assert_dload_events none || fatal "invalid replacement Pod event; inspect local.json"
	log_info "PASS: dload pod-lifecycle"
)

dload_fixture_start
dload_storage_start
run_dload_restart_case restart TERM
run_dload_restart_case kill-recovery KILL
run_dload_pod_lifecycle_case
