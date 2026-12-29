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

# The host counters come from PID 1. Keep traffic in its network namespace.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_net.sh"
source "${ROOT_DIR}/integration/config.sh"
require_commands ping curl awk grep ss jq
require_readable /proc/1/net/snmp

readonly IP_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/ip-counters"
readonly IP_METRICS="${IP_RESPONSE}.txt"
readonly IPV4_ECHOS=huatuo_bamai_netdev_ipv4_IcmpInEchos_total
readonly IPV6_ECHOS=huatuo_bamai_netdev_ipv6_Icmp6InEchos_total
ip_modules=(netdev_ipv4)
if [[ -r /proc/1/net/dev_snmp6/lo ]] && grep -qw lo /proc/1/net/if_inet6; then
	ip_modules+=(netdev_ipv6)
fi
ip_excluded=""
trap 'huatuo_bamai_stop' EXIT

start_ip_collector() {
	# Read live procfs rather than the runner's static procfs fixtures.
	integration_huatuo_bamai_start write_config_bamai_netdev_ip \
		--region dev --disable-storage --disable-kubelet --log-debug
}

ip_counter() {
	awk -v metric="$1" '
		index($1, metric "{") == 1 {
			if (metric ~ /ipv4/ && /[,{]device="/) exit 1
			if (metric ~ /ipv6/ && !/[,{]device="lo"/) exit 1
			print $2
			n++
		}
		END { if (n != 1) exit 1 }
	' "${IP_METRICS}"
}

ip_incremented() {
	local metric=$1 before=$2 after
	assert_metrics_response "${IP_RESPONSE}" || return 1
	after=$(ip_counter "${metric}") || return 1
	awk -v before="${before}" -v after="${after}" 'BEGIN { exit !(after >= before + 3) }'
}

check_ip_echo() {
	local family=$1 address=$2 metric=$3 before
	assert_metrics_response "${IP_RESPONSE}"
	assert_netdev_collector_success "${IP_METRICS}" "netdev_ipv${family}"
	assert_netdev_counter_type "${IP_METRICS}" "${metric}"
	before=$(ip_counter "${metric}") || fatal "missing or mislabeled ${metric}"
	assert_netdev_counter_value "${before}" "${metric}"
	ping "-${family}" -n -c 3 -W 2 "${address}" > "${IP_RESPONSE}-ping${family}.log" 2>&1 \
		|| fatal "IPv${family} loopback traffic failed"
	wait_until 10 0.2 ip_incremented "${metric}" "${before}" \
		|| fatal "loopback echoes did not increment ${metric}"
	assert_netdev_collector_success "${IP_METRICS}" "netdev_ipv${family}"
}

start_ip_collector
check_ip_echo 4 127.0.0.1 "${IPV4_ECHOS}"
if ((${#ip_modules[@]} == 2)); then
	check_ip_echo 6 ::1 "${IPV6_ECHOS}"
	assert_huatuo_bamai_shutdown
	ip_modules=(netdev_ipv6)
	ip_excluded='^lo$'
	start_ip_collector
	assert_metrics_response "${IP_RESPONSE}"
	assert_netdev_collector_success "${IP_METRICS}" netdev_ipv6
	if grep -Eq '^huatuo_bamai_netdev_ipv[46]_' "${IP_METRICS}"; then
		fatal "disabled IPv4 or filtered IPv6 counters were published"
	fi
else
	log_info "IPv6 loopback unavailable; only IPv4 was exercised"
fi
assert_huatuo_bamai_shutdown
