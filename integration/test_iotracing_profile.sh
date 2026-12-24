#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# A timer or SIGINT finishes the diagnostic and the multi-column profile.
# A read still blocked at detachment must not trigger a missed-return warning.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile_assert.sh"
readonly IO_FIXTURE="${ROOT_DIR}/integration/testdata/test_io_profile.py"
readonly IO_ITERATIONS=64
readonly IO_EVERY=16
readonly IO_ABSENT_DEVICE=4095:1048575
require_commands python3 jq setsid findmnt timeout
bpf_tool_setup iotracing iotracing iotracing-profile
readonly IO_WORK_DIR=${TOOL_WORK_DIR}
trap 'cleanup_running_jobs; cleanup_iotracing_profile_data' EXIT
prepare_iotracing_profile_data
IO_PROFILE_DEVICE=$(findmnt -n -o MAJ:MIN --target "${iotracing_profile_data}") \
	|| fatal "cannot determine IO profile test device: ${iotracing_profile_data}"
readonly IO_PROFILE_DEVICE
qualify_iotracing_profile_bpf "${TOOL_BIN}" "${TOOL_BPF}" "${IO_PROFILE_DEVICE}" "${IO_WORK_DIR}/xfs-qualification"
if command -v gcc > /dev/null 2>&1; then
	compile_user_fixture "${ROOT_DIR}/integration/testdata/test_io_profile_blocked_read.c" \
		"${IO_WORK_DIR}/blocked-read.so" -shared -fPIC -pthread
fi

run_io_workload() {
	local name=$1 directory=$2 input_fd=$3 output_fd=$4 batches=1 line
	case ${name} in
	count)
		printf 'run %s %s\nrun %s\n' "${IO_ITERATIONS}" "${IO_EVERY}" "${IO_ITERATIONS}" 1>&"${input_fd}"
		batches=2
		;;
	time)
		printf 'time-phases\n' 1>&"${input_fd}"
		batches=4
		;;
	thread-*) printf 'thread-writes\n' 1>&"${input_fd}" ;;
	*) printf 'run %s\n' "${IO_ITERATIONS}" 1>&"${input_fd}" ;;
	esac
	while ((batches > 0)); do
		IFS= read -r -t 10 -u "${output_fd}" line || fatal "IO workload did not finish: ${directory}"
		printf '%s\n' "${line}" >> "${directory}/workload.json"
		batches=$((batches - 1))
	done
}

check_io_case() {
	local name=$1 directory=$2 pid=$3 report=$4 unit
	if [[ ${name} == text ]]; then
		assert_io_text_report "${report}" "${pid}" || fatal "invalid text IO report: ${directory}"
	else
		assert_io_diagnostics "${report}" || fatal "invalid standalone diagnostic JSON: ${directory}"
	fi
	case ${name} in
	cancel | count | svg-error)
		assert_io_legacy_report "${report}" "${pid}" "${name}" || fatal "invalid legacy IO report: ${directory}"
		;;
	filtered)
		assert_io_filtered_report "${report}" || fatal "invalid device-filtered IO report: ${directory}"
		;;
	esac
	case ${name} in
	cancel | filtered)
		if compgen -G "${directory}/*.svg" > /dev/null; then
			fatal "${name} unexpectedly wrote an IO flame graph"
		fi
		return
		;;
	svg-error)
		grep -Fq 'iotracing: IO profile error: open output' "${directory}/profiler.err" \
			|| fatal "SVG export failure was not reported on stderr: ${directory}"
		return
		;;
	esac
	local -a graphs=("${directory}"/flamegraph_*.svg)
	((${#graphs[@]} == 2)) || fatal "expected exactly two IO flame graphs in ${directory}"
	for unit in bytes 'mean latency (ns)'; do
		assert_io_svg_directions "${directory}" "${unit}" || fatal "invalid IO SVG: ${directory}"
	done
	case ${name} in
	text) return ;;
	time)
		jq -se '
			length == 4
			and .[2].started_ns - .[0].finished_ns >= 500000000
			and .[2].finished_ns - .[0].started_ns < 1000000000
			and .[3].started_ns - .[0].finished_ns >= 1000000000
		' "${directory}/workload.json" > /dev/null || fatal "time sampling fixture missed its timing window: ${directory}"
		;;
	thread-*)
		jq -e '
			.write_cpus as $cpu |
			($cpu | length == 3 and all(.[]; type == "number" and . >= 0))
			and $cpu[0] == $cpu[1]
			and ((.available_cpus == 1 and $cpu[0] == $cpu[2])
				or (.available_cpus > 1 and $cpu[0] != $cpu[2]))
		' "${directory}/workload.json" > /dev/null || fatal "unexpected writer CPUs: ${directory}/workload.json"
		if jq -e '.available_cpus == 1' "${directory}/workload.json" > /dev/null; then
			log_info "SKIP: ${name} CPU migration requires two allowed CPUs; thread isolation passed"
		fi
		;;
	esac
	assert_io_sampled_writes "${directory}" "${name}" || fatal "invalid IO bytes or stacks: ${directory}"
}

run_io_case() (
	local name=$1 duration=$2
	shift 2
	local directory="${IO_WORK_DIR}/${name}" profiler_pid profiler_start input_fd output_fd target_pid target_start
	local -a fixture_args=() output=(--output-format json)
	if [[ ${name} == cutoff && -f ${IO_WORK_DIR}/blocked-read.so ]]; then
		fixture_args+=("${IO_WORK_DIR}/blocked-read.so")
	fi
	trap cleanup_running_jobs EXIT
	mkdir -p "${directory}"
	start_piped_process "${directory}/workload" python3 -u "${IO_FIXTURE}" \
		"${iotracing_profile_data}/${name}.data" "${fixture_args[@]}"
	target_pid=${PROCESS_PID}
	target_start=${PROCESS_START_TIME}
	input_fd=${PROCESS_INPUT_FD}
	output_fd=${PROCESS_OUTPUT_FD}
	printf '%s\n' "${target_pid}" > "${directory}/target.pid"
	assert_process_message "${output_fd}" "${directory}/workload.log" io-workload-ready
	local result_path="${directory}/report.json" object="${TOOL_BPF}"
	case ${name} in
	text)
		output=()
		result_path="${directory}/report.txt"
		;;
	svg-error) mkdir "${directory}/output" ;;
	filtered)
		[[ ! -e /sys/dev/block/${IO_ABSENT_DEVICE} ]] || fatal "fixture device ${IO_ABSENT_DEVICE} is present"
		;;
	count | time | cutoff | thread-*)
		# Keep background IO out of the exact byte and stack assertions.
		object="${directory}/iotracing.o"
		compile_bpf_fixture "${ROOT_DIR}/integration/testdata/test_iotracing_profile_overflow.bpf.c" \
			"${object}" "-DIO_FIXTURE_TGID=${target_pid}"
		;;
	esac
	(
		cd "${directory}"
		if [[ ${name} == svg-error ]]; then
			# A removed working directory rejects file creation even as root.
			cd output
			rmdir "${directory}/output"
		fi
		exec "${TOOL_BIN}" --bpf-path "${object}" --max-process 512 --max-files-per-process 512 \
			--duration "${duration}" "${output[@]}" "$@"
	) > "${result_path}" 2> "${directory}/profiler.err" &
	profiler_pid=$!
	profiler_start=$(process_start_time "${profiler_pid}" 2> /dev/null) || profiler_start=""
	wait_for_iotracing_capture_ready "${profiler_pid}" "${profiler_start}" "${directory}/profiler.err"
	run_io_workload "${name}" "${directory}" "${input_fd}" "${output_fd}"
	[[ ! -s ${result_path} ]] || fatal "IO capture emitted data before workload completion"

	local has_blocked_read=0
	if [[ ${name} == cutoff ]]; then
		if ((${#fixture_args[@]} == 0)) || grep -q '^io-cutoff-unavailable ' "${directory}/workload.log"; then
			log_info "SKIP: read across detachment requires gcc and userfaultfd"
		else
			printf 'blocked-read\n' 1>&"${input_fd}"
			assert_process_message "${output_fd}" "${directory}/workload.log" io-cutoff-blocked
			has_blocked_read=1
		fi
	fi
	if [[ ${name} == cancel || ${name} == cutoff ]]; then
		stop_iotracing_after_workload "${profiler_pid}" "${profiler_start}" "${directory}/profiler.err"
	else
		wait_until 15 0.1 process_exited "${profiler_pid}" ${profiler_start:+"${profiler_start}"} \
			|| fatal "IO capture did not stop: $(< "${directory}/profiler.err")"
		wait "${profiler_pid}" || fatal "IO capture failed: $(< "${directory}/profiler.err")"
	fi
	if ((has_blocked_read)); then
		local line
		printf x 1>&"${input_fd}"
		IFS= read -r -t 10 -u "${output_fd}" line || fatal "blocked IO did not return after detachment"
		printf '%s\n' "${line}" > "${directory}/crossed-read.json"
		assert_io_crossed_cutoff "${directory}" || fatal "invalid cross-deadline read: ${directory}"
	fi
	check_io_case "${name}" "${directory}" "${target_pid}" "${result_path}"
	assert_process_alive "${target_pid}" "${target_start}" "IO target during symbol resolution"
	printf 'stop\n' 1>&"${input_fd}"
	exec {input_fd}>&-
	wait "${target_pid}" || fatal "IO workload failed"
	exec {output_fd}<&-
)

run_io_case cancel "${IOTRACING_WORKLOAD_TIMEOUT}" --no-io-profile-svg
run_io_case text 1
run_io_case svg-error 1
run_io_case filtered 1 --device "${IO_ABSENT_DEVICE}"

# Keep the production-object cases runnable without the fixture compiler.
require_commands clang "${ROOT_DIR}/build/clang.sh"
run_io_case cutoff "${IOTRACING_WORKLOAD_TIMEOUT}" --io-stack-period "${IO_EVERY}"
run_io_case count 1 --io-stack-mode io_count --io-stack-period "${IO_EVERY}" --device "${IO_PROFILE_DEVICE}"
run_io_case time 2 --io-stack-mode io_time --io-stack-period 1
run_io_case thread-count 1 --io-stack-mode io_count --io-stack-period "${IO_EVERY}"
run_io_case thread-time 1 --io-stack-mode io_time --io-stack-period 1
