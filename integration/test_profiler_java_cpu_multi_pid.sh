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

# Verify one Java profiler invocation samples two explicit PIDs and keeps
# their distinct workloads under the correct process roots.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"

readonly TOOL_BIN="${ROOT_DIR}/_output/bin/profiler"
readonly FIXTURE_SRC="${ROOT_DIR}/integration/testdata/TestProfilerJavaMultiPID.java"
readonly PROFILER_DURATION=10
readonly PROFILER_FREQ=99
readonly PROFILER_AGGR_INTERVAL=5

require_commands jq java javac "${TEST_PROFILER_TOOL_DIR}/bin/asprof"
[[ -r "${TEST_PROFILER_TOOL_DIR}/lib/libasyncProfiler.so" ]] \
	|| skip "async-profiler library missing: ${TEST_PROFILER_TOOL_DIR}/lib/libasyncProfiler.so"

WORK_DIR=$(mktemp -d "${HUATUO_BAMAI_TEST_TMPDIR}/profiler-java-multi.XXXXXX")
PROFILER_STDOUT="${WORK_DIR}/profiler.out"
PROFILER_STDERR="${WORK_DIR}/profiler.err"
PROFILER_TARGET_PID0=""
PROFILER_TARGET_PID1=""
PROFILER_TARGET_PID2=""

cleanup() {
	[[ -n "${PROFILER_TARGET_PID0}" ]] && stop_by_pid "${PROFILER_TARGET_PID0}" 5 || true
	[[ -n "${PROFILER_TARGET_PID1}" ]] && stop_by_pid "${PROFILER_TARGET_PID1}" 5 || true
	[[ -n "${PROFILER_TARGET_PID2}" ]] && stop_by_pid "${PROFILER_TARGET_PID2}" 5 || true
}
trap cleanup EXIT

javac -d "${WORK_DIR}" "${FIXTURE_SRC}"

java \
	-XX:CompileCommand=dontinline,TestProfilerJavaMultiPID.alphaHotMethod \
	-cp "${WORK_DIR}" TestProfilerJavaMultiPID alpha \
	> "${WORK_DIR}/alpha.out" 2> "${WORK_DIR}/alpha.err" &
PROFILER_TARGET_PID0=$!

java \
	-XX:CompileCommand=dontinline,TestProfilerJavaMultiPID.betaHotMethod \
	-cp "${WORK_DIR}" TestProfilerJavaMultiPID beta \
	> "${WORK_DIR}/beta.out" 2> "${WORK_DIR}/beta.err" &
PROFILER_TARGET_PID1=$!

# Launch the third fixture through value-taking launcher options so a broken
# entry scan would report an option value instead of the main class.
java \
	-XX:CompileCommand=dontinline,TestProfilerJavaMultiPID.alphaHotMethod \
	--add-modules java.sql \
	--class-path "${WORK_DIR}" TestProfilerJavaMultiPID alpha \
	> "${WORK_DIR}/gamma.out" 2> "${WORK_DIR}/gamma.err" &
PROFILER_TARGET_PID2=$!

wait_until 30 1 grep -qx ready "${WORK_DIR}/alpha.out" \
	|| fatal "alpha fixture did not become ready"
wait_until 30 1 grep -qx ready "${WORK_DIR}/beta.out" \
	|| fatal "beta fixture did not become ready"
wait_until 30 1 grep -qx ready "${WORK_DIR}/gamma.out" \
	|| fatal "gamma fixture did not become ready"

log_info "profiling Java pids=${PROFILER_TARGET_PID0},${PROFILER_TARGET_PID1},${PROFILER_TARGET_PID2}"
if ! "${TOOL_BIN}" \
	--type cpu \
	--language java \
	--pid "${PROFILER_TARGET_PID0},${PROFILER_TARGET_PID1},${PROFILER_TARGET_PID2}" \
	--tool-path "${TEST_PROFILER_TOOL_DIR}" \
	--duration "${PROFILER_DURATION}" \
	--freq "${PROFILER_FREQ}" \
	--aggr-interval "${PROFILER_AGGR_INTERVAL}" \
	--output-format collapsed \
	--output-path "${WORK_DIR}" \
	> "${PROFILER_STDOUT}" 2> "${PROFILER_STDERR}"; then
	fatal "profiler exited non-zero (see ${PROFILER_STDERR})"
fi

mapfile -t FOLDED_FILES < <(find "${WORK_DIR}" -maxdepth 1 -name 'perf_*.folded' -type f)
[[ ${#FOLDED_FILES[@]} -gt 0 ]] || fatal "no perf_*.folded file produced"

assert_java_process_roots() {
	grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID0}\";" "${FOLDED_FILES[@]}" \
		|| fatal "PID ${PROFILER_TARGET_PID0} root not found"
	grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID1}\";" "${FOLDED_FILES[@]}" \
		|| fatal "PID ${PROFILER_TARGET_PID1} root not found"
	grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID2}\";" "${FOLDED_FILES[@]}" \
		|| fatal "PID ${PROFILER_TARGET_PID2} root not found (launcher option value was reported as the entry)"
	grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID0}\";.*alphaHotMethod" "${FOLDED_FILES[@]}" \
		|| fatal "alpha workload stack not found for PID ${PROFILER_TARGET_PID0}"
	grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID1}\";.*betaHotMethod" "${FOLDED_FILES[@]}" \
		|| fatal "beta workload stack not found for PID ${PROFILER_TARGET_PID1}"
	grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID2}\";.*alphaHotMethod" "${FOLDED_FILES[@]}" \
		|| fatal "alpha workload stack not found for PID ${PROFILER_TARGET_PID2}"

	if grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID0}\";.*betaHotMethod" "${FOLDED_FILES[@]}"; then
		fatal "beta workload was attributed to PID ${PROFILER_TARGET_PID0}"
	fi
	if grep -qh "java_entry=\"TestProfilerJavaMultiPID\";pid=\"${PROFILER_TARGET_PID1}\";.*alphaHotMethod" "${FOLDED_FILES[@]}"; then
		fatal "alpha workload was attributed to PID ${PROFILER_TARGET_PID1}"
	fi

}
assert_java_process_roots

log_info "all Java PIDs produced distinct correctly attributed stacks"

assert_java_profiler_streams "${WORK_DIR}/streaming" "${TOOL_BIN}" \
	--type cpu --language java \
	--pid "${PROFILER_TARGET_PID0},${PROFILER_TARGET_PID1},${PROFILER_TARGET_PID2}" \
	--tool-path "${TEST_PROFILER_TOOL_DIR}" --freq "${PROFILER_FREQ}"
