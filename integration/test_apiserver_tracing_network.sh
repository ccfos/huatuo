#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Match each API Job to traffic generated during its own collection window.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_apiserver_tracing.sh"

require_commands ip unshare
tracepoint_available tcp tcp_retransmit_skb || skip "TCP retransmit tracepoint is unavailable"
tracepoint_available tcp tcp_retransmit_synack || skip "TCP SYN-ACK retransmit tracepoint is unavailable"
unshare --net ip link add retransmit0 type dummy || skip "isolated dummy network device is unavailable"
start_tracing_stack dropwatch tcpshark

tracing_port=$(allocate_available_port udp)
tracing_args=$(jq -nc --arg filter "udp and dst port ${tracing_port}" \
	'["--filter",$filter,"--duration","8","--max-events-per-second","1"]')
tracing_create dropwatch "${tracing_args}"
tracing_wait "${tracing_job_id}" running
# Pace matching traffic until the Job completes, including the BPF attach interval.
dropwatch_completed() {
	storage_send_udp_packets "${tracing_port}"
	tracing_status_is "${tracing_job_id}" completed
}
wait_until 30 0.2 dropwatch_completed || fatal "dropwatch did not complete: $(< "${TRACING_STATUS}")"
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 200
jq -e --arg id "${tracing_job_id}" --argjson port "${tracing_port}" 'any(.data.items[];
	.tracer_task_id==$id and .tracer_name=="dropwatch" and .tracer_data.layers.udp.dport==$port
	and (.tracer_data.drop_reason | type=="string" and length>0))' "${TRACING_RESPONSE}" > /dev/null \
	|| fatal "missing dropwatch observation for UDP port ${tracing_port}: $(< "${TRACING_RESPONSE}")"

tracing_port=$(allocate_available_port)
tracing_args=$(jq -nc --arg filter "tcp and dst host 192.0.2.2 and dst port ${tracing_port}" \
	'["--mode","retransmit","--filter",$filter,"--duration","12","--max-events-per-second","1"]')
tracing_create tcpshark "${tracing_args}"
tracing_wait "${tracing_job_id}" running
# An isolated dummy device drops SYNs without ever contacting a remote host.
tracing_connect_status=0
unshare --net bash -eu -c '
	ip link add retransmit0 type dummy
	ip addr add 192.0.2.1/24 dev retransmit0
	ip link set retransmit0 up
	ip link set lo up
	timeout 8 bash -c '\''printf x > "/dev/tcp/192.0.2.2/$1"'\'' _ "$1"
' _ "${tracing_port}" || tracing_connect_status=$?
[[ ${tracing_connect_status} == 124 ]] || fatal "isolated TCP connect exited ${tracing_connect_status}"
tracing_wait "${tracing_job_id}" completed
tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 200
jq -e --arg id "${tracing_job_id}" --argjson port "${tracing_port}" 'any(.data.items[];
	.tracer_task_id==$id and .tracer_name=="tcp_retransmit" and .tracer_data.tcp_dport==$port
	and .tracer_data.event_type=="tcp_retransmit_skb")' "${TRACING_RESPONSE}" > /dev/null \
	|| fatal "missing TCP retransmit observation for port ${tracing_port}: $(< "${TRACING_RESPONSE}")"
