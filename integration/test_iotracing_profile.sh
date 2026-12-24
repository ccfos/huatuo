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

run_io_case() (
	local name=$1 mode=$2 duration=$3 batches=$4
	local directory="${IO_WORK_DIR}/${name}" profiler_pid="" profiler_start="" input_fd output_fd target_pid target_start line status=0
	local -a sampling=(--io-stack-period "${IO_EVERY}") fixture_args=()
	if [[ ${name} == cutoff && -f ${IO_WORK_DIR}/blocked-read.so ]]; then
		fixture_args+=("${IO_WORK_DIR}/blocked-read.so")
	fi
	[[ ${mode} != io_time ]] || sampling=(--io-stack-period 1)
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
	# Sampling and cutoff checks need an isolated writer. Keep unrelated writers
	# out of their SVGs, while the other cases use the production object.
	if [[ ${name} == count || ${name} == time || ${name} == cutoff || ${name} == thread-* ]]; then
		object="${directory}/iotracing.o"
		compile_bpf_fixture "${ROOT_DIR}/integration/testdata/test_iotracing_profile_overflow.bpf.c" \
			"${object}" "-DIO_FIXTURE_TGID=${target_pid}"
	fi
	local -a capture=(--bpf-path "${object}" --max-process 512 --max-files-per-process 512)
	local -a output=(--output json)
	case ${name} in
	text)
		output=()
		result_path="${directory}/report.txt"
		;;
	svg-error)
		mkdir "${directory}/output"
		;;
	filtered)
		[[ ! -e /sys/dev/block/${IO_ABSENT_DEVICE} ]] \
			|| fatal "fixture device ${IO_ABSENT_DEVICE} is present"
		capture+=(--device "${IO_ABSENT_DEVICE}")
		;;
	*)
		capture+=(--io-stack-mode "${mode}" "${sampling[@]}")
		if [[ ${name} == count ]]; then
			capture+=(--device "${IO_PROFILE_DEVICE}")
		elif [[ ${name} == cancel ]]; then
			capture+=(--no-io-profile-svg)
		fi
		;;
	esac
	(
		cd "${directory}"
		if [[ ${name} == svg-error ]]; then
			# A removed working directory rejects file creation even as root.
			cd output
			rmdir "${directory}/output"
		fi
		exec "${TOOL_BIN}" "${capture[@]}" --duration "${duration}" "${output[@]}"
	) > "${result_path}" 2> "${directory}/profiler.err" &
	profiler_pid=$!
	profiler_start=$(process_start_time "${profiler_pid}" 2> /dev/null) || profiler_start=""
	wait_for_iotracing_capture_ready "${profiler_pid}" "${profiler_start}" "${directory}/profiler.err"
	for ((batch = 0; batch < batches; batch++)); do
		if [[ ${mode} == io_time && ${batch} -gt 0 ]]; then
			local offset
			case ${batch} in
			1) offset=150000000 ;;
			2) offset=600000000 ;;
			3) offset=1200000000 ;;
			esac
			printf 'wait %s\n' "$(jq -sr --argjson offset "${offset}" '.[0].finished_ns + $offset' "${directory}/workload.json")" 1>&"${input_fd}"
			assert_process_message "${output_fd}" "${directory}/workload.log" io-wait-complete
		fi
		local alternate=-1
		if [[ ${name} == count && ${batch} == 0 ]]; then
			alternate=${IO_EVERY}
		fi
		if [[ ${name} == thread-* ]]; then
			printf 'thread-writes\n' 1>&"${input_fd}"
		elif [[ ${mode} == io_time ]]; then
			printf 'time-phase %s\n' "${batch}" 1>&"${input_fd}"
		else
			printf 'run %s %s\n' "${IO_ITERATIONS}" "${alternate}" 1>&"${input_fd}"
		fi
		IFS= read -r -t 10 -u "${output_fd}" line || fatal "IO workload did not finish"
		printf '%s\n' "${line}" >> "${directory}/workload.json"
		if [[ -s ${result_path} ]]; then
			fatal "IO capture emitted data before its deadline"
		fi
	done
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
	if [[ ${name} == cancel ]]; then
		stop_iotracing_after_workload "${profiler_pid}" "${profiler_start}" "${directory}/profiler.err"
	else
		wait_until 15 0.1 process_exited "${profiler_pid}" ${profiler_start:+"${profiler_start}"} \
			|| fatal "IO capture did not stop: $(< "${directory}/profiler.err")"
		wait "${profiler_pid}" || status=$?
	fi
	if ((has_blocked_read)); then
		printf x 1>&"${input_fd}"
		IFS= read -r -t 10 -u "${output_fd}" line || fatal "blocked IO did not return after detachment"
		printf '%s\n' "${line}" > "${directory}/crossed-read.json"
	fi
	assert_eq "${status}" 0 "IO capture exit" || fatal "IO capture failed: $(< "${directory}/profiler.err")"
	case ${name} in
	text | count | cutoff | time | thread-*)
		local -a graphs=("${directory}"/flamegraph_*.svg)
		((${#graphs[@]} == 2)) || fatal "expected exactly two IO flame graphs in ${directory}"
		for unit in bytes 'mean latency (ns)'; do
			assert_io_svg_directions "${directory}" "${unit}" || fatal "invalid IO SVG: ${directory}"
		done
		;;
	svg-error)
		grep -Fq 'iotracing: IO profile error: open profiling output' "${directory}/profiler.err" \
			|| fatal "SVG export failure was not reported on stderr: ${directory}"
		;;
	*)
		if compgen -G "${directory}/*.svg" > /dev/null; then
			fatal "${name} unexpectedly wrote an IO flame graph"
		fi
		;;
	esac
	if [[ ${name} != text ]]; then
		assert_io_diagnostics "${result_path}" || fatal "invalid standalone diagnostic JSON: ${directory}"
	fi
	if [[ ${name} == text ]]; then
		assert_io_text_report "${result_path}" "${target_pid}" \
			|| fatal "invalid text IO report: ${directory}"
	elif [[ ${name} == filtered ]]; then
		assert_io_filtered_report "${result_path}" || fatal "invalid device-filtered IO report: ${directory}"
	else
		case ${name} in
		count | svg-error | cancel)
			assert_io_legacy_report "${result_path}" "${target_pid}" "${name}" \
				|| fatal "invalid legacy IO report: ${directory}"
			;;
		esac
		if [[ ${name} == time ]]; then
			jq -se '
				length == 4
				and .[2].started_ns - .[0].finished_ns >= 500000000
				and .[2].finished_ns - .[0].started_ns < 1000000000
				and .[3].started_ns - .[0].finished_ns >= 1000000000
			' "${directory}/workload.json" > /dev/null || fatal "time sampling fixture missed its timing window: ${directory}"
		fi
		if [[ ${name} == count || ${name} == time || ${name} == cutoff || ${name} == thread-* ]]; then
			assert_io_sampled_writes "${directory}" "${mode}" || fatal "invalid IO bytes or stacks: ${directory}"
		fi
		if [[ ${name} == cutoff ]]; then
			assert_io_crossed_cutoff "${directory}" || fatal "invalid cross-deadline read: ${directory}"
		fi
	fi
	assert_process_alive "${target_pid}" "${target_start}" "IO target during symbol resolution"
	printf 'stop\n' 1>&"${input_fd}"
	exec {input_fd}>&-
	wait "${target_pid}" || fatal "IO workload failed"
	exec {output_fd}<&-
)

run_io_case cancel io_count 30 1
run_io_case text io_count 1 1
run_io_case svg-error io_count 1 1
run_io_case filtered io_count 1 1

# Keep the production-object cases runnable without the fixture compiler.
require_commands clang "${ROOT_DIR}/build/clang.sh"
run_io_case cutoff io_count 2 1
run_io_case count io_count 1 2
run_io_case time io_time 2 4
run_io_case thread-count io_count 1 1
run_io_case thread-time io_time 1 1
