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

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"

require_native_pid_profiling

bpf_tool_setup profiler native_physical_usage profiler-physical-usage
readonly FIXTURE_SRC="${ROOT_DIR}/integration/testdata/test_profiler_physical_usage.user.c"
readonly PROFILER_DURATION=15
readonly PROFILER_AGGR_INTERVAL=2
readonly PROFILER_READY_TIMEOUT=15
readonly PROFILER_READY_INTERVAL=1
readonly PHYSICAL_MARKER_SYMBOL="test_physical_usage_touch_pages"
readonly PHYSICAL_COMPACTION_SYSCTL=/proc/sys/vm/compact_unevictable_allowed

require_readable "${PHYSICAL_COMPACTION_SYSCTL}"
require_writable "${PHYSICAL_COMPACTION_SYSCTL}"

if kprobe_available folio_add_new_anon_rmap && kprobe_available folio_remove_rmap_ptes; then
	log_info "using folio rmap kprobes"
elif kprobe_available folio_add_new_anon_rmap && kprobe_available page_remove_rmap; then
	log_info "using mixed folio/page rmap kprobes"
elif kprobe_available page_add_new_anon_rmap && kprobe_available page_remove_rmap; then
	log_info "using page rmap kprobes"
else
	skip "no supported physical usage kprobe pair found"
fi

WORK_DIR=${TOOL_WORK_DIR}
FIXTURE_BIN="${WORK_DIR}/physical_usage_workload"
TARGET_PID=""
PROFILER_PID=""
physical_compaction_original=""

cleanup() {
	local status=$?
	trap - EXIT
	trap '' INT TERM
	# Restore host state before child waits can exhaust the runner's grace period.
	if [[ -n ${physical_compaction_original} ]]; then
		if ! printf '%s\n' "${physical_compaction_original}" > "${PHYSICAL_COMPACTION_SYSCTL}" \
			|| ! assert_eq "$(< "${PHYSICAL_COMPACTION_SYSCTL}")" "${physical_compaction_original}" "restored unevictable compaction"; then
			log_error "failed to restore ${PHYSICAL_COMPACTION_SYSCTL} to ${physical_compaction_original}"
			status=1
		fi
	fi
	[[ -n "${PROFILER_PID}" ]] && stop_by_pid "${PROFILER_PID}" 5 || true
	[[ -n "${TARGET_PID}" ]] && stop_by_pid "${TARGET_PID}" 5 || true
	exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fixture_or_profiler_exited() {
	process_exited "$TARGET_PID" || process_exited "$PROFILER_PID"
}

run_profile_case() {
	local mode=$1 out_dir=$2
	local fixture_out="${out_dir}/fixture.out"
	local fixture_err="${out_dir}/fixture.err"
	local profiler_out="${out_dir}/profiler.out"
	local profiler_err="${out_dir}/profiler.err"

	mkdir -p "${out_dir}"
	"${FIXTURE_BIN}" > "${fixture_out}" 2> "${fixture_err}" &
	TARGET_PID=$!
	kill -0 "${TARGET_PID}" 2> /dev/null || fatal "fixture exited immediately for mode=${mode}"

	log_info "running profiler mode=${mode} pid=${TARGET_PID}"
	"${TOOL_BIN}" \
		--type memory \
		--language c \
		--memory-mode "${mode}" \
		--pid "${TARGET_PID}" \
		--duration "${PROFILER_DURATION}" \
		--output-format collapsed \
		--output-path "${out_dir}" \
		--aggr-interval "${PROFILER_AGGR_INTERVAL}" \
		--physical-memory-probability 100 \
		--log-level debug \
		> "${profiler_out}" 2> "${profiler_err}" &
	PROFILER_PID=$!
	kill -0 "${PROFILER_PID}" 2> /dev/null || fatal "failed to launch profiler mode=${mode}"

	wait_until "${PROFILER_READY_TIMEOUT}" "${PROFILER_READY_INTERVAL}" \
		profiler_read_loop_started "${profiler_err}" || fatal "profiler did not start read loop mode=${mode}"

	kill -USR1 "${TARGET_PID}" || fatal "failed to signal fixture mode=${mode}"

	wait_until "${PROFILER_DURATION}" 0.2 fixture_or_profiler_exited \
		|| fatal "fixture did not finish for mode=${mode}"
	if process_exited "${PROFILER_PID}"; then
		fatal "profiler exited before fixture completion for mode=${mode}"
	fi
	if ! wait "${TARGET_PID}"; then
		TARGET_PID=""
		fatal "fixture exited non-zero for mode=${mode}"
	fi
	TARGET_PID=""

	# End collection after the fixture has released its pages.
	assert_process_shutdown_by_pid "${PROFILER_PID}" 35 INT \
		|| fatal "profiler shutdown failed for mode=${mode}, see ${profiler_err}"
	PROFILER_PID=""
}

folded_line_count() {
	local dir=$1
	local count=0
	local file

	while IFS= read -r file; do
		count=$((count + $(awk 'NF { count++ } END { print count + 0 }' "${file}")))
	done < <(find "${dir}" -maxdepth 1 -name 'perf_*.folded' -type f)

	echo "${count}"
}

folded_value_sum() {
	local dir=$1 symbol=$2
	local sum=0
	local file

	while IFS= read -r file; do
		sum=$((sum + $(awk -v symbol="${symbol}" \
			'index($0, symbol) { sum += $NF } END { printf "%.0f\n", sum + 0 }' "${file}")))
	done < <(find "${dir}" -maxdepth 1 -name 'perf_*.folded' -type f)

	echo "${sum}"
}

compile_user_fixture "${FIXTURE_SRC}" "${FIXTURE_BIN}"

# The runner schedules this test exclusively because the sysctl is host-wide.
physical_compaction_original=$(< "${PHYSICAL_COMPACTION_SYSCTL}")
[[ ${physical_compaction_original} == 0 || ${physical_compaction_original} == 1 ]] \
	|| fatal "unexpected ${PHYSICAL_COMPACTION_SYSCTL} value: ${physical_compaction_original}"
printf '0\n' > "${PHYSICAL_COMPACTION_SYSCTL}" \
	|| fatal "cannot disable compaction of locked test pages"
assert_eq "$(< "${PHYSICAL_COMPACTION_SYSCTL}")" 0 "disabled unevictable compaction" \
	|| fatal "kernel did not disable compaction of locked test pages"

ALLOC_DIR="${WORK_DIR}/physical_alloc"
run_profile_case physical_alloc "${ALLOC_DIR}"
ALLOC_CAPTURED_BYTES=$(folded_value_sum "${ALLOC_DIR}" "${PHYSICAL_MARKER_SYMBOL}")
[[ "${ALLOC_CAPTURED_BYTES}" -gt 0 ]] \
	|| fatal "physical_alloc captured no bytes for ${PHYSICAL_MARKER_SYMBOL}"

ALLOC_EXPECTED_BYTES=$(awk -F= '/^actual_allocated_bytes=/{value=$2} END {print value}' \
	"${ALLOC_DIR}/fixture.err")
[[ "${ALLOC_EXPECTED_BYTES}" =~ ^[0-9]+$ ]] \
	|| fatal "physical_alloc fixture did not report actual_allocated_bytes"

if [[ "${ALLOC_CAPTURED_BYTES}" -ne "${ALLOC_EXPECTED_BYTES}" ]]; then
	log_error "physical_alloc captured ${ALLOC_CAPTURED_BYTES} bytes; expected ${ALLOC_EXPECTED_BYTES}"
	fatal "physical_alloc byte conversion verification failed"
fi
log_info "physical_alloc captured ${ALLOC_CAPTURED_BYTES} bytes without overcounting"

USAGE_DIR="${WORK_DIR}/physical_usage"
run_profile_case physical_usage "${USAGE_DIR}"
assert_usage_zero_result() {
	local lines file_count file
	lines=$(folded_line_count "${USAGE_DIR}")
	file_count=$(find "${USAGE_DIR}" -maxdepth 1 -name 'perf_*.folded' -type f | wc -l)
	if [[ ${lines} -ne 0 ]]; then
		while IFS= read -r file; do
			log_error "physical_usage residual stacks: ${file}"
			cat "${file}" >&2
			awk 'NF { total += $NF } END { printf "physical_usage residual_bytes=%.0f\n", total }' "${file}" >&2
		done < <(find "${USAGE_DIR}" -maxdepth 1 -name 'perf_*.folded' -type f)
	fi
	assert_eq "${lines}" 0 "balanced physical usage folded symbols" \
		|| fatal "physical_usage balance verification failed"
	assert_eq "${file_count}" 1 "balanced physical usage output files" \
		|| fatal "physical_usage must publish an empty result after cancellation"
}
assert_usage_zero_result
log_info "physical_usage balanced alloc/free published an empty result"
