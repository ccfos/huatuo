#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
#
# Authors:
# Tonghao Zhang <tonghao@bamaicloud.com>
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

readonly IOTRACING_STACK_MAP_WARNING='IO profile stack or sampling map rejected [1-9][0-9]* samples due to hash collisions or unavailable entries, leaving affected IO under unknown user stacks'
readonly IOTRACING_MISSED_RETURN_WARNING='IO profile missed file IO returns before the next operation on the same thread [(]count=[1-9][0-9]*[)]'
readonly IOTRACING_OVERFLOW_WARNING='IO profile aggregation overflow: [1-9][0-9]* successful operations omitted'
readonly IOTRACING_COLLECTION_DROP_WARNING='IO profile could not account for [1-9][0-9]* operations during collection'
readonly IOTRACING_PROFILE_WARNING_ITEM="(${IOTRACING_STACK_MAP_WARNING}|${IOTRACING_COLLECTION_DROP_WARNING}|${IOTRACING_MISSED_RETURN_WARNING}|${IOTRACING_OVERFLOW_WARNING})"
readonly IOTRACING_PROFILE_WARNING="${IOTRACING_PROFILE_WARNING_ITEM}([.] ${IOTRACING_PROFILE_WARNING_ITEM})*"

# Leave time for readiness, the workload reply and shutdown. The fixture stops the trace.
readonly IOTRACING_WORKLOAD_TIMEOUT=60

iotracing_profile_data=""
iotracing_profile_uses_test_disk=false

# The runner directory can be tmpfs even when the built tools reside on disk.
prepare_iotracing_profile_data() {
	local base filesystem
	# PID_NS_INIT_INO identifies the namespace used by BPF TGIDs, even outside containers.
	[[ $(stat -Lc %i /proc/self/ns/pid) == $((0xEFFFFFFC)) ]] \
		|| skip "IO writer PID checks require the host PID namespace"
	require_commands findmnt
	for base in "${HUATUO_BAMAI_TEST_TMPDIR}" "${ROOT_DIR}/_output"; do
		filesystem=$(findmnt -n -o FSTYPE --target "${base}")
		case ${filesystem} in
		ext4 | xfs)
			iotracing_profile_data=$(mktemp -d "${base}/iotracing-data.XXXXXX")
			log_info "IO profile workload filesystem: ${filesystem} (${iotracing_profile_data})"
			return
			;;
		esac
	done
	source "${ROOT_DIR}/integration/lib_io.sh"
	iotracing_profile_uses_test_disk=true
	io_test_prepare_storage ext4
	iotracing_profile_data=$(mktemp -d "${io_test_storage_dir}/iotracing-data.XXXXXX")
}

cleanup_iotracing_profile_data() {
	local status=0
	if [[ -n ${iotracing_profile_data:-} ]]; then
		rm -rf -- "${iotracing_profile_data}" || status=1
	fi
	if [[ ${iotracing_profile_uses_test_disk} == true ]]; then
		io_test_cleanup_disks || status=1
	fi
	return "${status}"
}

# The report includes detachment time, when BPF no longer accepts file IO.
# Send SIGINT only after the fixture has acknowledged its last operation.
stop_iotracing_after_workload() {
	local pid=$1 start=$2 stderr=$3
	assert_process_alive "${pid}" "${start}" "IO collector before SIGINT" \
		|| fatal "IO collector exited before workload completion: $(< "${stderr}")"
	assert_process_shutdown_by_pid "${pid}" 15 INT \
		|| fatal "IO collector failed to stop after workload completion: $(< "${stderr}")"
}

# iotracing attaches probes for any loaded XFS module, even on an ext4 workload.
qualify_iotracing_profile_bpf() {
	local binary=$1 object=$2 device=$3 evidence=$4 status=0
	grep -qw xfs /proc/filesystems || return 0
	(
		# The IO library initializes test-disk ownership state when sourced.
		if ! declare -F io_test_xfs_available > /dev/null; then
			source "${ROOT_DIR}/integration/lib_io.sh"
		fi
		io_test_xfs_available "${binary}" "${object}" "${device}" "${evidence}"
	) || status=$?
	if ((status == 77)); then
		skip "XFS module-symbol probe attachment is unavailable: $(< "${evidence}/xfs-cli.err")"
	fi
	((status == 0)) || fatal "IO profile probe qualification failed: $(< "${evidence}/xfs-cli.err")"
}

iotracing_capture_ready_or_exited() {
	local pid=$1 start=$2 stderr=$3
	[[ -f ${stderr} ]] && grep -Fq 'iotracing: capture ready' "${stderr}" && return 0
	process_exited "${pid}" ${start:+"${start}"}
}

wait_for_iotracing_capture_ready() {
	local pid=$1 start=$2 stderr=$3 timeout=${4:-20} status=0
	wait_until "${timeout}" 0.1 iotracing_capture_ready_or_exited "${pid}" "${start}" "${stderr}" \
		|| fatal "IO capture did not become ready: $(< "${stderr}")"
	if ! grep -Fq 'iotracing: capture ready' "${stderr}"; then
		wait "${pid}" || status=$?
		fatal "IO capture exited before ready (status ${status}): $(< "${stderr}")"
	fi
}

stop_iotracing_profile_fixture() {
	local pid=$1 status=0
	stop_and_wait_by_pid "${pid}" 5 || status=$?
	if ((status != 0 && status != 143)); then
		log_error "IO fixture PID ${pid} stopped with status ${status}"
		return 1
	fi
}

# Isolate the writer for exact overflow and missed-return accounting.
run_iotracing_profile_writes() {
	local keys=$1 extra_flags=$2 object="${TOOL_WORK_DIR}/iotracing.o"
	local pid input output device profiler start workload
	shift 2

	start_piped_process "${TOOL_WORK_DIR}/workload" python3 -u \
		"${ROOT_DIR}/integration/testdata/test_io_profile.py" "${iotracing_profile_data}/writes.data"
	pid=${PROCESS_PID}
	input=${PROCESS_INPUT_FD}
	output=${PROCESS_OUTPUT_FD}
	printf '%s\n' "${pid}" > "${TOOL_WORK_DIR}/target.pid"
	assert_process_message "${output}" "${TOOL_WORK_DIR}/workload.log" io-workload-ready

	compile_bpf_fixture "${ROOT_DIR}/integration/testdata/test_iotracing_profile_overflow.bpf.c" \
		"${object}" "-DIO_FIXTURE_TGID=${pid} ${extra_flags}"
	device=$(findmnt -n -o MAJ:MIN --target "${iotracing_profile_data}") \
		|| fatal "cannot identify the IO fixture device: ${iotracing_profile_data}"
	qualify_iotracing_profile_bpf "${TOOL_BIN}" "${object}" "${device}" "${TOOL_WORK_DIR}/qualification"
	(
		cd "${TOOL_WORK_DIR}"
		exec "${TOOL_BIN}" --bpf-path "${object}" --duration "${IOTRACING_WORKLOAD_TIMEOUT}" --output json "$@"
	) > "${TOOL_OUT}" 2> "${TOOL_ERR}" &
	profiler=$!
	start=$(process_start_time "${profiler}" 2> /dev/null || true)
	wait_for_iotracing_capture_ready "${profiler}" "${start}" "${TOOL_ERR}" 10

	printf 'overflow %s\n' "${keys}" 1>&"${input}"
	IFS= read -r -t 10 -u "${output}" workload || fatal "IO workload did not finish: ${TOOL_WORK_DIR}"
	printf '%s\n' "${workload}" > "${TOOL_WORK_DIR}/workload.json"
	stop_iotracing_after_workload "${profiler}" "${start}" "${TOOL_ERR}"

	printf 'stop\n' 1>&"${input}"
	exec {input}>&-
	wait "${pid}" || fatal "IO workload failed: ${TOOL_WORK_DIR}"
	exec {output}<&-
}

prepare_iotracing_profile_trigger() {
	local root=$1 major minor device rest
	while read -r major minor device rest; do
		case ${device} in loop* | ram* | zram* | fd* | md*) continue ;; esac
		[[ -e /sys/dev/block/${major}:${minor} && ! -e /sys/dev/block/${major}:${minor}/partition ]] || continue
		io_trigger_device=("${major}" "${minor}" "${device}")
		break
	done < /proc/diskstats
	(("${#io_trigger_device[@]}")) || skip "no whole block device for the diskstats trigger fixture"

	mkdir -p "${root}/proc" "${root}/sys"
	ln -s /sys/dev "${root}/sys/dev"
	printf '%s %s %s 0 0 0 0 0 0 0 0 0 0 0\n' "${io_trigger_device[@]}" > "${root}/proc/diskstats"
}

start_iotracing_profile_trigger() {
	local root=$1
	python3 "${ROOT_DIR}/integration/testdata/test_iotracing_diskstats.py" "${root}/proc/diskstats" \
		"${io_trigger_device[@]}" &
	io_trigger_writer=$!
}

start_iotracing_profile_storage() {
	if command -v docker > /dev/null && timeout 5 docker info > /dev/null 2>&1; then
		storage_start
	fi
}

start_iotracing_profile_api() {
	if [[ -n ${STORAGE_ADDR} ]]; then
		APISERVER_PORT=$(allocate_available_port) || fatal "failed to allocate an apiserver port"
		APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
		integration_huatuo_apiserver_start write_config_apiserver_iotracing_profile
	fi
}

iotracing_profile_view_visible() {
	local id=$1 views=$2
	fetch_autotracing_views "${APISERVER_ADDR}" "${IO_PROFILE_API_TOKEN}" iotracing integration "${views}" || return 1
	jq -e --arg id "${id}" 'any(.rows[]; ._id == $id)' "${views}" > /dev/null
}

snapshot_iotracing_profile_event() {
	local snapshot=$1 previous_id=${2:-}
	[[ -s ${IO_TRIGGER_EVENT} ]] || return 1
	# Read only through the requested event while later records may still be appended.
	jq -cn --arg previous_id "${previous_id}" '
		if $previous_id == "" then first(inputs)
		else first(inputs | select(.tracer_id == $previous_id)) | input
		end
	' "${IO_TRIGGER_EVENT}" > "${snapshot}" 2> "${snapshot}.err" || return 1
	[[ -s ${snapshot} ]]
}

# Each expected pair identifies a host or container and its fixture writer.
check_iotracing_profile_views() {
	local id=$1 request window scope pid metric filter
	local views="${HUATUO_BAMAI_TEST_TMPDIR}/io-profile-views.json" output
	shift
	wait_until 15 0.2 iotracing_profile_view_visible "${id}" "${views}" \
		|| fatal "missing IO profile view for event ${id}: ${views}"
	window=$(profile_view_window "$(< "${views}")" "${id}" "filesystem_io:bytes:bytes:bytes:bytes") \
		|| fatal "invalid IO profile link for event ${id}: ${views}"
	local -a metrics=(bytes:bytes:bytes:bytes mean_latency:nanoseconds:mean_latency:nanoseconds)
	local -a writers=("$@")
	while (($#)); do
		scope=$1 pid=$2
		shift 2
		filter="pid=\"${pid}\""
		if [[ ${scope} != host ]]; then
			filter="sample_container_id=\"${scope}\""
		fi
		for metric in "${metrics[@]}"; do
			output="${HUATUO_BAMAI_TEST_TMPDIR}/profile-${pid}-${metric%%:*}.json"
			request=$(jq -nc --arg id "${id}" --argjson window "${window}" \
				--arg filter "${filter}" --arg type "filesystem_io:${metric}" '
				{profileTypeID:$type, start:$window.from, end:$window.to,
				labelSelector:("{scope=\"host\",id=" + ($id | tojson) + "," + $filter + "}")}') || fatal "cannot build profile query for ${id}"
			assert_profile_query "${APISERVER_ADDR}" "${IO_PROFILE_API_TOKEN}" SelectMergeStacktraces "${request}" "${output}"
			assert_iotracing_profile_writers "${output}" "${scope}" "${pid}" "${writers[@]}" \
				|| fatal "unexpected ${metric} writers for ${scope} in event ${id}: ${output}"
		done
	done
}

assert_iotracing_profile_logs() {
	local log_file=$1 component=$2
	local filtered="${HUATUO_BAMAI_TEST_TMPDIR}/iotracing-log-without-profile-warning"
	# Ignore only known profile warnings after validating the capture.
	awk -v warning="${IOTRACING_PROFILE_WARNING}" -v local_only="${STORAGE_ADDR:+false}" '

		!($0 ~ /(^| )msg="iotracing IO profile is incomplete"( |$)/ &&
			($0 ~ "(^| )reason=\"" warning "\"( |$)" ||
				(local_only == "" && /reason=".*publish IO profile:/)))
	' "${log_file}" > "${filtered}" || {
		log_error "cannot read iotracing logs: ${log_file}"
		return 1
	}
	assert_log_has_no_failure "${filtered}" "${component}"
}
