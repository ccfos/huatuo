#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/config.sh"

readonly TRACING_API_TOKEN=tracing-admin
readonly TRACING_READER_TOKEN=tracing-reader
readonly TRACING_NODE_TOKEN=tracing-node
readonly TRACING_TOOLS_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/install/bin"
readonly TRACING_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/response.json"
readonly TRACING_STATUS="${HUATUO_BAMAI_TEST_TMPDIR}/status.json"

tracing_disable_kubelet=true
tracing_api_tools='["*"]'

command -v docker > /dev/null || skip "docker is not installed"
docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
require_commands go jq curl rg timeout

tracing_api_port=$(allocate_available_port) || fatal "cannot allocate tracing API port"
readonly APISERVER_ADDR="http://127.0.0.1:${tracing_api_port}"
readonly TRACING_INDEX=$(storage_test_index huatuo_tracing_test)

cleanup() {
	local status=$?
	huatuo_apiserver_stop || status=1
	huatuo_bamai_stop || status=1
	if [[ -n ${STORAGE_CONTAINER_ID} ]]; then
		if ((status != 0)); then storage_dump_logs || true; fi
		storage_stop || status=1
	fi
	exit "${status}"
}
trap cleanup EXIT

write_config_bamai_tracing() {
	write_config_enabled_modules tracing_status
	write_config_bamai_auth "${TRACING_NODE_TOKEN}"
	write_config_bamai_http
	if [[ ${tracing_disable_kubelet} == false ]]; then
		write_config_bamai_kubelet 10250 "${KUBELET_CERT}" "${KUBELET_KEY}"
	fi
	write_config_bamai_elasticsearch "${STORAGE_ADDR}" elastic tracing "${TRACING_INDEX}"
	write_config_storage_local ""
	cat << 'CONFIG'

[Tracing]
Tools = ["*"]
CONFIG
}

write_config_apiserver_tracing() {
	write_config_apiserver_http "127.0.0.1:${tracing_api_port}"
	write_config_apiserver_agent "${HUATUO_BAMAI_ADDR##*:}" "${TRACING_NODE_TOKEN}"
	write_config_apiserver_elasticsearch "${STORAGE_ADDR}" elastic tracing "${TRACING_INDEX}"
	write_config_apiserver_admin "${TRACING_API_TOKEN}"
	cat << CONFIG

[Jobs]
StoreDSN = "${HUATUO_BAMAI_TEST_TMPDIR}/jobs.db"
[Jobs.Controller]
StatusPollIntervalSeconds = 1
[[Auth.Users]]
ID = "tracing-reader"
BearerToken = "${TRACING_READER_TOKEN}"
Permissions = ["/v1/tracing", "/v1/tracing/**"]

[Tracing]
Tools = ${tracing_api_tools}
CONFIG
}

post_node_operation() {
	local expected=$1 body=$2 status
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -o "${TRACING_RESPONSE}" -w '%{http_code}' \
		-H "Authorization: Bearer ${TRACING_NODE_TOKEN}" -H 'Content-Type: application/json' \
		--data-binary "${body}" "${HUATUO_BAMAI_ADDR}/v1/operations") || fatal "cannot submit node operation"
	[[ ${status} == "${expected}" ]] || fatal "node operation returned ${status}, expected ${expected}: $(< "${TRACING_RESPONSE}")"
}

tracing_request() {
	local method=$1 path=$2 expected=$3 body=${4:-} token=${5:-${TRACING_API_TOKEN}}
	local status curl_status=0
	local -a args=()
	[[ -z ${body} ]] || args=(-H 'Content-Type: application/json' --data-binary "${body}")
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -X "${method}" -H "Authorization: Bearer ${token}" \
		"${args[@]}" -o "${TRACING_RESPONSE}" -w '%{http_code}' "${APISERVER_ADDR}${path}") || curl_status=$?
	if [[ ${path} == */raw* && ${status} == 200 ]]; then
		log_info "${method} ${path}: HTTP=${status}; response saved to ${TRACING_RESPONSE}"
	else
		log_info "${method} ${path}: curl=${curl_status}, HTTP=${status}, $(< "${TRACING_RESPONSE}")"
	fi
	[[ ${curl_status} == 0 && ${status} == "${expected}" ]] || fatal "unexpected tracing response"
}

tracing_create() {
	local cli=$1 args=$2 budget=${3:-30} body
	body=$(jq -nc --arg cli "${cli}" --argjson args "${args}" --argjson budget "${budget}" \
		'{hostname:"127.0.0.1", cli:$cli, args:$args, execution_timeout_seconds:$budget}')
	tracing_request POST /v1/tracing 201 "${body}"
	tracing_job_id=$(jq -er '.data.request_id' "${TRACING_RESPONSE}") || fatal "missing tracing task identity"
}

tracing_status_is() {
	local id=$1 expected=$2 status
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -H "Authorization: Bearer ${TRACING_API_TOKEN}" \
		-o "${TRACING_STATUS}" -w '%{http_code}' "${APISERVER_ADDR}/v1/tracing/${id}") || return 1
	[[ ${status} == 200 ]] || return 1
	if jq -e --arg expected "${expected}" '.data.status=="terminal" and .data.terminal.outcome!=$expected' "${TRACING_STATUS}" > /dev/null; then
		fatal "tracing task ended before ${expected}: $(< "${TRACING_STATUS}")"
	fi
	jq -e --arg expected "${expected}" '.data.status == $expected or .data.terminal.outcome == $expected' "${TRACING_STATUS}" > /dev/null
}

tracing_wait() {
	wait_until 45 0.2 tracing_status_is "$1" "$2" || fatal "tracing task did not reach $2: $(< "${TRACING_STATUS}")"
}

start_tracing_stack() {
	local tracing_cli
	mkdir -p "${TRACING_TOOLS_DIR}"
	ln -s "${ROOT_DIR}/_output/bpf" "${TRACING_TOOLS_DIR%/bin}/bpf"
	(
		cd "${ROOT_DIR}"
		CGO_ENABLED=0 go build -mod=vendor -o "${TRACING_TOOLS_DIR}/tracing-fixture" ./integration/testdata/tools/test_tracing_cli.go
	) || fatal "failed to build the tracing CLI fixture"
	storage_start
	for tracing_cli in "$@"; do
		cp "${ROOT_DIR}/_output/bin/${tracing_cli}" "${TRACING_TOOLS_DIR}/"
	done
	cd "${HUATUO_BAMAI_TEST_TMPDIR}"
	integration_huatuo_bamai_start write_config_bamai_tracing --region integration --disable-kubelet="${tracing_disable_kubelet}" \
		--tools-bin-dir "${TRACING_TOOLS_DIR}"
	integration_huatuo_apiserver_start write_config_apiserver_tracing
}
