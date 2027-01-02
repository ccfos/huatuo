#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# The test-only BPF object limits admission to the fixture PID. The real
# filesystem probes retain existing keys and count failed insertions.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile_assert.sh"

readonly IO_AGGREGATE_CAPACITY=4096
readonly IO_OVERFLOW_KEYS=4200
require_native_pid_profiling
require_commands python3 jq clang findmnt setsid timeout
bpf_tool_setup iotracing iotracing iotracing-overflow
trap 'cleanup_running_jobs; cleanup_iotracing_profile_data' EXIT
prepare_iotracing_profile_data

assert_iotracing_profile_overflow() {
	# The zero-byte write follows the last rejected key and counts as one more omission.
	local dropped=$((IO_OVERFLOW_KEYS - IO_AGGREGATE_CAPACITY + 1))
	local warning="IO profile aggregation overflow: ${dropped} successful operations omitted"
	io_svg_processes "${TOOL_WORK_DIR}" bytes | jq -e --arg pid "$(< "${TOOL_WORK_DIR}/target.pid")" \
		--argjson capacity "${IO_AGGREGATE_CAPACITY}" --argjson keys "${IO_OVERFLOW_KEYS}" \
		--slurpfile workload "${TOOL_WORK_DIR}/workload.json" '
		($workload[0] | .count == $keys and .bytes == 19 * $keys and .zero_bytes == 0 and .limit_error == "EFBIG")
		and length == $capacity
		and all(.[]; .pid == $pid and .direction == "write" and .value == 19)
		and (map(.comm) | unique | length == $capacity)
	' > /dev/null || {
		log_error "expected ${IO_AGGREGATE_CAPACITY} single writes of 19 bytes and ${dropped} omissions: ${TOOL_OUT}"
		return 1
	}
	grep -Fq "${warning}" "${TOOL_ERR}" || return 1
	io_profile_svg "${TOOL_WORK_DIR}" 'mean latency (ns)' > /dev/null || return 1
	if grep -Fq "${warning}" "${TOOL_WORK_DIR}"/flamegraph_*.svg; then
		log_error "IO overflow warning appeared in the SVG"
		return 1
	fi
}

run_iotracing_profile_writes "${IO_OVERFLOW_KEYS}" ""
assert_io_diagnostics "${TOOL_OUT}" || fatal "invalid overflow diagnostics"
assert_iotracing_profile_overflow || fatal "invalid IO overflow profile or warning: ${TOOL_OUT}, ${TOOL_ERR}"
