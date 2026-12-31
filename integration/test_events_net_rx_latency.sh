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

# Verify net_rx_latency BPF program detects TCP receive-path latency events.
# Uses a veth pair (has NAPI, so skb->tstamp is set) with a slow TCP server
# that delays recv() to guarantee latency exceeds the 1ms threshold.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_namespace.sh"
source "${ROOT_DIR}/integration/lib_network_capture.sh"

SERVER_IP="10.200.1.2"
CLIENT_IP="10.200.1.1"
TEST_PORT=19876

_server_pid=""
WORK_DIR=$(mktemp -d "${HUATUO_BAMAI_TEST_TMPDIR}/net-rx-latency.XXXXXX")
cleanup_all() {
	[[ -n "${_server_pid}" ]] && stop_by_pid "${_server_pid}" 2 || true
	namespace_cleanup
}
trap cleanup_all EXIT

namespace_setup_with_pair rxlat "${SERVER_IP}" "${CLIENT_IP}"
sleep 0.5

integration_huatuo_bamai_start \
	write_config_bamai_net_rx_latency \
	--region dev \
	--procfs-prefix "${HUATUO_BAMAI_TEST_FIXTURES}" \
	--disable-kubelet --log-level debug

# HTTP readiness precedes the asynchronous network probe attachment.
wait_until "${WAIT_HUATUO_BAMAI_TIMEOUT}" "${WAIT_HUATUO_BAMAI_INTERVAL}" \
	grep -q 'attached BPF and created event pipe.*map_name="net_recv_lat_event_map"' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" \
	|| fatal "net_rx_latency BPF did not attach; see ${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"

SLOW_TCP_SERVER="${WORK_DIR}/slow-tcp-server"
compile_user_fixture \
	"${ROOT_DIR}/integration/testdata/test_net_rx_latency_user.c" \
	"${SLOW_TCP_SERVER}"

ip netns exec "${NETNS_SERVER}" "${SLOW_TCP_SERVER}" \
	> "${WORK_DIR}/testserver.log" 2>&1 &
server_pid=$!
_server_pid="${server_pid}"
sleep 0.5

for i in $(seq 1 5); do
	log_info "curl request #${i} to ${NETNS_SERVER_ADDR}:${TEST_PORT}"
	ip netns exec "${NETNS_CLIENT}" curl -fsS --connect-timeout 1 --max-time 2 \
		http://${NETNS_SERVER_ADDR}:${TEST_PORT}/ \
		>> "${WORK_DIR}/curl.log" 2>&1 || fatal "curl request #${i} failed; see ${WORK_DIR}/curl.log"
done

EVENTS_FILE="${HUATUO_BAMAI_TEST_TMPDIR}/events/net_rx_latency"
wait_until 5 0.1 net_rx_latency_event_is_stored || fatal "no matching net_rx_latency event persisted"

event_count=$(echo "${MATCHED}" | jq 'length' 2> /dev/null || echo 0)
event_count=$(echo "${event_count}" | tr -d '[:space:]')
log_info "net_rx_latency events (${NETNS_CLIENT_ADDR} -> ${NETNS_SERVER_ADDR}): ${event_count}"

if [[ "${event_count}" -eq 0 ]]; then
	fatal "no matching net_rx_latency events found"
fi

log_info "net_rx_latency integration test passed: ${event_count} events"
log_info "valid event:"
echo "${MATCHED}" | jq '.[0]' 2> /dev/null || echo "${MATCHED}"
