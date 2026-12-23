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

# Verify how real D-state workload changes local Dload events.
set -euo pipefail

readonly CURL_TIMEOUT=(--connect-timeout 2 --max-time 5)
source "${ROOT_DIR}/e2e/lib_dload_fixture.sh"
source "${ROOT_DIR}/e2e/lib_dload_observations.sh"
source "${ROOT_DIR}/e2e/lib_dload_workload.sh"

# Match test workers without depending on kernel-specific stack frames.
readonly DLOAD_FIXTURE_ISSUES='[["e2e-unmatched","(?m)^Comm: dload-unmatched\\tPid: [0-9]+$"],["e2e-dload","(?m)^Comm: stress-ng-hdd\\tPid: [0-9]+$"]]'

cleanup() {
	local status=$?
	dload_fixture_cleanup || status=1
	exit "${status}"
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

run_dload_trigger_case() (
	local name=$1 expected=$2 issue=${3:-none}
	dload_case_start "${name}"
	dload_observe_idle
	dload_sample_workload
	dload_block_workload
	if [[ ${expected} != 0 ]]; then
		wait_until 20 0.5 dload_local_ready || fatal "${name}: D tasks did not trigger a local event"
	fi
	dload_concurrent_status
	dload_finish_workload
	dload_local_events > "${dload_work}/local.json"
	dload_log_events "${name}"
	if [[ -n ${expected} ]]; then
		assert_dload_event_count "${name}" "${expected}" || fatal "${name}: unexpected event count; inspect local.json"
	fi
	if [[ ${expected} != 0 ]]; then
		assert_dload_events "${issue}" || fatal "${name}: invalid local dload event; inspect local.json"
		assert_dload_profile_states "${dload_work}/local.json" disabled \
			|| fatal "${name}: local-only events must have profiling disabled; inspect local.json"
	fi
	log_info "PASS: dload ${name}"
)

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

run_dload_debug_case() (
	dload_threshold=8 dload_cooldown=60 dload_debug=true
	dload_issues=${DLOAD_FIXTURE_ISSUES}
	dload_case_start debug
	wait_until 30 0.5 dload_debug_ready \
		|| fatal "debug mode did not bypass threshold/cooldown; inspect ${dload_work}/debug-check.err"
	dload_snapshot "${dload_work}/idle-after.json"
	jq -e '.stats.nr_uninterruptible == 0' "${dload_work}/idle-after.json" > /dev/null \
		|| fatal "debug test unexpectedly generated D tasks; inspect ${dload_work}/idle-after.json"
	dload_concurrent_status
	assert_dload_status || fatal "dload debug lifecycle metrics are incorrect"
	dload_stop
	dload_debug_ready || fatal "saved debug events did not bypass threshold/cooldown; inspect ${dload_work}/debug-check.err"
	assert_dload_events none || fatal "invalid debug event; inspect local.json"
	assert_dload_profile_states "${dload_work}/local.json" disabled \
		|| fatal "local debug events must have profiling disabled; inspect local.json"
	dload_log_events debug
	log_info "PASS: dload debug"
)

dload_fixture_start
run_dload_trigger_case local-file ""
dload_threshold=8 run_dload_trigger_case high-threshold 0
dload_cooldown=60 run_dload_trigger_case cooldown 1
run_dload_debug_case
dload_threshold=0 dload_cooldown=0 dload_issues=${DLOAD_FIXTURE_ISSUES} run_dload_trigger_case classified "" e2e-dload
dload_disabled=true run_dload_trigger_case disabled 0
