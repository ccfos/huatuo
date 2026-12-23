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

# Own the delayed block device and Pod used to generate real D-state tasks.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_cpu_metrics.sh"
source "${ROOT_DIR}/integration/lib_cgroup.sh"
source "${ROOT_DIR}/e2e/lib.sh"
source "${ROOT_DIR}/e2e/lib_cpu_load.sh"

readonly DLOAD_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/dload"
readonly DLOAD_NS="${BUSINESS_POD_NS}"
readonly DLOAD_PREFIX="dload-${BASHPID}-${RANDOM}"
readonly DLOAD_LABEL="app=${DLOAD_PREFIX}"
readonly DLOAD_DM="huatuo-${DLOAD_PREFIX}"
readonly DLOAD_SECTORS=65536

dload_loop=""
dload_mapper_created=false
dload_mounted=false
dload_module_loaded=false
dload_device_dir="${DLOAD_DIR}/device"

dload_interval=1
dload_threshold=1
dload_cooldown=2
dload_debug=false
dload_disabled=false
dload_profiling=true
dload_issues='[]'

dload_fixture_start() {
	local mode=${HUATUO_TEST_CGROUP_MODE}
	[[ ${mode} == legacy ]] || skip "dload workload requires Legacy cgroup (actual=${mode})"
	require_commands kubectl jq timeout findmnt crictl nsenter dmsetup losetup mkfs.ext4 modprobe truncate mount umount
	require_readable "${KUBELET_CERT}" "${KUBELET_KEY}"
	mkdir -p "${DLOAD_DIR}"
	chmod 755 "${DLOAD_DIR}"
	uname -a > "${DLOAD_DIR}/kernel.txt"
	"${HUATUO_BAMAI_BIN}" --version > "${DLOAD_DIR}/bamai-version.txt"
	cpu_metrics_prepare
	DLOAD_CPU_ROOT=$(findmnt -rn -t cgroup -O cpu -o TARGET) || skip "v1 CPU cgroup controller is not mounted"
	if [[ ! -d /sys/module/dm_delay ]]; then
		modprobe dm_delay > "${DLOAD_DIR}/dm-delay-module.log" 2>&1 || skip "dm-delay target is unavailable"
		dload_module_loaded=true
	fi
	dmsetup targets > "${DLOAD_DIR}/dm-targets.txt"
	grep -q '^delay ' "${DLOAD_DIR}/dm-targets.txt" || skip "device-mapper delay target is unavailable"
	cpu_load_prepare_image
	DLOAD_NODE=$(kubelet_pods_json | jq -er '[.items[].spec.nodeName] | unique | if length == 1 then .[0] else error("cannot identify local node") end')
	readonly DLOAD_CPU_ROOT DLOAD_NODE
	local kubelet_port=${KUBELET_PODS_API##*:}
	readonly DLOAD_KUBELET_PORT=${kubelet_port%%/*}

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
		"${dload_device_dir}/disk" "${mode}" > "${DLOAD_DIR}/device.txt"
}

dload_delay() {
	# Suspend flushes pending delayed reads before replacing the test-only table.
	log_info "dload device: read_delay_ms=$1"
	timeout 15 dmsetup --noudevsync suspend --noflush --nolockfs "${DLOAD_DM}" \
		|| {
			log_error "cannot suspend test mapper ${DLOAD_DM}"
			return 1
		}
	timeout 15 dmsetup --noudevsync reload "${DLOAD_DM}" \
		--table "0 ${DLOAD_SECTORS} delay ${dload_loop} 0 $1 ${dload_loop} 0 0" \
		|| {
			log_error "cannot reload test mapper ${DLOAD_DM}"
			return 1
		}
	timeout 15 dmsetup --noudevsync resume "${DLOAD_DM}" \
		|| {
			log_error "cannot resume test mapper ${DLOAD_DM}"
			return 1
		}
}

dload_remove_mapper() {
	# Pod deletion can precede kubelet's release of the filesystem mount.
	timeout 3 dmsetup --noudevsync remove "${DLOAD_DM}" > "${DLOAD_DIR}/dm-remove.log" 2>&1
}

dload_delete_pods() {
	kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" -l "${DLOAD_LABEL}" \
		--ignore-not-found --timeout=30s
}

dload_fixture_cleanup() {
	local status=0
	if [[ ${dload_mapper_created} == true ]]; then
		dload_delay 0 || status=1
		dload_delete_pods || status=1
	fi
	huatuo_bamai_stop || status=1
	if [[ ${dload_mounted} == true ]]; then
		if nsenter --mount=/proc/1/ns/mnt -- timeout 15 umount "${dload_device_dir}/disk"; then
			dload_mounted=false
		else
			status=1
		fi
	fi
	if [[ ${dload_mapper_created} == true ]]; then
		if wait_until 30 1 dload_remove_mapper; then
			dload_mapper_created=false
		else
			log_error "test mapper ${DLOAD_DM} remains busy; inspect ${DLOAD_DIR}/dm-remove.log and ${dload_device_dir}/disk"
			status=1
		fi
	fi
	if [[ -n ${dload_loop} && ${dload_mapper_created} == false ]]; then
		if losetup --detach "${dload_loop}"; then
			dload_loop=""
		else
			status=1
		fi
	fi
	if [[ ${dload_module_loaded} == true && ${dload_mapper_created} == false ]]; then
		modprobe -r dm_delay || status=1
	fi
	if [[ -d ${dload_device_dir} ]]; then
		if [[ ${dload_mounted} == false && ${dload_mapper_created} == false && -z ${dload_loop} ]]; then
			rm -f "${dload_device_dir}/disk.img" || status=1
			rmdir "${dload_device_dir}/disk" "${dload_device_dir}" || status=1
		else
			log_error "block-device cleanup incomplete; backing image retained at ${dload_device_dir}"
			status=1
		fi
	fi
	log_info "dload artifacts: ${DLOAD_DIR}; fixture cleanup status=${status}"
	return "${status}"
}

dload_pod_ready() {
	kubectl --request-timeout=5s logs -n "${DLOAD_NS}" "${dload_pod}" \
		| grep -Fxq 'ready'
}

dload_create_pod() {
	local suffix=$1
	dload_pod="${DLOAD_PREFIX}-${suffix}"
	dload_work="${HUATUO_BAMAI_TEST_TMPDIR}/${suffix}"
	mkdir -p "${dload_work}"
	chmod 755 "${HUATUO_BAMAI_TEST_TMPDIR}" "${dload_work}"
	jq -n --arg name "${dload_pod}" --arg ns "${DLOAD_NS}" --arg app "${DLOAD_PREFIX}" \
		--arg node "${DLOAD_NODE}" --arg image "${CPU_LOAD_IMAGE}" --arg work "${dload_work}" \
		--arg disk "${dload_device_dir}/disk" '
		{apiVersion: "v1", kind: "Pod", metadata: {name: $name, namespace: $ns, labels: {app: $app}},
		 spec: {nodeName: $node, restartPolicy: "Never", terminationGracePeriodSeconds: 2,
		   containers: [{name: "worker", image: $image, imagePullPolicy: "Never",
		     command: ["sh", "-ec", "
		       trap \"exit 0\" TERM INT
		       stress-ng --version
		       echo ready
		       while [ ! -e /work/go ]; do sleep 0.1; done
		       stress-ng --hdd 4 --hdd-bytes 4M --hdd-write-size 4K --hdd-opts direct \\
			 --temp-path /delayed --timeout 120s --abort --metrics-brief &
		       pid=$!
		       trap \"kill -TERM $pid; wait $pid; exit 0\" TERM INT
		       while [ ! -e /work/stop ]; do
			 kill -0 \"$pid\" || { wait \"$pid\"; echo \"stress-ng exited before stop\" >&2; exit 1; }
			 sleep 0.1
		       done
		       kill -TERM \"$pid\"
		       wait \"$pid\"
		       trap \"exit 0\" TERM INT
		       echo complete
		       sleep 600
		     "],
		     resources: {requests: {cpu: "100m", memory: "16Mi"}, limits: {cpu: "500m", memory: "64Mi"}},
		     volumeMounts: [{name: "work", mountPath: "/work", readOnly: true},
		       {name: "disk", mountPath: "/delayed"}]}],
		   volumes: [{name: "work", hostPath: {path: $work, type: "Directory"}},
		     {name: "disk", hostPath: {path: $disk, type: "Directory"}}]}}
	' > "${dload_work}/pod.json"
	kubectl --request-timeout=20s create -f "${dload_work}/pod.json"
	kubectl wait --for=condition=Ready pod -n "${DLOAD_NS}" "${dload_pod}" --timeout=90s
	wait_until 15 0.5 dload_pod_ready || fatal "stress-ng controller did not initialize in ${dload_pod}"
	assert_huatuo_bamai_containers_present "${DLOAD_NS}" "^${dload_pod}$" 1
	dload_id=$(kubelet_container_ids "${DLOAD_NS}" "^${dload_pod}$")
	dload_cgroup=$(cgroup_find_container "${DLOAD_CPU_ROOT}" "${dload_id}") || fatal "cannot find Pod CPU cgroup"
	printf 'pod=%s id=%s cgroup=%s\n' "${dload_pod}" "${dload_id}" "${dload_cgroup}" \
		| tee "${dload_work}/target.txt"
}

dload_snapshot() {
	"${SYSBENCH_BIN}" --loadavg sample --cgroup "${dload_cgroup}" > "$1"
}
dload_baseline_ready() {
	local file=$1
	dload_snapshot "${file}" || return 1
	jq -e '.stats.nr_uninterruptible == 0 and (.tasks | length > 0)
		and all(.tasks[]; .state != "D")' "${file}" > /dev/null
}
