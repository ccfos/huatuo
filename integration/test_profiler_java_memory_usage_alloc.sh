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

# Verify Java allocation and live-object modes produce allocation stacks.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"

readonly TOOL_BIN="${ROOT_DIR}/_output/bin/profiler"
readonly FIXTURE_SRC="${ROOT_DIR}/integration/testdata/TestProfilerJavaMemory.java"
readonly PROFILER_DURATION=10
readonly EXPECTED_METHOD="TestProfilerJavaMemory.allocateHotMethod"

require_commands jq java javac "${TEST_PROFILER_TOOL_DIR}/bin/asprof"
[[ -r "${TEST_PROFILER_TOOL_DIR}/lib/libasyncProfiler.so" ]] \
	|| skip "async-profiler library missing: ${TEST_PROFILER_TOOL_DIR}/lib/libasyncProfiler.so"

WORK_DIR=$(mktemp -d "${HUATUO_BAMAI_TEST_TMPDIR}/profiler-java-mem.XXXXXX")
PROFILER_TARGET_PID=""

cleanup() {
	[[ -n "${PROFILER_TARGET_PID}" ]] && stop_by_pid "${PROFILER_TARGET_PID}" 5 || true
}
trap cleanup EXIT

javac -d "${WORK_DIR}" "${FIXTURE_SRC}"

java_fixture_is_ready() {
	local pid=$1
	local output_file=$2

	kill -0 "${pid}" 2> /dev/null \
		&& grep -qx 'ready' "${output_file}"
}

run_profile_case() {
	local mode=$1
	local aggr_interval=$2
	local out_dir="${WORK_DIR}/${mode}"
	local captured_bytes
	local folded_file

	mkdir -p "${out_dir}"
	# Force outside-TLAB allocation, whose legacy _[k] suffix resembles a kernel frame.
	java -XX:-UseTLAB -Xmx256m \
		-XX:CompileCommand=dontinline,TestProfilerJavaMemory.allocateHotMethod \
		-cp "${WORK_DIR}" TestProfilerJavaMemory \
		> "${out_dir}/java.out" 2> "${out_dir}/java.err" &
	PROFILER_TARGET_PID=$!
	wait_until 10 0.1 java_fixture_is_ready \
		"${PROFILER_TARGET_PID}" "${out_dir}/java.out" \
		|| fatal "Java memory fixture did not become ready for mode=${mode}"

	log_info "running Java memory profiler mode=${mode} pid=${PROFILER_TARGET_PID}"
	if ! "${TOOL_BIN}" \
		--type memory \
		--language java \
		--memory-mode "${mode}" \
		--pid "${PROFILER_TARGET_PID}" \
		--tool-path "${TEST_PROFILER_TOOL_DIR}" \
		--duration "${PROFILER_DURATION}" \
		--aggr-interval "${aggr_interval}" \
		--output-format collapsed \
		--output-path "${out_dir}" \
		> "${out_dir}/profiler.out" 2> "${out_dir}/profiler.err"; then
		fatal "Java memory profiler failed for mode=${mode}"
	fi

	assert_java_profiler_streams "${out_dir}/streaming" "${TOOL_BIN}" \
		--type memory --language java --memory-mode "${mode}" \
		--pid "${PROFILER_TARGET_PID}" --tool-path "${TEST_PROFILER_TOOL_DIR}"

	stop_by_pid "${PROFILER_TARGET_PID}" 5
	PROFILER_TARGET_PID=""
	folded_file=$(find "${out_dir}" -maxdepth 1 -name 'perf_*.folded' -type f -size +0c -print -quit)
	[[ -n "${folded_file}" ]] || fatal "no non-empty folded output for mode=${mode}"
	captured_bytes=$(awk -v method="${EXPECTED_METHOD}" \
		'index($0, method) { total += $NF } END { printf "%.0f", total }' \
		"${folded_file}")
	((captured_bytes > 0)) || fatal "no allocation bytes captured for mode=${mode}"
	grep -Eq ';byte\[\] [0-9]+$' "${folded_file}" \
		|| fatal "missing unannotated byte[] allocation frame for mode=${mode}: $(cat "${folded_file}")"
	if grep -Eq '_\[(k|i)\]' "${folded_file}"; then
		fatal "allocation frame retains a color suffix for mode=${mode}: $(cat "${folded_file}")"
	fi
	log_info "Java memory profiler mode=${mode} captured_bytes=${captured_bytes}"
}

# Cover periodic output and a session that only emits its final output.
run_profile_case object_alloc 3
run_profile_case object_usage "${PROFILER_DURATION}"

# Sampling windows and GC timing are nondeterministic, so object_usage is not
# required to be less than object_alloc. Each mode only needs a positive value.
log_info "Java object_alloc and object_usage modes produced allocation stacks"
