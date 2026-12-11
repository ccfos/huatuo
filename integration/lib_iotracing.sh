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

# Verify the iotracing CLI end-to-end: a normal run emits well-formed
# JSON with the expected top-level schema and the dd workload we drive
# shows up under per-file attribution. A private filesystem keeps unrelated
# host IO out of the bounded capture.
# Path-validation rules are covered by internal/bpf TestValidateName.

source "${ROOT_DIR}/integration/lib_iotracing_filesystem_cases.sh"

iotracing_filesystem_test() {
	source "${ROOT_DIR}/integration/lib.sh"
	source "${ROOT_DIR}/integration/lib_io.sh"

	require_commands grep timeout setsid python3 jq
	filesystem=$1
	case ${filesystem} in
	ext4 | xfs) ;;
	*) fatal "unsupported test filesystem: ${filesystem}; expected ext4 or xfs" ;;
	esac
	command -v "mkfs.${filesystem}" > /dev/null 2>&1 \
		|| skip "${filesystem} qualification requires mkfs.${filesystem}"
	if ! grep -qw "${filesystem}" /proc/filesystems; then
		if ! command -v modprobe > /dev/null 2>&1 || ! modprobe -n -q "${filesystem}"; then
			skip "${filesystem} is unavailable in the running kernel"
		fi
	fi
	bpf_tool_setup iotracing
	readonly DURATION=8
	IO_PID=""
	WORKLOAD_PID=""

	worker_pids=()
	iotracing_worker_names=(first second)
	iotracing_batch_id=0
	iotracing_last_capture=""
	xfs_module_added=0
	signal_status=0
	resources="${TOOL_WORK_DIR}/resources.txt"

	defer_interrupts() {
		trap 'signal_status=130' INT
		trap 'signal_status=143' TERM
	}

	record_resources() {
		printf 'mount=%s\ndisk=%s\ntracer=%s\nworkload=%s\nworkers=%s\n' \
			"${io_test_storage_dir}" "${TEST_IO_DISK}" "${IO_PID}" "${WORKLOAD_PID}" \
			"${worker_pids[*]}" > "${resources}"
		trap 'signal_status=130; exit 130' INT
		trap 'signal_status=143; exit 143' TERM
		((signal_status == 0)) || exit "${signal_status}"
	}

	process_stopped() {
		! kill -0 -- "-$1" 2> /dev/null
	}

	cleanup() {
		local status=$? pid processes_stopped=1
		((signal_status == 0)) || status=${signal_status}
		trap - EXIT
		trap '' INT TERM
		set +e
		if ((status != 0)) && [[ -n ${iotracing_last_capture} ]]; then
			iotracing_report_capture_inputs "${iotracing_last_capture}"
		fi
		for pid in "${IO_PID}" "${WORKLOAD_PID}" "${worker_pids[@]}"; do
			[[ -n ${pid} ]] || continue
			kill -TERM -- "-${pid}" 2> /dev/null || true
			stop_by_pid "${pid}" 5
			kill -KILL -- "-${pid}" 2> /dev/null || true
			if ! wait_until 2 0.1 process_stopped "${pid}"; then
				log_error "iotracing process remains: pid=${pid}; inspect ${resources} before reusing the fixture"
				status=1
				processes_stopped=0
			else
				wait "${pid}" 2> /dev/null
			fi
		done
		if ((processes_stopped)); then
			io_test_cleanup_disks || status=1
		else
			log_error "retaining filesystem ${io_test_storage_dir} until its owned processes exit"
		fi
		if ((processes_stopped && xfs_module_added)); then
			if ! wait_until 10 0.1 timeout --kill-after=1s 2s bash -c \
				'[[ ! -d /sys/module/xfs ]] || rmmod xfs' > "${TOOL_WORK_DIR}/xfs-module-cleanup.log" 2>&1; then
				log_error "cannot restore initially absent XFS module; inspect xfs-module-cleanup.log and remaining mounts"
				status=1
			fi
		fi
		printf 'cleanup_status=%s\n' "${status}" >> "${resources}"
		exit "${status}"
	}
	trap cleanup EXIT
	record_resources

	assert_iotracing_cli_schema() {
		[[ -s ${TOOL_OUT} ]] || fatal "iotracing produced empty output"

		# Envelope: parses as JSON, both top-level keys exist as arrays.
		jq -e '
			(.process_file_io_stats | type == "array") and
			(.io_schedule_timeout_stacks | type == "array") and
			(has("reason_snapshot") | not) and
			(has("failure_reason") | not)
		' "${TOOL_OUT}" > /dev/null \
			|| fatal "iotracing JSON schema invalid"
	}

	assert_iotracing_cli_writes() {
		MATCHED_IO=$(jq -ce '
			[
				.process_file_io_stats[]
				| select(.comm | test("^dd( |$)")) as $process
				| $process.total_files[]?
				| (.fs_write_bps + .disk_write_bps) as $write_bps
				| select(.path == "/io")
				| select($write_bps > 0)
				| {
					pid: $process.pid,
					comm: $process.comm,
					path: .path,
					fs_write_bps: .fs_write_bps,
					disk_write_bps: .disk_write_bps,
					total_write_bps: $write_bps
				}
			]
			| select(length > 0)
		' "${TOOL_OUT}") \
			|| fatal "no dd-attributed write to ${io_test_dir} found"
	}

	assert_iotracing_cli_device() {
		jq -e --argjson major "${major}" --argjson minor "${minor}" '
			all(.process_file_io_stats[].total_files[]?;
				.major == $major and .minor == $minor)
		' "${TOOL_OUT}" > /dev/null || fatal "iotracing output device does not match --device ${device}"
	}

	assert_iotracing_cli_block_reads() {
		jq -e --argjson reader "${block_reader_pid}" \
			--arg disk "${io_test_disk_name}" \
			--argjson major "${major}" --argjson minor "${minor}" '
			[.process_file_io_stats[] | select(.pid == $reader)] as $readers |
			($readers | length == 1) and
			all($readers[];
				(.total_disk_read_bps | type == "number" and . > 0) and
				any(.total_files[]?;
					.major == $major and .minor == $minor and .dev_name == $disk and
					(.disk_read_bps | type == "number" and . > 0))) and
			all(.process_file_io_stats[].total_files[]?;
				.major == $major and .minor == $minor)
		' "${TOOL_WORK_DIR}/block-read.out" > /dev/null \
			|| fatal "buffered block-device read lacks the workload PID, target device or positive read statistics; inspect block-read.out"
	}

	assert_iotracing_cli_empty() {
		jq -e '
			has("process_file_io_stats") and
			(.process_file_io_stats == [] or .process_file_io_stats == null) and
			(has("reason_snapshot") | not) and (has("failure_reason") | not)
		' "${TOOL_WORK_DIR}/empty.json" > /dev/null \
			|| fatal "nonexistent device did not produce a successful empty snapshot"
	}

	assert_iotracing_cli_output_conflict() {
		assert_invalid_args output-conflict --output json \
			--output-storage "${TOOL_WORK_DIR}/unused.sock" --task-id cli-invalid
		grep -Fq -- '--output and --output-storage are mutually exclusive' \
			"${TOOL_WORK_DIR}/invalid-output-conflict.err" \
			|| fatal "output-conflict: missing the mutually exclusive parameter error"
	}

	assert_iotracing_cli_workload_exit() {
		local name=$1 status=$2
		# timeout implementations report TERM as either 15 or shell status 143.
		[[ ${status} == 15 || ${status} == 143 ]] \
			|| fatal "${name} workload exit=${status}, expected TERM cancellation (15 or 143)"
	}

	assert_iotracing_cli_completed() {
		local name=$1 status=0
		wait "${IO_PID}" || status=$?
		((status == 0)) || fatal "iotracing ${name} capture exit=${status}, expected 0; inspect its stderr"
	}

	assert_iotracing_cli_writers() {
		jq -e --argjson first "${worker_pids[0]}" --argjson second "${worker_pids[1]}" '
			[.process_file_io_stats[] | select(.pid == $first or .pid == $second)] as $workers |
			($workers | map(.pid) | sort) == ([$first, $second] | sort) and
			all($workers[];
				(if .pid == $first then "first" else "second" end) as $prefix |
				([.total_files[] | select(.path | test("^/(first|second)-[012]$")) |
					select(.fs_read_bps > 0 and .fs_write_bps > 0 and
						.disk_write_bps > 0 and .is_direct == false) | .path] | sort) ==
				[range(0; 3) | "/" + $prefix + "-" + tostring] and
				any(.total_files[]; .path == "/" + $prefix + "-direct" and
					.fs_write_bps > 0 and .is_direct == true) and
				any(.total_files[]; .path == "/" + $prefix + "-shared" and
					.fs_write_bps > 0 and .is_direct == false))
		' "${TOOL_WORK_DIR}/top-full.out" > /dev/null \
			|| fatal "top-N fixture lacks attributed synchronous or shared mmap IO, Direct IO files or their expected is_direct flags"
	}

	assert_iotracing_cli_order() {
		# Rates are rounded individually; sums may differ by one at a tie.
		jq -e --argjson major "${major}" --argjson minor "${minor}" '
			def descending: . as $a | all(range(1; length); $a[. - 1] + 1 >= $a[.]);
			([.process_file_io_stats[] | .total_disk_read_bps + .total_disk_write_bps] | descending) and
			all(.process_file_io_stats[];
				([.total_files[]? | .disk_read_bps + .disk_write_bps] | descending)) and
			all(.process_file_io_stats[].total_files[]?;
				.major == $major and .minor == $minor)
		' "${TOOL_WORK_DIR}/top-full.out" > /dev/null \
			|| fatal "iotracing process/file order or device filtering is incorrect"
	}

	assert_iotracing_cli_file_limit() {
		jq -e --argjson first "${worker_pids[0]}" --argjson second "${worker_pids[1]}" '
			[.process_file_io_stats[] | select(.pid == $first or .pid == $second)] as $workers |
			($workers | map(.pid) | sort) == ([$first, $second] | sort) and
			all(.process_file_io_stats[]; .total_files | length <= 1) and
			all($workers[];
				(if .pid == $first then "first" else "second" end) as $prefix |
				.total_file_count >= 3 and (.total_files | length == 1) and
				(.total_files[0].path | test("^/" + $prefix + "-[012]$")) and
				.total_files[0].disk_write_bps > 0 and
				.total_disk_write_bps > .total_files[0].disk_write_bps)
		' "${TOOL_WORK_DIR}/top-files.out" > /dev/null \
			|| fatal "iotracing file limit lost known writers, their totals or nonempty file trimming"
	}

	assert_iotracing_cli_process_limit() {
		jq -e '
			(.process_file_io_stats | length == 1) and
			all(.process_file_io_stats[];
				(.total_disk_read_bps + .total_disk_write_bps > 0) and
				(.total_files | length > 0))
		' "${TOOL_WORK_DIR}/top-process.out" > /dev/null \
			|| fatal "iotracing process limit did not retain one nonempty IO process"
	}

	assert_iotracing_cli_text() {
		grep -Eq '/(first|second)-[012]' "${TOOL_WORK_DIR}/text.out" \
			|| fatal "text output does not identify a known workload file"
		grep -Eq "(^|[^0-9])(${worker_pids[0]}|${worker_pids[1]})([^0-9]|$)" \
			"${TOOL_WORK_DIR}/text.out" || fatal "text output does not identify a known workload PID"
		if jq -e . "${TOOL_WORK_DIR}/text.out" > /dev/null 2>&1; then
			fatal "--output text returned JSON"
		fi
	}

	if [[ ${filesystem} == xfs ]] && ! grep -qw xfs /proc/filesystems; then
		require_commands rmmod
		# Mount may autoload global probes even when qualification then skips.
		xfs_module_added=1
	fi
	io_test_prepare_storage "${filesystem}"
	run_filesystem_tests "${filesystem}"
}
