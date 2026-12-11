#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# The test-only BPF object limits admission to the fixture PID. The real
# filesystem probes and the same aggregate and overflow code count its writes.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"

readonly IO_OVERFLOW_CAPACITY=4096
readonly IO_OVERFLOW_KEYS=4200
readonly IO_OVERFLOW_DURATION=2
require_commands python3 jq clang findmnt timeout
bpf_tool_setup iotracing iotracing iotracing-overflow
trap 'cleanup_running_jobs; cleanup_iotracing_profile_data' EXIT
prepare_iotracing_profile_data

assert_iotracing_overflow_warning() {
	local count=$((IO_OVERFLOW_KEYS - IO_OVERFLOW_CAPACITY + 1))
	local message="IO profile aggregation overflow: ${count} operations counted in host totals without process, container, or stack attribution"
	jq -e --arg message "${message}" '.io_profile_error | contains($message)' "${TOOL_OUT}" > /dev/null || return 1
	grep -Fq "${message}" "${TOOL_ERR}"
}

start_piped_process "${TOOL_WORK_DIR}/workload" python3 -u \
	"${ROOT_DIR}/integration/testdata/test_io_profile.py" "${iotracing_profile_data}/overflow.data"
io_overflow_workload_pid=${PROCESS_PID}
io_overflow_input_fd=${PROCESS_INPUT_FD}
io_overflow_output_fd=${PROCESS_OUTPUT_FD}
printf '%s\n' "${io_overflow_workload_pid}" > "${TOOL_WORK_DIR}/target.pid"
assert_process_message "${io_overflow_output_fd}" "${TOOL_WORK_DIR}/workload.log" io-workload-ready

io_overflow_object="${TOOL_WORK_DIR}/iotracing-overflow.o"
compile_bpf_fixture "${ROOT_DIR}/integration/testdata/test_iotracing_profile_overflow.bpf.c" \
	"${io_overflow_object}" "-DIO_FIXTURE_TGID=${io_overflow_workload_pid}"
io_overflow_device=$(findmnt -n -o MAJ:MIN --target "${iotracing_profile_data}") \
	|| fatal "cannot find device for IO overflow workload: ${iotracing_profile_data}"
qualify_iotracing_profile_bpf "${TOOL_BIN}" "${io_overflow_object}" "${io_overflow_device}" "${TOOL_WORK_DIR}/qualification"
"${TOOL_BIN}" --bpf-path "${io_overflow_object}" --duration "${IO_OVERFLOW_DURATION}" --output json --no-io-profile-svg \
	> "${TOOL_OUT}" 2> "${TOOL_ERR}" &
io_overflow_profiler_pid=$!
io_overflow_profiler_start=$(process_start_time "${io_overflow_profiler_pid}" 2> /dev/null || true)
wait_for_iotracing_capture_ready "${io_overflow_profiler_pid}" "${io_overflow_profiler_start}" "${TOOL_ERR}" 10

printf 'overflow %s\n' "${IO_OVERFLOW_KEYS}" 1>&"${io_overflow_input_fd}"
IFS= read -r -t 10 -u "${io_overflow_output_fd}" io_overflow_workload || fatal "IO overflow workload did not finish"
printf '%s\n' "${io_overflow_workload}" > "${TOOL_WORK_DIR}/workload.json"
wait_until 15 0.1 process_exited "${io_overflow_profiler_pid}" ${io_overflow_profiler_start:+"${io_overflow_profiler_start}"} \
	|| fatal "IO overflow capture did not stop: $(< "${TOOL_ERR}")"
wait "${io_overflow_profiler_pid}" || fatal "IO overflow capture failed: $(< "${TOOL_ERR}")"
jq -e '.io_profile' "${TOOL_OUT}" > "${TOOL_WORK_DIR}/profile.json" \
	|| fatal "IO overflow capture did not produce a profile: $(< "${TOOL_ERR}")"
qualify_iotracing_overflow_workload "${TOOL_WORK_DIR}" "${IO_OVERFLOW_DURATION}" \
	|| skip "IO overflow count checks require the fixture to fit the capture window"
assert_iotracing_profile_overflow "${TOOL_WORK_DIR}" "${IO_OVERFLOW_CAPACITY}" true \
	|| fatal "invalid PID-scoped IO overflow profile: ${TOOL_WORK_DIR}"

assert_iotracing_overflow_warning || fatal "IO overflow attribution warning missing: ${TOOL_OUT}, ${TOOL_ERR}"

printf 'stop\n' 1>&"${io_overflow_input_fd}"
exec {io_overflow_input_fd}>&-
wait "${io_overflow_workload_pid}" || fatal "IO overflow workload failed"
exec {io_overflow_output_fd}<&-
