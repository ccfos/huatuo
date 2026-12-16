#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# A buffered write can trigger a read of the file backing an EROFS mapping.
# The inner read must not consume the outer write's measurement.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"

require_commands python3 jq mkfs.erofs findmnt umount setsid
bpf_tool_setup iotracing iotracing iotracing-erofs
readonly IO_EROFS_MOUNT="${TOOL_WORK_DIR}/erofs"

cleanup_iotracing_erofs() {
	local status=$?
	cleanup_running_jobs || status=1
	if findmnt -n --mountpoint "${IO_EROFS_MOUNT}" > /dev/null; then
		umount "${IO_EROFS_MOUNT}" || status=1
	fi
	cleanup_iotracing_profile_data || status=1
	exit "${status}"
}
trap cleanup_iotracing_erofs EXIT
prepare_iotracing_profile_data

mkdir "${TOOL_WORK_DIR}/source" "${IO_EROFS_MOUNT}"
dd if=/dev/urandom of="${TOOL_WORK_DIR}/source/data" bs=4096 count=16 status=none
readonly IO_EROFS_IMAGE="${iotracing_profile_data}/fixture.erofs"
mkfs.erofs "${IO_EROFS_IMAGE}" "${TOOL_WORK_DIR}/source" > "${TOOL_WORK_DIR}/mkfs.log" 2>&1 \
	|| fatal "cannot create EROFS fixture: $(< "${TOOL_WORK_DIR}/mkfs.log")"

# A direct mount syscall exercises the backing file path without creating a loop device.
io_erofs_mount_status=0
python3 - "${IO_EROFS_IMAGE}" "${IO_EROFS_MOUNT}" << 'PY' || io_erofs_mount_status=$?
import ctypes
import errno
import os
import sys

libc = ctypes.CDLL(None, use_errno=True)
libc.mount.argtypes = [ctypes.c_char_p, ctypes.c_char_p, ctypes.c_char_p, ctypes.c_ulong, ctypes.c_char_p]
image, mountpoint = map(os.fsencode, sys.argv[1:])
if libc.mount(image, mountpoint, b"erofs", 1, None) != 0:
    error = ctypes.get_errno()
    if error in (errno.ENODEV, errno.ENOTBLK, errno.EOPNOTSUPP):
        print(f"file-backed EROFS unavailable: {os.strerror(error)}", file=sys.stderr)
        sys.exit(77)
    raise OSError(error, os.strerror(error), sys.argv[1])
PY
if ((io_erofs_mount_status == 77)); then
	skip "kernel does not support file-backed EROFS"
fi
((io_erofs_mount_status == 0)) || fatal "cannot mount EROFS fixture (status ${io_erofs_mount_status})"

cat > "${TOOL_WORK_DIR}/workload.py" << 'PY'
import mmap
import os
import sys

with open(sys.argv[1], "rb") as source, open(sys.argv[2], "xb", buffering=0) as target:
    with mmap.mmap(source.fileno(), 4096, access=mmap.ACCESS_READ) as data:
        if hasattr(data, "madvise"):
            data.madvise(mmap.MADV_RANDOM)
        print("ready", flush=True)
        if sys.stdin.readline() != "write\n":
            sys.exit(1)
        print(os.write(target.fileno(), data), flush=True)
        sys.stdin.readline()
PY

assert_iotracing_erofs_write() {
	local pid=$1 image_inode=$2 report=$3
	jq -e --arg pid "${pid}" --argjson image_inode "${image_inode}" '
		.io_profile.profile as $p
		| [$p.sample[]? | . as $sample
			| ([$sample.label[]? | {key:$p.string_table[.key],value:$p.string_table[.str]}] | from_entries) as $labels
			| select($labels.pid == $pid and $labels.direction == "write" and $labels.result == "success") | .value] as $writes
		| ($writes | length == 1 and .[0][0] == 4096 and .[0][1] == 1 and .[0][2] > 0)
		and any(.process_file_io_stats[]?;
			(.pid | tostring) == $pid and .total_fs_write_bps > 0
			and any(.total_files[]?; .inode == $image_inode and .fs_read_bps > 0))
	' "${report}" > /dev/null || {
		log_error "expected a backing read of inode ${image_inode} and one 4096-byte outer write for PID ${pid}: ${report}"
		return 1
	}
}

run_iotracing_erofs_write() {
	local directory="${TOOL_WORK_DIR}" profiler profiler_start pid input output image_inode
	start_piped_process "${directory}/workload" python3 -u "${TOOL_WORK_DIR}/workload.py" \
		"${IO_EROFS_MOUNT}/data" "${iotracing_profile_data}/erofs-write"
	pid=${PROCESS_PID}
	input=${PROCESS_INPUT_FD}
	output=${PROCESS_OUTPUT_FD}
	assert_process_message "${output}" "${directory}/workload.log" ready

	"${TOOL_BIN}" --bpf-path "${TOOL_BPF}" --device "${io_erofs_device}" --duration 2 --output json --no-io-profile-svg \
		--max-process 512 --max-files-per-process 512 > "${directory}/report.json" 2> "${directory}/stderr" &
	profiler=$!
	profiler_start=$(process_start_time "${profiler}" 2> /dev/null || true)
	wait_for_iotracing_capture_ready "${profiler}" "${profiler_start}" "${directory}/stderr" 10

	printf 'write\n' 1>&"${input}"
	assert_process_message "${output}" "${directory}/workload.log" 4096
	wait_until 15 0.1 process_exited "${profiler}" ${profiler_start:+"${profiler_start}"} \
		|| fatal "EROFS capture did not stop: $(< "${directory}/stderr")"
	wait "${profiler}" || fatal "EROFS capture failed: $(< "${directory}/stderr")"
	image_inode=$(stat -c %i "${IO_EROFS_IMAGE}") || fatal "cannot identify EROFS backing file"
	assert_iotracing_erofs_write "${pid}" "${image_inode}" "${directory}/report.json" \
		|| fatal "invalid EROFS IO profile: ${directory}/report.json"

	printf 'stop\n' 1>&"${input}"
	exec {input}>&-
	wait "${pid}" || fatal "EROFS workload failed"
	exec {output}<&-
	log_info "EROFS capture preserved the outer write alongside its backing read"
}

io_erofs_device=$(findmnt -n -o MAJ:MIN --target "${iotracing_profile_data}") \
	|| fatal "cannot determine the EROFS fixture's backing device"
qualify_iotracing_profile_bpf "${TOOL_BIN}" "${TOOL_BPF}" "${io_erofs_device}" "${TOOL_WORK_DIR}/qualification"
run_iotracing_erofs_write
