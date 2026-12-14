#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Verify that either startup option disables SchedBlame tracing and scraping.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

# Prevent SchedBlame from reaching BPF setup while checking registration.
readonly -a SCHED_BLAME_START_ARGS=(--region integration --disable-kubelet --disable-storage)

require_commands awk curl

trap huatuo_bamai_stop EXIT

write_config_bamai_sched_blame_registration() {
	write_config_blacklist_except tracing_status "$@"
	write_config_bamai_auth
}

assert_sched_blame_registration() {
	local phase=$1 expected=$2
	local metrics="${HUATUO_BAMAI_TEST_TMPDIR}/metrics-${phase}"
	assert_metrics_response "${metrics}" || return 1
	awk -v expected="${expected}" '
		/^huatuo_bamai_tracing_status_running\{/ { status++ }
		/^huatuo_bamai_tracing_status_hitcount\{/ {
			if ($0 ~ /[{,]tracing="sched_blame"[,}]/)
				tracers++
			else
				unexpected_tracer = 1
		}
		/^huatuo_bamai_scrape_collector_success\{/ && /[{,]collector="sched_blame"[,}]/ {
			collectors++
		}
		END {
			if (status != 1 || unexpected_tracer || tracers != expected || collectors != expected) {
				printf "expected %d SchedBlame tracer and collector series; got tracer=%d, collector=%d, tracing_status=%d, unexpected_tracer=%d\n",
					expected, tracers, collectors, status, unexpected_tracer > "/dev/stderr"
				exit 1
			}
		}
	' "${metrics}.txt" || return 1
}

run_sched_blame_registration() {
	local phase=$1 expected=$2
	shift 2
	integration_huatuo_bamai_start : "${SCHED_BLAME_START_ARGS[@]}" "$@"
	assert_sched_blame_registration "${phase}" "${expected}" \
		|| fatal "${phase}: unexpected SchedBlame registration; inspect metrics-${phase}.txt"
	assert_huatuo_bamai_shutdown
}

write_config_bamai_sched_blame_registration sched_blame > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
run_sched_blame_registration enabled 1
run_sched_blame_registration cli 0 --disable-tracing sched_blame

write_config_bamai_sched_blame_registration > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
run_sched_blame_registration blacklist 0
scan_bamai_test_warnings count "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" | grep -Fxq 0 \
	|| fatal "default selection unexpectedly logged the test-only warning"

# The explicit list overrides both file and CLI exclusions for both roles.
{
	write_config_enabled_modules sched_blame tracing_status
	write_config_bamai_sched_blame_registration
} > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
run_sched_blame_registration explicit 1 --disable-tracing sched_blame
scan_bamai_test_warnings count "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" | grep -Fxq 1 \
	|| fatal "explicit module selection must log its test-only warning once"

{
	write_config_enabled_modules tracing_status
	write_config_bamai_auth
} > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
run_sched_blame_registration unselected 0
