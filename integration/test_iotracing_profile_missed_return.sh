#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# One skipped return must not suppress subsequent IO on the same fixture thread.
# A separate runner case keeps this regression independent of overflow timing.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile_assert.sh"

require_native_pid_profiling
require_commands python3 jq clang findmnt setsid timeout
bpf_tool_setup iotracing iotracing iotracing-missed-return
trap 'cleanup_running_jobs; cleanup_iotracing_profile_data' EXIT
prepare_iotracing_profile_data

assert_iotracing_return_recovery() {
	local directory=$1 warning reported
	warning="(${IOTRACING_STACK_MAP_WARNING}[.] )?IO profile missed file IO returns before the next operation on the same thread [(]count=1[)]"
	reported=$(sed -n 's/^iotracing: IO profile error: //p' "${TOOL_ERR}") || return 1
	if [[ ! ${reported} =~ ^${warning}$ ]]; then
		log_error "unexpected missing-return warning: ${reported}"
		return 1
	fi
	io_svg_processes "${directory}" bytes | jq -e --arg pid "$(< "${directory}/target.pid")" \
		--slurpfile workload "${directory}/workload.json" '
		($workload[0] | .count == 3 and .bytes == 57 and .zero_bytes == 0 and .limit_error == "EFBIG")
		and (map([.comm, .value]) | sort) == [["io-1", 19], ["io-2", 19]]
		and all(.[]; .pid == $pid and .direction == "write")
	' > /dev/null || return 1
	io_profile_svg "${directory}" 'mean latency (ns)' > /dev/null || return 1
}

# The trailing zero-byte write shares the last writer label and adds one call.
run_iotracing_profile_writes 3 -DIO_FIXTURE_SKIP_FIRST_RETURN
assert_io_diagnostics "${TOOL_OUT}" || fatal "invalid missed-return diagnostics"
assert_iotracing_return_recovery "${TOOL_WORK_DIR}" || fatal "invalid PID-scoped IO return recovery: ${TOOL_OUT}"
