#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# One fixed capture, one joint-valued output. The workload reports actual file
# returns; phases before/after the cutoff never rely on periodic output.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile_assert.sh"
readonly IO_FIXTURE="${ROOT_DIR}/integration/testdata/test_io_profile.py"
readonly IO_ITERATIONS=64
readonly IO_EVERY=16
# Change comm to create more aggregation keys without relying on stack collisions.
readonly IO_AGGREGATE_CAPACITY=4096
readonly IO_OVERFLOW_KEYS=4200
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

io_cutoff_reached() {
	python3 -c 'import sys, time; sys.exit(int(time.monotonic() * 1000000000) < int(sys.argv[1]))' "$1"
}

run_io_case() (
	local name=$1 mode=$2 duration=$3 batches=$4
	local directory="${IO_WORK_DIR}/${name}" profiler_pid="" profiler_start="" input_fd output_fd target_pid target_start line status=0
	local -a sampling=(--io-stack-period "${IO_EVERY}") fixture_args=()
	if [[ ${name} == cutoff && -f ${IO_WORK_DIR}/blocked-read.so ]]; then
		fixture_args+=("${IO_WORK_DIR}/blocked-read.so")
	fi
	[[ ${mode} != io_time ]] || sampling=(--io-stack-period 1)
	trap '
		# cleanup_running_jobs excludes a collector stopped by the cutoff case.
		if [[ -n ${profiler_pid} && -n ${profiler_start} ]] && ! process_exited "${profiler_pid}" "${profiler_start}"; then
			kill -KILL "${profiler_pid}" 2> /dev/null || true
		fi
		cleanup_running_jobs
	' EXIT
	mkdir -p "${directory}"
	start_piped_process "${directory}/workload" python3 -u "${IO_FIXTURE}" \
		"${iotracing_profile_data}/${name}.data" "${fixture_args[@]}"
	target_pid=${PROCESS_PID}
	target_start=${PROCESS_START_TIME}
	input_fd=${PROCESS_INPUT_FD}
	output_fd=${PROCESS_OUTPUT_FD}
	printf '%s\n' "${target_pid}" > "${directory}/target.pid"
	assert_process_message "${output_fd}" "${directory}/workload.log" io-workload-ready
	local result_path="${directory}/report.json"
	local -a capture=(--bpf-path "${TOOL_BPF}" --max-process 512 --max-files-per-process 512)
	local -a output=(--output json)
	case ${name} in
	text)
		output=()
		result_path="${directory}/report.txt"
		;;
	svg-error)
		mkdir "${directory}/io-profile-read.svg"
		;;
	filtered)
		[[ ! -e /sys/dev/block/${IO_ABSENT_DEVICE} ]] \
			|| fatal "fixture device ${IO_ABSENT_DEVICE} is present"
		capture+=(--device "${IO_ABSENT_DEVICE}" --no-io-profile-svg)
		;;
	*)
		capture+=(--io-stack-mode "${mode}" "${sampling[@]}")
		if [[ ${name} == count ]]; then
			capture+=(--device "${IO_PROFILE_DEVICE}")
		elif [[ ${name} != cutoff ]]; then
			capture+=(--no-io-profile-svg)
		fi
		;;
	esac
	(
		cd "${directory}"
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
		if [[ ${name} == overflow ]]; then
			printf 'overflow %s\n' "${IO_OVERFLOW_KEYS}" 1>&"${input_fd}"
		elif [[ ${mode} == io_time ]]; then
			printf 'time-phase %s\n' "${batch}" 1>&"${input_fd}"
		else
			printf 'run %s %s\n' "${IO_ITERATIONS}" "${alternate}" 1>&"${input_fd}"
		fi
		IFS= read -r -t 10 -u "${output_fd}" line || fatal "IO workload did not finish"
		printf '%s\n' "${line}" >> "${directory}/workload.json"
		if [[ ${name} != overflow && -s ${result_path} ]]; then
			fatal "IO capture emitted data before its deadline"
		fi
	done
	if [[ ${name} == cutoff ]]; then
		local deadline_ns has_blocked_read=0
		# The first workload starts after the capture opens, so this bounds the BPF deadline.
		deadline_ns=$(jq -ser '.[0].started_ns' "${directory}/workload.json")
		deadline_ns=$((deadline_ns + duration * 1000000000))
		kill -STOP "${profiler_pid}"
		if ((${#fixture_args[@]} == 0)) || grep -q '^io-cutoff-unavailable ' "${directory}/workload.log"; then
			log_info "SKIP: cross-deadline read requires gcc and userfaultfd; testing entry after deadline"
		else
			printf 'blocked-read\n' 1>&"${input_fd}"
			assert_process_message "${output_fd}" "${directory}/workload.log" io-cutoff-blocked
			has_blocked_read=1
		fi
		wait_until "$((duration + 2))" 0.1 io_cutoff_reached "${deadline_ns}" \
			|| fatal "IO capture deadline did not elapse"
		if ((has_blocked_read)); then
			printf x 1>&"${input_fd}"
			IFS= read -r -t 10 -u "${output_fd}" line || fatal "cross-deadline read did not return"
			printf '%s\n' "${line}" > "${directory}/crossed-read.json"
		fi
		printf 'run %s\n' "${IO_ITERATIONS}" 1>&"${input_fd}"
		IFS= read -r -t 10 -u "${output_fd}" line || fatal "late IO workload did not finish"
		printf '%s\n' "${line}" > "${directory}/late-workload.json"
		jq -e --argjson deadline "${deadline_ns}" '.started_ns >= $deadline' "${directory}/late-workload.json" > /dev/null \
			|| fatal "late IO workload started before the deadline: ${directory}"
		# A signal pending when the process resumes must still keep the completed profile.
		kill -INT "${profiler_pid}"
		kill -CONT "${profiler_pid}"
	fi
	if [[ ${name} == cancel ]]; then kill -INT "${profiler_pid}"; fi
	wait_until 15 0.1 process_exited "${profiler_pid}" ${profiler_start:+"${profiler_start}"} \
		|| fatal "IO capture did not stop: $(< "${directory}/profiler.err")"
	wait "${profiler_pid}" || status=$?
	profiler_pid=""
	assert_eq "${status}" 0 "IO capture exit" || fatal "IO capture failed: $(< "${directory}/profiler.err")"
	case ${name} in
	text | count | cutoff)
		assert_io_svg_direction "${directory}/io-profile-read.svg" READ WRITE \
			|| fatal "invalid read SVG: ${directory}"
		assert_io_svg_direction "${directory}/io-profile-write.svg" WRITE READ \
			|| fatal "invalid write SVG: ${directory}"
		;;
	svg-error)
		assert_io_svg_direction "${directory}/io-profile-write.svg" WRITE READ \
			|| fatal "invalid write SVG: ${directory}"
		grep -Fq 'iotracing: IO profile error: publish IO profile SVG "io-profile-read.svg":' "${directory}/profiler.err" \
			|| fatal "read SVG export failure was not reported on stderr: ${directory}"
		;;
	*)
		if [[ -e ${directory}/io-profile-read.svg || -e ${directory}/io-profile-write.svg ]]; then
			fatal "${name} unexpectedly wrote an IO flame graph"
		fi
		;;
	esac
	if [[ ${name} == text ]]; then
		assert_io_text_report "${result_path}" "${target_pid}" \
			|| fatal "invalid text IO report: ${directory}"
	elif [[ ${name} == filtered ]]; then
		assert_io_filtered_report "${result_path}" || fatal "invalid device-filtered IO report: ${directory}"
	elif [[ ${name} == cancel ]]; then
		assert_io_legacy_report "${result_path}" "${target_pid}" "${name}" \
			|| fatal "invalid legacy IO report: ${directory}"
	else
		case ${name} in
		count | svg-error)
			assert_io_legacy_report "${result_path}" "${target_pid}" "${name}" \
				|| fatal "invalid legacy IO report: ${directory}"
			;;
		esac
		jq -e '.io_profile' "${result_path}" > "${directory}/profile.json"
		if [[ ${mode} == io_time ]]; then
			jq -se '
				length == 4
				and .[2].started_ns - .[0].finished_ns >= 500000000
				and .[2].finished_ns - .[0].started_ns < 1000000000
				and .[3].started_ns - .[0].finished_ns >= 1000000000
			' "${directory}/workload.json" > /dev/null || fatal "time sampling fixture missed its timing window: ${directory}"
		fi
		case ${name} in
		overflow)
			if qualify_iotracing_overflow_workload "${directory}" "${duration}"; then
				assert_iotracing_profile_overflow "${directory}" "${IO_AGGREGATE_CAPACITY}" false \
					|| fatal "invalid host-wide IO overflow profile: ${directory}"
			else
				log_info "SKIP: host-wide IO overflow count checks require the fixture to fit the capture window"
			fi
			;;
		*)
			assert_io_json "${directory}" "${mode}" "${duration}" \
				|| fatal "invalid IO profile: ${directory}"
			;;
		esac
		if [[ ${name} == cutoff ]]; then
			assert_io_crossed_cutoff "${directory}" "${result_path}" || fatal "invalid cross-deadline read: ${directory}"
		fi
	fi
	assert_process_alive "${target_pid}" "${target_start}" "IO target during symbol resolution"
	printf 'stop\n' 1>&"${input_fd}"
	exec {input_fd}>&-
	wait "${target_pid}" || fatal "IO workload failed"
	exec {output_fd}<&-
)

run_io_symbol_case() (
	local fixture="${IO_WORK_DIR}/io-symbol-probe" data="${iotracing_profile_data}/exited.data"
	local profiler_pid profiler_start target_pid target_start exited

	trap cleanup_running_jobs EXIT
	compile_user_fixture "${ROOT_DIR}/integration/testdata/test_io_profile_symbols.c" "${fixture}"
	"${TOOL_BIN}" --bpf-path "${TOOL_BPF}" --device "${IO_PROFILE_DEVICE}" --duration 4 --output json \
		--no-io-profile-svg > "${fixture}.json" 2> "${fixture}.stderr" &
	profiler_pid=$!
	profiler_start=$(process_start_time "${profiler_pid}" 2> /dev/null) || profiler_start=""
	wait_for_iotracing_capture_ready "${profiler_pid}" "${profiler_start}" "${fixture}.stderr"

	"${fixture}" "${data}" > "${fixture}.log" 2>&1 &
	target_pid=$!
	target_start=$(process_start_time "${target_pid}" 2> /dev/null) || target_start=""
	wait_until 10 0.05 process_exited "${target_pid}" ${target_start:+"${target_start}"} \
		|| fatal "short-lived IO workload did not stop: ${fixture}.log"
	wait "${target_pid}" || fatal "short-lived IO workload failed: ${fixture}.log"
	exited=$(date +%s%N)

	wait_until 15 0.1 process_exited "${profiler_pid}" ${profiler_start:+"${profiler_start}"} \
		|| fatal "IO symbol capture did not stop: $(< "${fixture}.stderr")"
	wait "${profiler_pid}" || fatal "IO symbol capture failed: $(< "${fixture}.stderr")"
	assert_io_exited_process_stack "${fixture}.json" "${target_pid}" "${exited}" \
		|| fatal "invalid IO stack for exited PID ${target_pid}: ${fixture}.json"
)

run_io_case count io_count 1 2
run_io_case time io_time 2 4
run_io_case cutoff io_count 2 1
run_io_case overflow io_count 2 1
run_io_case cancel io_count 30 1
run_io_case text io_count 1 1
run_io_case svg-error io_count 1 1
run_io_case filtered io_count 1 1
if command -v gcc > /dev/null 2>&1; then
	run_io_symbol_case
fi

if [[ -n ${HUATUO_IO_ARTIFACT_DIR:-} ]]; then
	mkdir -p "${HUATUO_IO_ARTIFACT_DIR}"
	cp -a "${IO_WORK_DIR}" "${HUATUO_IO_ARTIFACT_DIR}/"
fi
