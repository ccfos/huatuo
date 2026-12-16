#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# The diagnostics must survive a profile-specific load or arm failure.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"
require_commands clang curl python3 jq ss timeout
require_readable /sys/kernel/btf/vmlinux
bpf_tool_setup iotracing iotracing iotracing-fallback
readonly IO_TRIGGER_FIXTURE="${HUATUO_BAMAI_TEST_TMPDIR}/disk-fixture"
readonly IO_TRIGGER_EVENT="${HUATUO_BAMAI_TEST_TMPDIR}/events/iotracing"
io_trigger_device=()
io_trigger_writer=""
io_workload_pid=""

cleanup_io_fallback() {
	local status=$?
	huatuo_bamai_stop "${HUATUO_BAMAI_TEST_TMPDIR}" || status=1
	stop_iotracing_profile_fixture "${io_trigger_writer}" || status=1
	stop_iotracing_profile_fixture "${io_workload_pid}" || status=1
	cleanup_iotracing_profile_data || status=1
	exit "${status}"
}
trap cleanup_io_fallback EXIT
prepare_iotracing_profile_trigger "${IO_TRIGGER_FIXTURE}"
prepare_iotracing_profile_data
qualify_iotracing_profile_bpf "${TOOL_BIN}" "${TOOL_BPF}" \
	"${io_trigger_device[0]}:${io_trigger_device[1]}" "${TOOL_WORK_DIR}/qualification"
python3 -u "${ROOT_DIR}/integration/testdata/test_io_profile.py" "${iotracing_profile_data}/fallback-write" stream &
io_workload_pid=$!
wait_until 5 0.1 test -s "${iotracing_profile_data}/fallback-write" || fatal "IO fixture did not start"

assert_io_startup_error() {
	local input=$1 reason=$2
	jq -se --argjson pid "${io_workload_pid}" --arg reason "${reason}" '
		length == 1 and (.[0] |
			type == "object" and .io_profile == null and (.io_profile_error | contains($reason))
			and has("io_schedule_timeout_stacks")
			and any(.process_file_io_stats[]; .pid == $pid and .total_fs_write_bps > 0))
	' <<< "${input}" > /dev/null
}

fixture="${ROOT_DIR}/integration/testdata/test_iotracing_profile_incompatible.bpf.c"
for failure in load arm; do
	mkdir "${TOOL_WORK_DIR}/${failure}"
	object="${TOOL_WORK_DIR}/${failure}/iotracing.o"
	flags=""
	reason="incompatible IO drop counter map"
	if [[ ${failure} == arm ]]; then
		flags=-DIO_FIXTURE_MISSING_CONTROL
		reason="arm IO profile"
	fi
	compile_bpf_fixture "${fixture}" "${object}" "${flags}"
	(
		cd "${TOOL_WORK_DIR}/${failure}" || fatal "cannot enter IO ${failure} workspace"
		timeout --kill-after=2 20 "${TOOL_BIN}" --bpf-path "${object}" --duration 1 --output json --max-process 512 \
			> report.json 2> stderr || fatal "iotracing failed during profile ${failure}: $(< stderr)"
		assert_io_startup_error "$(< report.json)" "${reason}" \
			|| fatal "missing diagnostics or profile ${failure} error: ${PWD}/report.json"
		grep -Fq "${reason}" stderr || fatal "missing profile ${failure} error: ${PWD}/stderr"
		[[ ! -e io-profile-read.svg && ! -e io-profile-write.svg ]] \
			|| fatal "unexpected SVG after profile ${failure} failure: ${PWD}"
	)
done

write_config_bamai_iotracing_fallback() {
	write_config_bamai_iotracing_profile
	# The buffered writer can tie at zero disk bytes. Keep every file IO map entry visible.
	printf '    MaxProcDump = 512\n'
}

# Autotracing resolves its objects beside the daemon's executable directory.
mkdir -p "${TOOL_WORK_DIR}/runtime/bin"
cp "${HUATUO_BAMAI_BIN}" "${TOOL_WORK_DIR}/runtime/bin/huatuo-bamai"
ln -s "${TOOL_WORK_DIR}/arm" "${TOOL_WORK_DIR}/runtime/bpf"
HUATUO_BAMAI_BIN="${TOOL_WORK_DIR}/runtime/bin/huatuo-bamai" \
	integration_huatuo_bamai_start write_config_bamai_iotracing_fallback \
	--region integration --procfs-prefix "${IO_TRIGGER_FIXTURE}" --disable-kubelet --tools-bin-dir "$(dirname "${TOOL_BIN}")" --log-debug
start_iotracing_profile_trigger "${IO_TRIGGER_FIXTURE}"
latest_iotracing_failure_event() {
	[[ -s ${IO_TRIGGER_EVENT} ]] || return 1
	jq -se 'last | .tracer_name == "iotracing" and .tracer_data.profile_status == null' "${IO_TRIGGER_EVENT}" > /dev/null
}
wait_until 50 0.2 latest_iotracing_failure_event || fatal "bamai did not save the original diagnostics: ${IO_TRIGGER_EVENT}"
assert_io_startup_error "$(jq -cs 'last.tracer_data' "${IO_TRIGGER_EVENT}")" 'arm IO profile' \
	|| fatal "bamai lost the profile error or writer diagnostics: ${IO_TRIGGER_EVENT}"
