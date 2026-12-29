#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Exercise wire-level Node responses and the quota held by a profiling Job.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_continuous_profiling.sh"

require_commands curl jq ss python3
APISERVER_PORT=$(allocate_available_port)
readonly APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
readonly API_TOKEN=protocol-admin
MAX_HOST=1
MAX_TOTAL=1
WITH_STORAGE=false

protocol_node_port=$(allocate_available_port)
HUATUO_BAMAI_ADDR="http://127.0.0.1:${protocol_node_port}"
python3 "${ROOT_DIR}/integration/testdata/test_node_operations.py" "${protocol_node_port}" "${HUATUO_BAMAI_TEST_TMPDIR}" \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/node.log" 2>&1 &
protocol_node_pid=$!
cleanup() {
	local status=$?
	huatuo_apiserver_stop || status=1
	stop_and_wait_by_pid "${protocol_node_pid}" 2 || true
	exit "${status}"
}
trap cleanup EXIT
wait_until 5 0.1 curl -sS "${CURL_TIMEOUT[@]}" -o /dev/null "${HUATUO_BAMAI_ADDR}/" || fatal "Node fixture did not listen"
integration_huatuo_apiserver_start write_config_apiserver_profiling

for protocol_mode in start poll zero-finish start-kind poll-kind stop-kind node-failed null-finish valid; do
	printf '%s\n' "${protocol_mode}" > "${HUATUO_BAMAI_TEST_TMPDIR}/node-mode"
	protocol_create="${HUATUO_BAMAI_TEST_TMPDIR}/create-${protocol_mode}.json"
	protocol_status="${HUATUO_BAMAI_TEST_TMPDIR}/status-${protocol_mode}.json"
	continuous_profile_create_cpu "${protocol_create}" 60
	protocol_id=$(jq -er '.data.request_id' "${protocol_create}")
	if [[ ${protocol_mode} == stop-kind ]]; then
		wait_until 8 0.2 continuous_profile_status_is "${protocol_id}" running "${protocol_status}" \
			|| fatal "Job did not start: $(< "${protocol_status}")"
		curl -fsS "${CURL_TIMEOUT[@]}" -X POST -H "Authorization: Bearer ${API_TOKEN}" \
			"${APISERVER_ADDR}/v1/profiling/${protocol_id}/stop" -o "${protocol_status}"
	fi
	protocol_outcome=failed
	protocol_reason=protocol_error
	case ${protocol_mode} in
	start | poll) protocol_message="running operation requires started_at" ;;
	*-kind) protocol_message='node operation kind "tracing" does not match job kind "profiling"' ;;
	zero-finish) protocol_message="terminal operation contains a zero finished_at" ;;
	node-failed)
		protocol_reason=execution_timed_out
		protocol_message="collector exceeded its deadline"
		;;
	valid | null-finish) protocol_outcome=completed ;;
	esac
	wait_until 8 0.2 continuous_profile_status_is "${protocol_id}" "${protocol_outcome}" "${protocol_status}" \
		|| fatal "${protocol_mode}: expected ${protocol_outcome}, got $(< "${protocol_status}")"
	jq -e '.data.ended_at == .data.updated_at and (.data.ended_at | type == "string" and (startswith("0001-") | not))' \
		"${protocol_status}" > /dev/null || fatal "invalid controller timestamp: $(< "${protocol_status}")"
	if [[ ${protocol_outcome} == failed ]]; then
		jq -e --arg reason "${protocol_reason}" --arg message "${protocol_message}" \
			'.data.terminal.reason == $reason and .data.terminal.message == $message' "${protocol_status}" > /dev/null \
			|| fatal "${protocol_mode}: unexpected terminal details: $(< "${protocol_status}")"
	fi
	jq -e --arg id "${protocol_id}" '.request_id == $id and .kind == "profiling"
		and .spec.duration_seconds == 60 and .execution_timeout_seconds == 80' \
		"${HUATUO_BAMAI_TEST_TMPDIR}/start-${protocol_id}.json" > /dev/null || fatal "unexpected Node execution budget for ${protocol_id}"
done
