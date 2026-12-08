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

# Exercise real cgroup taskstats, proc stacks and both tracing storage backends.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_cgroup.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/e2e/lib.sh"
source "${ROOT_DIR}/e2e/lib_cpu_load.sh"
source "${ROOT_DIR}/integration/lib_cpu_metrics.sh"
source "${ROOT_DIR}/e2e/lib_dload_environment.sh"
source "${ROOT_DIR}/e2e/lib_dload_assertions.sh"
source "${ROOT_DIR}/e2e/lib_dload_cases.sh"

readonly CURL_TIMEOUT=(--connect-timeout 2 --max-time 5)
readonly DLOAD_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/dload"
readonly DLOAD_NS="${BUSINESS_POD_NS}"
readonly DLOAD_PREFIX="dload-${BASHPID}-${RANDOM}"
readonly DLOAD_LABEL="app=${DLOAD_PREFIX}"
readonly DLOAD_INDEX="huatuo_e2e_${DLOAD_PREFIX}"
readonly DLOAD_DM="huatuo-${DLOAD_PREFIX}"
readonly DLOAD_SECTORS=65536
dload_interval=1
dload_threshold=1
dload_cooldown=2
dload_debug=false
dload_disabled=false
dload_issues='[]'
dload_loop=""
dload_device_dir=""
dload_mapper_created=false
dload_mounted=false
dload_module_loaded=false

require_commands kubectl jq ss timeout findmnt
require_readable "${KUBELET_CERT}" "${KUBELET_KEY}"
[[ ${EUID} -eq 0 ]] || skip "requires root for taskstats and test block devices"
mkdir -p "${DLOAD_DIR}"
chmod 755 "${DLOAD_DIR}"
uname -a > "${DLOAD_DIR}/kernel.txt"
"${HUATUO_BAMAI_BIN}" --version > "${DLOAD_DIR}/bamai-version.txt"

trap dload_cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

cpu_metrics_prepare
DLOAD_MODE=$(cgroup_mode) || fatal "cannot determine host cgroup mode"
# Match test workers without depending on kernel-specific stack frames.
DLOAD_FIXTURE_ISSUES='[["e2e-unmatched","(?m)^Comm: dload-unmatched\\tPid: [0-9]+$"],["e2e-dload","(?m)^Comm: stress-ng-hdd\\tPid: [0-9]+$"]]'
DLOAD_PORT=${HUATUO_BAMAI_ADDR##*:}
DLOAD_KUBELET_PORT=${KUBELET_PODS_API##*:}
DLOAD_KUBELET_PORT=${DLOAD_KUBELET_PORT%%/*}
readonly DLOAD_MODE DLOAD_FIXTURE_ISSUES DLOAD_PORT DLOAD_KUBELET_PORT

# Constructor validation must fail before any Pod or IO workload is created.
assert_dload_invalid_config interval 'dload sampling interval must be positive'
assert_dload_invalid_config threshold 'dload threshold must be non-negative'
assert_dload_invalid_config cooldown 'dload tracing interval must be non-negative'

if [[ ${DLOAD_MODE} != legacy ]]; then
	HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/unsupported"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	dload_start
	wait_until 10 0.5 dload_unsupported_logged || fatal "${DLOAD_MODE}: missing unsupported-mode log"
	cpu_metrics_observe "$((dload_interval * 2))" 0.5 assert_dload_unsupported \
		|| fatal "${DLOAD_MODE}: unsupported mode saved events or changed lifecycle status"
	dload_stop
	skip "dload unsupported-mode behavior verified; functional/ES cases require Legacy cgroup (actual=${DLOAD_MODE})"
fi

require_commands docker crictl nsenter dmsetup losetup mkfs.ext4 modprobe truncate mount umount
docker info > "${DLOAD_DIR}/docker-info.log" 2>&1 || skip "Docker is unavailable for the ES upload test"
if [[ ! -d /sys/module/dm_delay ]]; then
	modprobe dm_delay > "${DLOAD_DIR}/dm-delay-module.log" 2>&1 || skip "dm-delay target is unavailable"
	dload_module_loaded=true
fi
dmsetup targets > "${DLOAD_DIR}/dm-targets.txt"
grep -q '^delay ' "${DLOAD_DIR}/dm-targets.txt" || skip "device-mapper delay target is unavailable"

cpu_load_prepare_image
DLOAD_CPU_ROOT=$(findmnt -rn -t cgroup -O cpu -o TARGET) || skip "v1 CPU cgroup controller is not mounted"
DLOAD_NODE=$(kubelet_pods_json | jq -er '[.items[].spec.nodeName] | unique | if length == 1 then .[0] else error("cannot identify local node") end')
readonly DLOAD_CPU_ROOT DLOAD_NODE

dload_device_dir="${DLOAD_DIR}/device"
mkdir -p "${dload_device_dir}/disk"
truncate -s 32M "${dload_device_dir}/disk.img"
dload_loop=$(losetup --find --show "${dload_device_dir}/disk.img") || skip "no usable loop device"
dmsetup --noudevsync create "${DLOAD_DM}" --table "0 ${DLOAD_SECTORS} delay ${dload_loop} 0 0 ${dload_loop} 0 0"
dload_mapper_created=true
dmsetup mknodes "${DLOAD_DM}"
mkfs.ext4 -q -F "/dev/mapper/${DLOAD_DM}"
# The runner has a private mount namespace; kubelet must see the same filesystem.
nsenter --mount=/proc/1/ns/mnt -- mount -t ext4 -o nosuid,nodev,noatime \
	"/dev/mapper/${DLOAD_DM}" "${dload_device_dir}/disk"
dload_mounted=true
printf 'mapper=%s loop=%s mount=%s cgroup_mode=%s\n' "${DLOAD_DM}" "${dload_loop}" \
	"${dload_device_dir}/disk" "${DLOAD_MODE}" > "${DLOAD_DIR}/device.txt"

storage_start elasticsearch_v8
storage_request "${DLOAD_DIR}/index-created.json" -X PUT "${STORAGE_ADDR}/${DLOAD_INDEX}" -H 'Content-Type: application/json' \
	--data '{"settings":{"number_of_shards":1,"number_of_replicas":0}}'
assert_storage_index_created "${DLOAD_DIR}/index-created.json"

for dload_case in positive high-threshold cooldown debug classified disabled restart kill-recovery pod-lifecycle; do
	dload_run_case "${dload_case}"
	log_info "PASS: dload ${dload_case}"
done
