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

# Keep delayed IO and Pod cleanup together so partial setup can unwind.
set -euo pipefail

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

dload_cleanup() {
	local status=$?
	trap - EXIT
	cpu_metrics_stop_queries
	if [[ ${dload_mapper_created} == true ]]; then
		dload_delay 0 || status=1
	fi
	kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" -l "${DLOAD_LABEL}" \
		--ignore-not-found --timeout=30s || status=1
	huatuo_bamai_stop || status=1
	storage_dump_logs || status=1
	storage_stop || status=1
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
	if [[ -n ${dload_device_dir} ]]; then
		if [[ ${dload_mounted} == false && ${dload_mapper_created} == false && -z ${dload_loop} ]]; then
			rm -f "${dload_device_dir}/disk.img" || status=1
			rmdir "${dload_device_dir}/disk" "${dload_device_dir}" || status=1
		else
			log_error "block-device cleanup incomplete; backing image retained at ${dload_device_dir}"
			status=1
		fi
	fi
	log_info "dload artifacts: ${DLOAD_DIR}; cleanup status=${status}"
	exit "${status}"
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

dload_blocked() {
	dload_snapshot "${dload_work}/blocked.json" || return 1
	jq -e '.stats.nr_uninterruptible == 4
		and ([.tasks[] | select(.state == "D")] | length == 4 and all(.[]; .stack | length > 0))' \
		"${dload_work}/blocked.json" > /dev/null
}

dload_complete() {
	kubectl --request-timeout=5s logs -n "${DLOAD_NS}" "${dload_pod}" > "${dload_work}/pod.log" || return 1
	grep -Fxq 'complete' "${dload_work}/pod.log"
}

dload_workers_gone() {
	local tid
	while read -r tid; do
		[[ ! -d /proc/${tid} ]] || return 1
	done < <(jq -r '.tasks[] | select(.state == "D") | .tid' "${dload_work}/blocked.json")
}

dload_reference_stop() {
	if [[ -n ${dload_reference_pid} ]]; then
		kill -TERM "${dload_reference_pid}" 2> /dev/null || true
		wait "${dload_reference_pid}" 2> /dev/null || true
		dload_reference_pid=""
	fi
}

dload_case_cleanup() {
	local status=$?
	trap - EXIT
	if [[ ${status} -ne 0 ]]; then
		# Preserve blocked tasks before releasing IO or deleting the Pod.
		if [[ -n ${dload_cgroup:-} ]]; then
			timeout 5 "${SYSBENCH_BIN}" --loadavg sample --cgroup "${dload_cgroup}" \
				> "${HUATUO_BAMAI_TEST_TMPDIR}/tasks-failure.json" \
				2> "${HUATUO_BAMAI_TEST_TMPDIR}/tasks-failure.err" || true
		fi
		if [[ -n ${dload_pod:-} ]]; then
			kubectl --request-timeout=5s logs -n "${DLOAD_NS}" "${dload_pod}" \
				> "${HUATUO_BAMAI_TEST_TMPDIR}/pod-failure.log" 2>&1 || true
		fi
		kubectl --request-timeout=10s describe pod -n "${DLOAD_NS}" -l "${DLOAD_LABEL}" \
			> "${HUATUO_BAMAI_TEST_TMPDIR}/pods-failure.txt" 2>&1 || true
	fi
	cpu_metrics_stop_queries
	dload_delay 0 || status=1
	dload_reference_stop
	kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" -l "${DLOAD_LABEL}" \
		--ignore-not-found --timeout=30s || status=1
	huatuo_bamai_stop || status=1
	if [[ ${status} -eq 0 ]]; then
		assert_dload_logs
	fi
	exit "${status}"
}
