#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# One skipped return must not suppress subsequent IO on the same fixture thread.
# A separate runner case keeps this regression independent of overflow timing.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"

readonly IO_RETURN_DURATION=2
require_commands python3 jq clang findmnt timeout
bpf_tool_setup iotracing iotracing iotracing-missed-return
trap 'cleanup_running_jobs; cleanup_iotracing_profile_data' EXIT
prepare_iotracing_profile_data

assert_iotracing_return_recovery() {
	local directory=$1 warning pending_warning reported
	warning="(${IOTRACING_STACK_MAP_WARNING}[.] )?IO profile missed file IO returns before the next operation on the same thread [(]count=1[)]"
	# A missed return in a different stack slot remains pending at cutoff.
	pending_warning="(${IOTRACING_STACK_MAP_WARNING}[.] )?${IOTRACING_UNMATCHED_IO_WARNING}"
	jq -e --arg pid "$(< "${directory}/target.pid")" --arg warning "${warning}" \
		--arg pending_warning "${pending_warning}" --slurpfile workload "${directory}/workload.json" '
	.io_profile.profile as $p |
	[$p.sample[]? | . as $sample |
		([$sample.label[]? | {key:$p.string_table[.key],value:$p.string_table[.str]}] | from_entries) as $labels |
		{pid:$labels.pid, comm:$labels.comm, direction:$labels.direction, outcome:$labels.result,
			bytes:.value[0], count:.value[1], duration:.value[2]}] as $rows |
	$workload[0] as $w |
	(.io_profile_error | strings) as $error
	| ($error | test("\\A" + $warning + "\\z")) as $reused_slot
	| ($error | test("\\A" + $pending_warning + "\\z") and contains("IO profile has 1 threads")) as $pending_slot
	| (.io_profile.dropped_samples.collection // 0) as $dropped
	| (($reused_slot and $dropped == 1) or ($pending_slot and $dropped == 0))
	and ($w.count == 3 and $w.bytes == 57 and $w.zero_bytes == 0)
	and ($rows | map([.comm, .bytes, .count]) | sort) == [["io-1", 19, 1], ["io-2", 0, 1], ["io-2", 19, 1]]
	and all($rows[]; .pid == $pid and .direction == "write" and .outcome == "success" and .duration > 0)
	and ($rows | map(.duration) | add) <= ($w.finished_ns - $w.started_ns)
	and has("process_file_io_stats") and has("io_schedule_timeout_stacks")
	' "${directory}/iotracing.out" > /dev/null || {
		log_error "missing return did not recover later IO or report one loss: ${directory}"
		return 1
	}
	reported=$(jq -er '.io_profile_error' "${directory}/iotracing.out") || return 1
	grep -Fqx "iotracing: IO profile error: ${reported}" "${directory}/iotracing.err" || {
		log_error "missing-return JSON warning was not emitted on stderr: ${directory}"
		return 1
	}
	# Each warning has its own SVG line. A stack-map warning may precede the missed return.
	grep -Fq ">${reported##*. }</text>" "${directory}/io-profile-write.svg" || {
		log_error "write SVG does not match the missing-return warning in JSON: ${directory}"
		return 1
	}
	local totals_text='operations with observed returns only'
	if jq -e '(.io_profile.dropped_samples.collection // 0) > 0' "${directory}/iotracing.out" > /dev/null; then
		totals_text='totals and mean latencies describe retained operations only'
	fi
	grep -Fq "${totals_text}" "${directory}/io-profile-write.svg" || {
		log_error "missing-return numeric completeness message was not included in the write SVG: ${directory}"
		return 1
	}
}

io_return_directory="${TOOL_WORK_DIR}"
start_piped_process "${io_return_directory}/workload" python3 -u \
	"${ROOT_DIR}/integration/testdata/test_io_profile.py" "${iotracing_profile_data}/missing-return.data"
io_return_workload_pid=${PROCESS_PID}
io_return_input_fd=${PROCESS_INPUT_FD}
io_return_output_fd=${PROCESS_OUTPUT_FD}
printf '%s\n' "${io_return_workload_pid}" > "${io_return_directory}/target.pid"
assert_process_message "${io_return_output_fd}" "${io_return_directory}/workload.log" io-workload-ready

io_return_object="${io_return_directory}/iotracing.o"
compile_bpf_fixture "${ROOT_DIR}/integration/testdata/test_iotracing_profile_overflow.bpf.c" \
	"${io_return_object}" "-DIO_FIXTURE_TGID=${io_return_workload_pid} -DIO_FIXTURE_SKIP_FIRST_RETURN"
io_return_device=$(findmnt -n -o MAJ:MIN --target "${iotracing_profile_data}") \
	|| fatal "cannot find device for IO return workload: ${iotracing_profile_data}"
qualify_iotracing_profile_bpf "${TOOL_BIN}" "${io_return_object}" "${io_return_device}" "${io_return_directory}/qualification"
(
	cd "${io_return_directory}"
	exec "${TOOL_BIN}" --bpf-path "${io_return_object}" --duration "${IO_RETURN_DURATION}" --output json
) > "${io_return_directory}/iotracing.out" 2> "${io_return_directory}/iotracing.err" &
io_return_profiler_pid=$!
io_return_profiler_start=$(process_start_time "${io_return_profiler_pid}" 2> /dev/null || true)
wait_for_iotracing_capture_ready "${io_return_profiler_pid}" "${io_return_profiler_start}" \
	"${io_return_directory}/iotracing.err" 10

# The first return is skipped; the two later writes and zero-byte call must remain.
printf 'overflow 3\n' 1>&"${io_return_input_fd}"
IFS= read -r -t 10 -u "${io_return_output_fd}" io_return_workload || fatal "IO return workload did not finish"
printf '%s\n' "${io_return_workload}" > "${io_return_directory}/workload.json"
wait_until 15 0.1 process_exited "${io_return_profiler_pid}" ${io_return_profiler_start:+"${io_return_profiler_start}"} \
	|| fatal "IO return capture did not stop: $(< "${io_return_directory}/iotracing.err")"
wait "${io_return_profiler_pid}" || fatal "IO return capture failed: $(< "${io_return_directory}/iotracing.err")"
jq -e '.io_profile' "${io_return_directory}/iotracing.out" > "${io_return_directory}/profile.json" \
	|| fatal "IO return capture did not produce a profile: $(< "${io_return_directory}/iotracing.err")"
qualify_iotracing_overflow_workload "${io_return_directory}" "${IO_RETURN_DURATION}" \
	|| skip "IO return count checks require the fixture to fit the capture window"
assert_iotracing_return_recovery "${io_return_directory}" \
	|| fatal "invalid PID-scoped IO return recovery: ${io_return_directory}"

printf 'stop\n' 1>&"${io_return_input_fd}"
exec {io_return_input_fd}>&-
wait "${io_return_workload_pid}" || fatal "IO return workload failed"
exec {io_return_output_fd}<&-
