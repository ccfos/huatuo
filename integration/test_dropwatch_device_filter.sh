#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Verify CLI device filters and compound filter expressions through two real
# ingress devices, with TCP and UDP software drops. Storage delivery and
# hardware drop sources belong to their existing tests.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_namespace.sh"

readonly DEVICE_FILTER_PREFIX="df${BASHPID}"
readonly DEVICE_FILTER_SERVER_A="10.205.1.1"
readonly DEVICE_FILTER_CLIENT_A="10.205.1.2"
readonly DEVICE_FILTER_SERVER_B="10.205.2.1"
readonly DEVICE_FILTER_CLIENT_B="10.205.2.2"
readonly DEVICE_FILTER_DEVICE_A="vs_${DEVICE_FILTER_PREFIX}"
readonly DEVICE_FILTER_PEER_A="vc_${DEVICE_FILTER_PREFIX}"
readonly DEVICE_FILTER_DEVICE_B="vb_${DEVICE_FILTER_PREFIX}"
readonly DEVICE_FILTER_PEER_B="vp_${DEVICE_FILTER_PREFIX}"
readonly DEVICE_FILTER_DURATION=6
readonly DEVICE_FILTER_TIMEOUT=30
readonly DEVICE_FILTER_UDP_RATE=10 # datagrams per second

require_commands bash ip iptables jq timeout ss nsenter awk
require_readable /sys/kernel/btf/vmlinux
tracepoint_available skb kfree_skb || skip "skb/kfree_skb tracepoint is unavailable"
device_filter_port=$(allocate_available_port) || fatal "cannot allocate device filter destination port"
device_filter_port_b=$(allocate_available_port) || fatal "cannot allocate second device filter destination port"
device_filter_port_c=$(allocate_available_port) || fatal "cannot allocate third device filter destination port"
[[ ${device_filter_port_b} != "${device_filter_port}" ]] \
	|| fatal "device filter ports must differ: ${device_filter_port}"
[[ ${device_filter_port_c} != "${device_filter_port}" &&
	${device_filter_port_c} != "${device_filter_port_b}" ]] \
	|| fatal "device filter ports must be distinct"

device_filter_capture_pid=""
device_filter_sender_pids=()
device_filter_host_devices=()

cleanup() {
	local status=$? pid device namespace
	local namespaces=("${NETNS_SERVER}" "${NETNS_CLIENT}")
	for pid in "${device_filter_sender_pids[@]}"; do
		stop_and_wait_by_pid "${pid}" 3 || true
	done
	device_filter_sender_pids=()
	# Let timeout finish its 5-second SIGKILL escalation before stopping it.
	stop_and_wait_by_pid "${device_filter_capture_pid}" 7 || true
	device_filter_capture_pid=""
	namespace_cleanup
	# The shared helper can fail after creation but before moving a veth.
	for device in "${device_filter_host_devices[@]}"; do
		if ip link show dev "${device}" > /dev/null 2>&1; then
			ip link del dev "${device}" || status=1
		fi
	done
	for namespace in "${namespaces[@]}"; do
		[[ -n "${namespace}" ]] || continue
		if [[ -e "/run/netns/${namespace}" ]]; then
			log_error "network namespace remains after cleanup: ${namespace}"
			status=1
		fi
	done
	exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Callers start this function in the background; its traps belong to that worker.
device_filter_send_traffic() {
	local destination=$1 stop_file=$2 protocol=$3 port=$4 connection_pid="" status
	local deadline=$((SECONDS + DEVICE_FILTER_TIMEOUT))
	local sent=0 max_datagrams=$((DEVICE_FILTER_UDP_RATE * DEVICE_FILTER_TIMEOUT))
	local udp_interval=""
	trap 'stop_and_wait_by_pid "${connection_pid}" 2 || true' EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	if [[ "${protocol}" == udp ]]; then
		udp_interval=$(awk -v rate="${DEVICE_FILTER_UDP_RATE}" \
			'BEGIN { printf "%.3f", 1 / rate }')
	fi
	while [[ ! -e "${stop_file}" ]] && ((SECONDS < deadline)); do
		case "${protocol}" in
		tcp)
			# Each dropped connect waits 0.5 seconds, bounding the packet rate.
			timeout --kill-after=1s 0.5s \
				nsenter --net="/run/netns/${NETNS_CLIENT}" bash -c \
				'exec 3<>/dev/tcp/"$1"/"$2"' device-filter "${destination}" "${port}" &
			connection_pid=$!
			status=0
			wait "${connection_pid}" || status=$?
			connection_pid=""
			assert_eq "${status}" 124 "TCP connect to ${destination}:${port}" \
				|| fatal "expected a dropped connect to time out; actual status=${status}"
			;;
		udp)
			# Bound the sender by both deadline and datagram count, and fail
			# on a write error; the caller asserts this exit status.
			((sent < max_datagrams)) || break
			if ! nsenter --net="/run/netns/${NETNS_CLIENT}" bash -c \
				'exec 3<>/dev/udp/"$1"/"$2"; printf x >&3' device-filter "${destination}" "${port}"; then
				log_error "cannot send UDP datagram to ${destination}:${port}"
				return 1
			fi
			sent=$((sent + 1))
			# Pace the stream at the declared rate so datagrams span the whole
			# capture window; this is flow control, not event synchronization.
			sleep "${udp_interval}"
			;;
		*) fatal "unknown traffic protocol: ${protocol}" ;;
		esac
	done
	if [[ "${protocol}" == udp ]]; then
		log_info "sent ${sent} UDP datagrams to ${destination}:${port}"
	fi
}

device_filter_drop_count() {
	local snapshot=$1 device=$2
	awk -v device="${device}" '
		$3 == "DROP" && $6 == device { count += $1; found = 1 }
		END { if (!found) exit 1; print count }
	' "${snapshot}" || fatal "DROP counter for ${device} is missing: ${snapshot}"
}

assert_device_filter_drops() {
	local case_dir=$1 device=$2 before after
	before=$(device_filter_drop_count "${case_dir}/drops-before.txt" "${device}")
	after=$(device_filter_drop_count "${case_dir}/drops-after.txt" "${device}")
	log_info "${case_dir##*/}: ${device} DROP delta=$((after - before))"
	((after > before)) || fatal "${device}: expected DROP counter growth, before=${before}, after=${after}"
}

assert_device_filter_events() {
	local case_dir=$1 source=$2 destination=$3 device=$4 ifindex=$5 protocol=$6 port=$7 expected=$8
	local wire_protocol events_file count
	case "${protocol}" in
	tcp) wire_protocol=TCP ;;
	udp) wire_protocol=UDP ;;
	*) fatal "unknown event protocol: ${protocol}" ;;
	esac
	events_file="${case_dir}/${device}-${protocol}-${port}.json"
	# Identify traffic before examining devices, so a wrong device field cannot
	# hide an event that should have been excluded.
	jq -cs --arg source "${source}" --arg destination "${destination}" \
		--arg protocol "${wire_protocol}" --argjson port "${port}" '
		[.[] | select(.layers.ipv4.saddr == $source
			and .layers.ipv4.daddr == $destination
			and .layers.ipv4.protocol == $protocol
			and (if $protocol == "TCP" then .layers.tcp.dport == $port
				else .layers.udp.dport == $port end))]
	' "${case_dir}/events.json" > "${events_file}" \
		|| fatal "${case_dir##*/}: invalid dropwatch JSON"
	count=$(jq 'length' "${events_file}")
	log_info "${case_dir##*/}: ${device} ${protocol}/${port} events=${count}, expected=${expected}"
	case "${expected}" in
	absent)
		assert_eq "${count}" 0 "${case_dir##*/}: excluded ${device} ${protocol}/${port} events" \
			|| fatal "${case_dir##*/}: excluded flow produced ${count} events; see ${events_file}"
		;;
	present)
		((count > 0)) || fatal "${case_dir##*/}: expected ${device} ${protocol}/${port} events, actual=0"
		# Kernel defaults may add ECN negotiation flags to an initial SYN.
		jq -e --arg device "${device}" --argjson ifindex "${ifindex}" \
			--arg protocol "${wire_protocol}" '
			all(.[]; .drop_source == "software" and .netdev_name == $device
				and .netdev_ifindex == $ifindex
				and (if $protocol == "TCP"
					then (.layers.tcp.flags | split("|") | index("SYN") != null)
					else true end))
		' "${events_file}" > /dev/null \
			|| fatal "${case_dir##*/}: expected software ${wire_protocol} drops on ${device}/${ifindex}; see ${events_file}"
		;;
	*) fatal "unknown device filter expectation: ${expected}" ;;
	esac
}

device_filter_run_case() {
	local name=$1 filter=$2 expected_a=$3 expected_b=$4 protocol_b=$5 port_b=$6
	shift 6
	local case_dir="${TOOL_WORK_DIR}/${name}" capture_status=0 sender_status index pid
	mkdir "${case_dir}"
	namespace_iptables "${NETNS_SERVER}" iptables -nvxL INPUT > "${case_dir}/drops-before.txt"

	# Only change the network namespace: ip netns exec remounts sysfs and may
	# hide tracefs, which the tracepoint attachment needs.
	timeout --kill-after=5s "${DEVICE_FILTER_TIMEOUT}s" \
		nsenter --net="/run/netns/${NETNS_SERVER}" \
		"${TOOL_BIN}" --bpf-path "${TOOL_BPF}" \
		--filter "${filter}" \
		--max-events-per-second 0 --duration "${DEVICE_FILTER_DURATION}" --output-format json "$@" \
		> "${case_dir}/events.json" 2> "${case_dir}/stderr.log" &
	device_filter_capture_pid=$!

	# Fresh traffic spans startup and the whole capture; no startup sleep or
	# early success can shorten the negative observation window.
	device_filter_send_traffic "${DEVICE_FILTER_SERVER_A}" "${case_dir}/stop" tcp "${device_filter_port}" \
		> "${case_dir}/sender-a-tcp-${device_filter_port}.log" 2>&1 &
	device_filter_sender_pids+=("$!")
	device_filter_send_traffic "${DEVICE_FILTER_SERVER_B}" "${case_dir}/stop" "${protocol_b}" "${port_b}" \
		> "${case_dir}/sender-b-${protocol_b}-${port_b}.log" 2>&1 &
	device_filter_sender_pids+=("$!")
	wait "${device_filter_capture_pid}" || capture_status=$?
	device_filter_capture_pid=""
	# Let each bounded connect finish normally, so only timeout=124 is accepted.
	touch "${case_dir}/stop"
	for index in "${!device_filter_sender_pids[@]}"; do
		pid=${device_filter_sender_pids[index]}
		sender_status=0
		wait "${pid}" || sender_status=$?
		unset 'device_filter_sender_pids[index]'
		assert_eq "${sender_status}" 0 "${name}: sender exit status" \
			|| fatal "${name}: sender failed; see ${case_dir}/sender-*.log"
	done
	device_filter_sender_pids=()
	namespace_iptables "${NETNS_SERVER}" iptables -nvxL INPUT > "${case_dir}/drops-after.txt"

	assert_eq "${capture_status}" 0 "${name}: dropwatch exit status" \
		|| fatal "${name}: dropwatch failed; see ${case_dir}/stderr.log"
	assert_device_filter_drops "${case_dir}" "${DEVICE_FILTER_DEVICE_A}"
	assert_device_filter_drops "${case_dir}" "${DEVICE_FILTER_DEVICE_B}"
	assert_device_filter_events "${case_dir}" "${DEVICE_FILTER_CLIENT_A}" "${DEVICE_FILTER_SERVER_A}" \
		"${DEVICE_FILTER_DEVICE_A}" "${device_filter_ifindex_a}" tcp "${device_filter_port}" "${expected_a}"
	assert_device_filter_events "${case_dir}" "${DEVICE_FILTER_CLIENT_B}" "${DEVICE_FILTER_SERVER_B}" \
		"${DEVICE_FILTER_DEVICE_B}" "${device_filter_ifindex_b}" "${protocol_b}" "${port_b}" "${expected_b}"
	assert_kernel_observation_timestamps "${case_dir}/events.json"
	assert_log_has_no_failure "${case_dir}/stderr.log" "${name}: dropwatch"
}

bpf_tool_setup dropwatch net_dropwatch dropwatch-device-filter
for device_filter_device in \
	"${DEVICE_FILTER_DEVICE_A}" "${DEVICE_FILTER_PEER_A}" \
	"${DEVICE_FILTER_DEVICE_B}" "${DEVICE_FILTER_PEER_B}"; do
	if ip link show dev "${device_filter_device}" > /dev/null 2>&1; then
		fatal "test device already exists: ${device_filter_device}"
	fi
done
device_filter_host_devices=(
	"${DEVICE_FILTER_DEVICE_A}" "${DEVICE_FILTER_PEER_A}"
	"${DEVICE_FILTER_DEVICE_B}" "${DEVICE_FILTER_PEER_B}"
)
namespace_setup_with_pair "${DEVICE_FILTER_PREFIX}" "${DEVICE_FILTER_SERVER_A}" "${DEVICE_FILTER_CLIENT_A}"
ip link add "${DEVICE_FILTER_DEVICE_B}" type veth peer name "${DEVICE_FILTER_PEER_B}"
ip link set "${DEVICE_FILTER_DEVICE_B}" netns "${NETNS_SERVER}"
ip link set "${DEVICE_FILTER_PEER_B}" netns "${NETNS_CLIENT}"
ip -n "${NETNS_SERVER}" addr add "${DEVICE_FILTER_SERVER_B}/24" dev "${DEVICE_FILTER_DEVICE_B}"
ip -n "${NETNS_CLIENT}" addr add "${DEVICE_FILTER_CLIENT_B}/24" dev "${DEVICE_FILTER_PEER_B}"
ip -n "${NETNS_SERVER}" link set "${DEVICE_FILTER_DEVICE_B}" up
ip -n "${NETNS_CLIENT}" link set "${DEVICE_FILTER_PEER_B}" up

ip -n "${NETNS_SERVER}" -j link show > "${TOOL_WORK_DIR}/devices.json"
device_filter_ifindex_a=$(jq -er --arg device "${DEVICE_FILTER_DEVICE_A}" \
	'.[] | select(.ifname == $device) | .ifindex' "${TOOL_WORK_DIR}/devices.json")
device_filter_ifindex_b=$(jq -er --arg device "${DEVICE_FILTER_DEVICE_B}" \
	'.[] | select(.ifname == $device) | .ifindex' "${TOOL_WORK_DIR}/devices.json")

namespace_iptables "${NETNS_SERVER}" iptables -A INPUT -i "${DEVICE_FILTER_DEVICE_A}" \
	-s "${DEVICE_FILTER_CLIENT_A}" -d "${DEVICE_FILTER_SERVER_A}" \
	-p tcp --dport "${device_filter_port}" -j DROP
namespace_iptables "${NETNS_SERVER}" iptables -A INPUT -i "${DEVICE_FILTER_DEVICE_B}" \
	-s "${DEVICE_FILTER_CLIENT_B}" -d "${DEVICE_FILTER_SERVER_B}" \
	-p tcp --dport "${device_filter_port}" -j DROP
ip netns exec "${NETNS_SERVER}" iptables -w 5 -A INPUT -i "${DEVICE_FILTER_DEVICE_B}" \
	-s "${DEVICE_FILTER_CLIENT_B}" -d "${DEVICE_FILTER_SERVER_B}" \
	-p tcp --dport "${device_filter_port_b}" -j DROP
ip netns exec "${NETNS_SERVER}" iptables -w 5 -A INPUT -i "${DEVICE_FILTER_DEVICE_B}" \
	-s "${DEVICE_FILTER_CLIENT_B}" -d "${DEVICE_FILTER_SERVER_B}" \
	-p tcp --dport "${device_filter_port_c}" -j DROP
ip netns exec "${NETNS_SERVER}" iptables -w 5 -A INPUT -i "${DEVICE_FILTER_DEVICE_B}" \
	-s "${DEVICE_FILTER_CLIENT_B}" -d "${DEVICE_FILTER_SERVER_B}" \
	-p udp --dport "${device_filter_port}" -j DROP

device_filter_run_case baseline "tcp and dst port ${device_filter_port}" present present tcp "${device_filter_port}"
device_filter_run_case allow_a "tcp and dst port ${device_filter_port}" present absent tcp "${device_filter_port}" --device "${DEVICE_FILTER_DEVICE_A}"
device_filter_run_case exclude_a "tcp and dst port ${device_filter_port}" absent present tcp "${device_filter_port}" --device-excluded "${DEVICE_FILTER_DEVICE_A}"
device_filter_run_case or_group \
	"tcp and (dst port ${device_filter_port} or dst port ${device_filter_port_c})" \
	present present tcp "${device_filter_port_c}"
device_filter_run_case not_group_left \
	"tcp and not (dst port ${device_filter_port_b} or dst port ${device_filter_port_c})" \
	present absent tcp "${device_filter_port_b}"
device_filter_run_case not_group_right \
	"tcp and not (dst port ${device_filter_port_b} or dst port ${device_filter_port_c})" \
	present absent tcp "${device_filter_port_c}"
device_filter_run_case or_protocol "tcp or udp" present present udp "${device_filter_port}"
