#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# End-to-end verification for command-based on-demand tracing (fixture + bundled tools).
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/config.sh"
require_commands curl jq ss python3

API_TOKEN=integration-admin
APISERVER_PORT=$(allocate_available_port)
APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
body="${HUATUO_BAMAI_TEST_TMPDIR}/trace-response.json"
headers="${HUATUO_BAMAI_TEST_TMPDIR}/trace-response.headers"
cleanup() {
	local s=$?
	trap - EXIT
	huatuo_apiserver_stop || s=1
	huatuo_bamai_stop || s=1
	exit "${s}"
}
trap cleanup EXIT

node_config() {
	write_config_blacklist_except
	write_config_bamai_http
	write_config_bamai_auth integration-node-token
	write_config_storage_local ""
	[[ -n ${tracing_output_limit:-} ]] && printf '\n[Operations]\nTracingOutputLimitBytes = %d\n' "${tracing_output_limit}" || true
}
server_config() {
	write_config_apiserver_base
	printf '[Jobs.Controller]\n    StatusPollIntervalSeconds = 1\n'
}
req() {
	local expected=$1 path=$2 status
	shift 2
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -H "Authorization: Bearer ${API_TOKEN}" -D "${headers}" -o "${body}" -w '%{http_code}' "${APISERVER_ADDR}${path}" "$@") || fatal "request ${path} failed"
	[[ ${status} == "${expected}" ]] || fatal "${path} HTTP ${status}: $(< "${body}")"
}
chk() { jq -e "$@" "${body}" > /dev/null || fatal "unexpected response: $(< "${body}")"; }
run_job() {
	req 201 /v1/tracing -H "Content-Type: application/json" -d "$(jq -nc --arg c "$1" --argjson a "$2" '{hostname:"127.0.0.1",command:$c,args:$a}')"
	job_path="/v1/tracing/$(jq -er '.data.request_id' "${body}")"
	grep -Fqi "Location: ${job_path}" "${headers}" || fatal "missing Location for ${job_path}"
}
reached() {
	req 200 "${job_path}"
	local st=$(jq -er '.data.status' "${body}")
	[[ ${st} == terminal ]] && {
		[[ $(jq -er '.data.terminal.outcome' "${body}") == "$1" ]] || fatal "${job_path}: $(< "${body}")"
		return 0
	}
	[[ ${st} == "$1" ]]
}

# 1. Fixture contract: capabilities, argv, JSON types, >1MiB HTML chars across restart, failures, stop.
tools_dir="${HUATUO_BAMAI_TEST_TMPDIR}/tools"
mkdir -p "${tools_dir}/tracing"
cat > "${tools_dir}/tracing/sample" << 'PYTHON'
#!/usr/bin/python3
import json, sys, time
m, *a = sys.argv[1:]
print(json.dumps(a) if m == "args" else "{} {}" if m == "invalid" else json.dumps("<" * (1 << 20)) if m == "over-mib" else json.dumps("x" * (2 << 20)) if m == "large" else "{}" if m == "failed" else (time.sleep(60) or "{}") if m == "wait" else json.dumps(json.loads(m)))
if m == "failed": sys.exit(1)
PYTHON
chmod 0755 "${tools_dir}/tracing/sample"
tracing_output_limit=2097152
integration_huatuo_bamai_start node_config --region integration --disable-kubelet --tools-bin-dir "${tools_dir}"
integration_huatuo_apiserver_start server_config

req 200 '/v1/tracing/capabilities?hostname=127.0.0.1' && chk '.data.items == [{"command":"sample"}]'
args='["args","--filter","disk read and write","","--tag","a"]'
run_job sample "${args}" && wait_until 30 0.2 reached completed && chk --argjson argv "${args}" '.data.result == $argv[1:]'
for val in '[]' '{"ok":true}' '123' 'null'; do
	run_job sample "$(jq -nc --arg v "${val}" '[$v]')" && wait_until 30 0.2 reached completed
	chk --argjson v "${val}" '(.data | has("result")) and .data.result == $v'
	req 200 "${job_path}?include_result=false" && chk '.data | has("result") | not'
done
run_job sample '["over-mib"]' && wait_until 30 0.2 reached completed
huatuo_apiserver_stop && integration_huatuo_apiserver_start server_config
req 200 "${job_path}?include_result=true" && chk '(.data.result | length) == 1048576 and (.data.result | startswith("<"))'
for mode in invalid failed large; do
	run_job sample "$(jq -nc --arg m "${mode}" '[$m]')" && wait_until 30 0.2 reached failed && chk '.data | has("result") | not'
done
run_job sample '["wait"]' && wait_until 20 0.2 reached running
req 200 "${job_path}/stop" -X POST && wait_until 30 0.2 reached stopped
req 200 "${job_path}?include_result=true" && chk '.data | has("result") | not'

# 2. Bundled managed tracing tools.
huatuo_apiserver_stop && huatuo_bamai_stop
tracing_output_limit=""
integration_huatuo_bamai_start node_config --region integration --disable-kubelet
integration_huatuo_apiserver_start server_config
req 200 '/v1/tracing/capabilities?hostname=127.0.0.1'
chk '[.data.items[].command] == ["dropwatch","iotracing","irqtracing","sched-blame","tcpshark"]'
port=$(allocate_available_port udp)
run_job dropwatch "$(jq -nc --arg f "udp and dst port ${port}" '["--duration","8","--filter",$f]')"
wait_until 20 0.2 reached running
for _ in {1..6}; do
	storage_send_udp_packets "${port}"
	sleep 0.4
done
wait_until 60 0.5 reached completed && chk --argjson port "${port}" '(.data.result | length >= 2) and all(.data.result[]; .layers.udp.dport == $port)'
run_job tcpshark "$(jq -nc --arg f "tcp and dst host 192.0.2.253 and dst port ${port}" '["--duration","2","--filter",$f]')"
wait_until 60 0.5 reached completed && chk '.data.result == []'
run_job iotracing '["--duration","2","--schedule-threshold","100"]'
wait_until 60 0.5 reached completed && chk '(.data.result.process_file_io_stats | type == "array") and (.data.result.io_schedule_timeout_stacks | type == "array")'
