#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# Check the first disk-triggered event and its published profile, or the
# original diagnostics and publication error when storage is unavailable.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile.sh"
source "${ROOT_DIR}/integration/lib_iotracing_profile_assert.sh"
require_commands curl python3 jq ss timeout
require_readable /sys/kernel/btf/vmlinux
readonly IO_TRIGGER_FIXTURE="${HUATUO_BAMAI_TEST_TMPDIR}/disk-fixture"
readonly IO_PROFILE_API_TOKEN="integration-iotracing-profile-token"
readonly IO_TRIGGER_EVENT="${HUATUO_BAMAI_TEST_TMPDIR}/events/iotracing"
readonly IO_HOST_EVENT="${HUATUO_BAMAI_TEST_TMPDIR}/host-event.json"
io_trigger_device=()
io_trigger_writer=""
io_workload_pid=""

cleanup_io_trigger() {
	local status=$?
	huatuo_bamai_stop "${HUATUO_BAMAI_TEST_TMPDIR}" || status=1
	if [[ -n ${STORAGE_ADDR:-} ]]; then
		huatuo_apiserver_stop "${HUATUO_BAMAI_TEST_TMPDIR}" || status=1
	fi
	storage_stop || status=1
	stop_iotracing_profile_fixture "${io_trigger_writer}" || status=1
	stop_iotracing_profile_fixture "${io_workload_pid}" || status=1
	cleanup_iotracing_profile_data || status=1
	exit "${status}"
}
trap cleanup_io_trigger EXIT

prepare_iotracing_profile_data
start_iotracing_profile_storage
prepare_iotracing_profile_trigger "${IO_TRIGGER_FIXTURE}"
qualify_iotracing_profile_bpf "${ROOT_DIR}/_output/bin/iotracing" "${ROOT_DIR}/_output/bpf/iotracing.o" \
	"${io_trigger_device[0]}:${io_trigger_device[1]}" "${HUATUO_BAMAI_TEST_TMPDIR}/xfs-qualification"
readonly IO_TRIGGER_WORKLOAD="${iotracing_profile_data}/trigger-write"
python3 -u "${ROOT_DIR}/integration/testdata/test_io_profile.py" "${IO_TRIGGER_WORKLOAD}" stream &
io_workload_pid=$!
wait_until 5 0.1 test -s "${IO_TRIGGER_WORKLOAD}" || fatal "fixture process did not write to its test file"

integration_huatuo_bamai_start write_config_bamai_iotracing_profile \
	--region integration --procfs-prefix "${IO_TRIGGER_FIXTURE}" --disable-kubelet --log-level debug
start_iotracing_profile_api
start_iotracing_profile_trigger "${IO_TRIGGER_FIXTURE}"
wait_until 50 0.2 snapshot_iotracing_profile_event "${IO_HOST_EVENT}" \
	|| fatal "no host IO event: ${IO_TRIGGER_EVENT}; see ${IO_HOST_EVENT}.err"
io_event_id=$(iotracing_profile_event_id "${IO_HOST_EVENT}") || fatal "invalid host IO event: ${IO_HOST_EVENT}"
if [[ -n ${STORAGE_ADDR} ]]; then
	check_iotracing_profile_views "${io_event_id}" host "${io_workload_pid}"
else
	log_info "storage unavailable; verified original diagnostics and publication error"
fi
assert_iotracing_profile_logs "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "IO trigger" \
	|| fatal "unexpected diagnostics during host IO profiling"
