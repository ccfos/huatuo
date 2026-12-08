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
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"

readonly CURL_TIMEOUT=(--connect-timeout 2 --max-time 5)
readonly DLOAD_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/dload"
readonly DLOAD_NS="${BUSINESS_POD_NS}"
readonly DLOAD_PREFIX="dload-${BASHPID}-${RANDOM}"
readonly DLOAD_LABEL="app=${DLOAD_PREFIX}"
readonly DLOAD_INDEX="huatuo_e2e_${DLOAD_PREFIX}"
readonly DLOAD_DM="huatuo-${DLOAD_PREFIX}"
readonly DLOAD_SECTORS=65536
readonly DLOAD_API_TOKEN=e2e-dload-admin
readonly DLOAD_REJECTING_INDEX="${DLOAD_INDEX}_reject"
dload_index=$DLOAD_INDEX
dload_interval=1
dload_threshold=1
dload_cooldown=2
dload_debug=false
dload_disabled=false
dload_profiling=true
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
	huatuo_apiserver_stop "${DLOAD_DIR}/apiserver" || status=1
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

dload_status() {
	local enabled=1
	[[ ${dload_disabled} != true ]] || enabled=0
	assert_cpu_tracing_status dload "${enabled}"
}

assert_dload_query() {
	local enabled=1
	[[ ${dload_disabled} != true ]] || enabled=0
	assert_cpu_tracing_metrics dload "${enabled}" "$1"
}

dload_concurrent_status() {
	cpu_metrics_query_batch "${dload_work}" 3 3 assert_dload_query \
		|| fatal "concurrent dload metrics queries failed; inspect query files"
	cpu_metrics_read "${dload_work}/metrics.json"
}

assert_dload_logs() {
	local log_file="${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
	local expected='creation is not yet reflected by kubelet|msg="lost BPF perf event samples".*func="internal/pod[.]cgroupCssEventSyncHandler[.]func1"'
	assert_huatuo_bamai_log_clean || return 1

	# Shutdown can cancel a snapshot before it reaches storage.
	expected+='|msg="dload profile publication failed".*profile_error="context canceled"'
	# Only the rejecting index should produce a rejected-profile warning.
	if [[ $dload_index == "$DLOAD_REJECTING_INDEX" ]]; then
		expected+='|msg="dload profile publication failed"|profiling_store_service: handler:.*(mapper_parsing_exception|document_parsing_exception)'
	fi

	awk -v expected="$expected" '
		/level="?warn|"level":"warn"/ && $0 !~ expected {
			print > "/dev/stderr"
			unexpected = 1
		}
		END { exit unexpected ? 1 : 0 }
	' "$log_file" || return 1
}

dload_start() {
	integration_huatuo_bamai_start write_config_bamai_dload_autotracing --region e2e
	wait_until 10 0.5 dload_status || fatal "dload lifecycle metrics are incorrect"
}

dload_stop() {
	assert_huatuo_bamai_shutdown_with_signal TERM
	assert_dload_logs || fatal "dload daemon logged an unexpected failure"
}

# Constructor validation must fail before any Pod or IO workload is created.
assert_dload_invalid_config() (
	local name=$1 expected=$2 status=0
	HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/invalid-${name}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	case ${name} in
	interval) dload_interval=-1 ;;
	threshold) dload_threshold=-1 ;;
	cooldown) dload_cooldown=-1 ;;
	esac
	write_config_bamai_dload_autotracing > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
	timeout 15 "${HUATUO_BAMAI_BIN}" --region e2e --disable-kubelet \
		--config-dir "${HUATUO_BAMAI_TEST_TMPDIR}" --config bamai.conf \
		> "${HUATUO_BAMAI_TEST_TMPDIR}/expected-error.log" 2>&1 || status=$?
	((status != 0 && status != 124 && status != 137)) || fatal "${name}: invalid config did not fail promptly"
	grep -Fq "${expected}" "${HUATUO_BAMAI_TEST_TMPDIR}/expected-error.log" \
		|| fatal "${name}: missing expected configuration error: ${expected}"
	log_info "dload: rejected negative ${name}"
)

assert_dload_invalid_config interval 'dload sampling interval must be positive'
assert_dload_invalid_config threshold 'dload threshold must be non-negative'
assert_dload_invalid_config cooldown 'dload tracing interval must be non-negative'

dload_unsupported_logged() {
	grep -Fq 'skipping dload tracing because cgroup v2 lacks load statistics' \
		"${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
}

assert_dload_unsupported() {
	[[ ! -s ${HUATUO_BAMAI_TEST_TMPDIR}/events/dload ]] && dload_status
}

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

require_commands docker crictl nsenter dmsetup losetup mkfs.ext4 modprobe truncate mount umount python3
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

# Reject profiling documents while accepting text events in the same index.
storage_request "${DLOAD_DIR}/reject-index-created.json" -X PUT "${STORAGE_ADDR}/${DLOAD_REJECTING_INDEX}" \
	-H 'Content-Type: application/json' \
	--data '{"settings":{"number_of_shards":1,"number_of_replicas":0},"mappings":{"properties":{"profile_data":{"type":"keyword"}}}}'
assert_storage_index_created "${DLOAD_DIR}/reject-index-created.json"

write_config_apiserver_dload() {
	API_TOKEN=$DLOAD_API_TOKEN write_config_apiserver_base
	write_config_apiserver_elasticsearch "${STORAGE_ADDR}" "${STORAGE_USERNAME}" "${STORAGE_PASSWORD}" "${DLOAD_INDEX}"
}

dload_start_apiserver() {
	local HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/apiserver"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	integration_huatuo_apiserver_start write_config_apiserver_dload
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

dload_local_events() {
	if [[ -s ${HUATUO_BAMAI_TEST_TMPDIR}/events/dload ]]; then
		jq -s --arg id "${dload_id}" --argjson debug "${dload_debug}" \
			'[.[] | select($debug or .container_id == $id)]' \
			"${HUATUO_BAMAI_TEST_TMPDIR}/events/dload"
	else
		printf '[]\n'
	fi
}

dload_local_ready() {
	dload_local_events > "${dload_work}/local.json" || return 1
	jq -e --argjson count "${1:-1}" 'length >= $count' "${dload_work}/local.json" > /dev/null
}

dload_debug_ready() {
	dload_local_events > "${dload_work}/local.json" || return 1
	jq -e --argjson cooldown "${dload_cooldown}" '
		def event_time:
			capture("^(?<seconds>[^.]+)(?<fraction>\\.[0-9]+)?Z$") |
			(.seconds + "Z" | fromdateiso8601) + ((.fraction // "0") | tonumber);
		any(.[]; .tracer_data.dload_avg <= .tracer_data.threshold)
		and (group_by(.container_id) | any(.[];
			map(.started_timestamp | event_time) | sort |
			. as $times | any(range(1; length); . as $i |
				($times[$i] - $times[$i - 1]) as $elapsed | $elapsed > 0 and $elapsed < $cooldown)))
	' "${dload_work}/local.json" > /dev/null 2> "${dload_work}/debug-check.err"
}

dload_remote_events() {
	local query
	if [[ ${dload_debug} == true ]]; then
		# Other phases share the index; only this instance's local IDs belong here.
		query=$(dload_local_events | jq '
			{size: 1000, query: {bool: {filter: [{term: {"tracer_name.keyword": "dload"}}, {term: {"tracer_type.keyword": "autotracing"}}, {ids: {values: map(.tracer_id)}}]}}}')
	else
		query=$(jq -n --arg id "${dload_id}" \
			'{size: 1000, query: {bool: {filter: [{term: {"tracer_name.keyword": "dload"}}, {term: {"tracer_type.keyword": "autotracing"}}, {term: {"container_id.keyword": $id}}]}}}')
	fi
	storage_request "${dload_work}/search.json" -X POST "${STORAGE_ADDR}/${dload_index}/_search" \
		-H 'Content-Type: application/json' --data "${query}" \
		|| return 1
	jq -e '._shards.failed == 0 and .timed_out == false and .hits.total.relation == "eq"
		and .hits.total.value == (.hits.hits | length)
		and all(.hits.hits[]; ._id == ._source.tracer_id)' "${dload_work}/search.json" > /dev/null || return 1
	jq '[.hits.hits[]._source]' "${dload_work}/search.json" > "${dload_work}/remote.json"
}

dload_remote_ready() {
	dload_remote_events || return 1
	jq -e 'length > 0' "${dload_work}/remote.json" > /dev/null
}

dload_log_events() {
	local phase=$1 line
	jq -r --arg phase "${phase}" '
		sort_by(.started_timestamp)[] |
		"dload event: phase=\($phase) pod=\(.container_hostname) tracer_id=\(.tracer_id) " +
		"started_at=\(.started_timestamp) nr_uninterruptible=\(.tracer_data.nr_uninterruptible) " +
		"dload_avg=\(.tracer_data.dload_avg) threshold=\(.tracer_data.threshold) " +
		"known_issue=\(.tracer_data.known_issue)"
	' "${dload_work}/local.json" | while IFS= read -r line; do
		log_info "${line}"
	done
}

dload_log_reference() {
	log_info "$(jq -r --arg phase "$1" --arg pod "${dload_pod}" '
		"dload reference: phase=\($phase) pod=\($pod) " +
		"nr_uninterruptible=\(.stats.nr_uninterruptible) " +
		"proc_D=\([.tasks[] | select(.state == "D")] | length)"
	' "${dload_work}/blocked.json")"
}

dload_verify_storage() {
	local phase=$1 expected=ready
	dload_local_events > "${dload_work}/local.json"
	dload_log_events "${phase}"
	case $phase in
	high-threshold | disabled) expected=absent ;;
	local-file | profile-disabled) expected=disabled ;;
	publish-failure) expected=failed ;;
	esac

	if [[ $phase == local-file ]]; then
		dload_verify_profile_storage "$expected"
		return
	fi
	storage_request "${dload_work}/refresh.json" -X POST "${STORAGE_ADDR}/${dload_index}/_refresh"
	jq -e '._shards.failed == 0' "${dload_work}/refresh.json" > /dev/null || fatal "ES refresh failed"
	dload_remote_events || fatal "cannot query dload events from ES; inspect search.json/search.json.err"
	jq -e --slurpfile remote "${dload_work}/remote.json" '
		(length == (map(.tracer_id) | unique | length))
		and (sort_by(.tracer_id) == ($remote[0] | sort_by(.tracer_id)))
	' "${dload_work}/local.json" > /dev/null || fatal "local/ES dload event IDs or contents differ"
	log_info "dload storage: phase=${phase} pods=$(jq -c 'map(.container_hostname) | unique' "${dload_work}/local.json") local=$(jq length "${dload_work}/local.json") ES=$(jq length "${dload_work}/remote.json")"
	dload_verify_profile_storage "$expected"
}

assert_dload_profile_states() {
	local events=$1 expected=$2
	jq -e --arg expected "$expected" '
		def ready:
			.tracer_data.profile_status == "ready" and
			.tracer_data.profile_id == .tracer_id and
			(.tracer_data.profile_error // "") == "" and
			(.tracer_data.profile_from_ms | type) == "number" and
			(.tracer_data.profile_to_ms | type) == "number" and
			.tracer_data.profile_from_ms < .tracer_data.profile_to_ms;
		def no_link:
			.tracer_data | (has("profile_id") or has("profile_from_ms") or has("profile_to_ms")) | not;
		if $expected == "absent" then length == 0
		elif $expected == "disabled" then
			length > 0 and all(.[]; no_link and .tracer_data.profile_status == "disabled" and
				(.tracer_data.profile_error // "") == "")
		elif $expected == "failed" then
			def rejected: .tracer_data.profile_error | startswith("dload profile commit:");
			(map(select(rejected)) | length) >= 2 and
			all(.[]; no_link and .tracer_data.profile_status == "failed" and
				(rejected or (.tracer_data.profile_error | contains("context canceled"))))
		elif $expected == "ready" then
			any(.[]; ready) and all(.[]; ready or (no_link and
				(.tracer_data | (.profile_status == "empty" and (.profile_error // "") == "") or
				(.profile_status == "failed" and (.profile_error | contains("context canceled"))))))
		else false
		end
	' "$events" > /dev/null || return 1
}

assert_dload_profile_documents() {
	local events=$1 profiles=$2 publications=$3
	jq -es '
		.[0] as $events | .[1].hits.hits as $profiles | .[2].hits.hits as $publications |
		all(.[1:][];
			.timed_out == false and ._shards.failed == 0 and .hits.total.relation == "eq" and
			.hits.total.value == (.hits.hits | length)) and
		all($events[]; . as $event |
			[ $profiles[]._source | select(.tracer_id == $event.tracer_id) ] as $matching |
			[ $publications[] | select(._id == ("profiling-publication:" + $event.tracer_id)) ] as $markers |
			if $event.tracer_data.profile_status == "ready" then
				($matching | length) == 1 and ($markers | length) == 1 and
				($matching[0] | . as $profile |
					.tracer_name == "dload" and .tracer_type == "profiling" and
					.profile_data.profile_type == $event.tracer_data.profile_type and
					all(["container_id", "container_hostname", "hostname", "region", "started_timestamp"][];
						. as $field | $profile[$field] == $event[$field]))
			elif ($event.tracer_data.profile_status == "failed" and
				($event.tracer_data.profile_error | contains("context canceled"))) then
				true
			else $matching == [] and $markers == []
			end)
	' "$events" "$profiles" "$publications" > /dev/null || return 1
}

dload_verify_profile_storage() {
	local expected=$1 query events="${dload_work}/local.json"
	assert_dload_profile_states "$events" "$expected" \
		|| fatal "unexpected dload profile states for $expected; inspect $events"
	if [[ $expected == absent || $expected == disabled || $expected == failed ]]; then
		query=$(jq -nc --arg container "${dload_id}" '
			{query:{bool:{filter:[
				{term:{"tracer_type.keyword":"profiling"}},
				{term:{"tracer_name.keyword":"dload"}},
				{term:{"container_id.keyword":$container}}]}}}')
		storage_request "${dload_work}/profiles.json" -X POST "${STORAGE_ADDR}/${dload_index}/_search" \
			-H 'Content-Type: application/json' --data "$query"
		jq -e '.timed_out == false and ._shards.failed == 0 and .hits.total.value == 0' \
			"${dload_work}/profiles.json" > /dev/null \
			|| fatal "unexpected stored dload profile for $expected; inspect profiles.json"
		if [[ $expected == absent ]]; then
			return
		fi
	else
		query=$(jq '{size:1000,query:{bool:{filter:[
			{term:{"tracer_type.keyword":"profiling"}},
			{terms:{"tracer_id.keyword":map(.tracer_id)}}]}}}' "$events")
		storage_request "${dload_work}/profiles.json" -X POST "${STORAGE_ADDR}/${dload_index}/_search" \
			-H 'Content-Type: application/json' --data "$query"
	fi

	query=$(jq '{size:1000,query:{ids:{values:map("profiling-publication:" + .tracer_id)}}}' "$events")
	storage_request "${dload_work}/publications.json" -X POST "${STORAGE_ADDR}/${dload_index}/_search" \
		-H 'Content-Type: application/json' --data "$query"
	assert_dload_profile_documents "$events" "${dload_work}/profiles.json" "${dload_work}/publications.json" \
		|| fatal "dload event and profile publication differ; inspect ${dload_work}"
}

dload_verify_flamegraph() {
	local event="${dload_work}/profile-event.json" weights="${dload_work}/root-weights.json"
	local mode expected query result
	# Select a ready event that captured the same known worker in both scopes.
	jq -e --slurpfile blocked "${dload_work}/blocked.json" '
		first(.[] | select(.tracer_data.profile_status == "ready") |
			(.tracer_data.stack | split("stacktrace of D task in host:")) as $parts |
			select(($parts | length) == 2 and any($blocked[0].tasks[] | select(.state == "D");
				"Comm: stress-ng-hdd\tPid: \(.tid)\n" as $worker |
				all($parts[]; contains($worker)))))
	' "${dload_work}/blocked-events.json" > "$event" \
		|| fatal "no matching ready dload event has the known worker in both scopes; inspect blocked-events.json"

	# Count task records from the event. Frame ordering and pprof encoding are covered by Go tests.
	jq '
		def tasks: split("\n") | map(select(startswith("Comm: "))) | length;
		.container_hostname as $pod | (.tracer_data.stack | split("stacktrace of D task in host:")) as $parts |
		{($pod + "[stack_scope=container]"): ($parts[0] | tasks),
		 "host[stack_scope=host]": ($parts[1] | tasks)}
	' "$event" > "$weights"
	for mode in all container host; do
		expected=$(jq -c --arg mode "$mode" 'with_entries(select($mode == "all" or
			(.key | endswith("[stack_scope=" + $mode + "]"))))' "$weights")
		query=$(jq -nc --arg mode "$mode" --slurpfile event "$event" '
			$event[0] as $e |
			{profileTypeID:$e.tracer_data.profile_type,
			 labelSelector:("{scope=\"container\",region=" + ($e.region|tojson) + ",hostname=" + ($e.hostname|tojson) +
				",container_id=" + ($e.container_id|tojson) + ",id=" + ($e.tracer_data.profile_id|tojson) +
				(if $mode == "all" then "" else ",stack_scope=" + ($mode|tojson) end) + "}"),
			 start:($e.tracer_data.profile_from_ms|tostring),end:($e.tracer_data.profile_to_ms|tostring)}')
		result="${dload_work}/flamegraph-${mode}.json"
		assert_profile_query "$APISERVER_ADDR" "$DLOAD_API_TOKEN" SelectMergeStacktraces "$query" "$result"
		jq -e --argjson expected "$expected" '.flamegraph as $g |
			(($g.levels[1].values // []) | [range(0;length;4) as $i |
				{key:$g.names[.[$i+3]],value:.[$i+1]}] | from_entries) as $roots |
			$roots == $expected and (($g.levels[1].values // [])|length) == 4*($expected|length) and
			($g.total|tonumber) == ([$expected[]]|add)' "$result" > /dev/null \
			|| fatal "dload $mode query roots or counts differ from the event; inspect $result"
	done
}

assert_dload_dashboard_link() {
	jq -e '
		[.. | objects | select(.matcher?.options == "profile_id") | .properties[]? |
			select(.id == "links") | .value[]? | select(.title == "View dload flame graph") | .url] |
		length == 1 and (.[0] | split("?") | length == 2 and
			.[0] == "/d/continuous-profiling/continuous-profiling" and
			(.[1] | split("&") | map(capture("^(?<key>[^=]+)=(?<value>.*)$")) |
				(group_by(.key) | all(.[]; length == 1)) and (from_entries |
					.["var-region"] == "${__data.fields.region:percentencode}" and
					.["var-hostname"] == "${__data.fields.hostname:percentencode}" and
					.["var-scope"] == "_exists_%3Acontainer_id" and
					.["var-container_id"] == "${__data.fields.container_id:percentencode}" and
					.["var-type"] == "dload%3Atasks%3Acount%3Atasks%3Acount" and
					.["var-task_id"] == "${__value.raw:percentencode}" and
					.from == "${__data.fields[\"tracer_data.profile_from_ms\"]:raw}" and
					.to == "${__data.fields[\"tracer_data.profile_to_ms\"]:raw}")))
	' "${ROOT_DIR}/build/docker/grafana/dashboards/autotracing-event.json" > /dev/null || return 1
}

dload_baseline_ready() {
	local file=$1
	dload_snapshot "${file}" || return 1
	jq -e '.stats.nr_uninterruptible == 0 and (.tasks | length > 0)
		and all(.tasks[]; .state != "D")' "${file}" > /dev/null
}

assert_dload_debug_idle() {
	local file=$1 count
	count=$(jq -er '.stats.nr_uninterruptible' "${file}")
	assert_eq "${count}" 0 "debug-mode D task count" \
		|| fatal "debug test unexpectedly generated D tasks: expected=0 actual=${count}; inspect ${file}"
}

assert_dload_event_count() {
	local phase=$1 expected=$2 count
	count=$(jq -er 'length' "${dload_work}/local.json")
	assert_eq "${count}" "${expected}" "${phase} event count" \
		|| fatal "${phase}: expected=${expected} events actual=${count}; inspect ${dload_work}/local.json"
}

assert_dload_events() {
	local issue=$1
	jq -e --arg id "${dload_id}" --arg pod "${dload_pod}" --arg ns "${DLOAD_NS}" \
		--arg host "$(hostname)" --arg issue "${issue}" --argjson threshold "${dload_threshold}" \
		--argjson debug "${dload_debug}" '
		def count: type == "number" and . >= 0 and floor == .;
		def text: type == "string" and length > 0;
		def timestamp: type == "string" and test("^[0-9]{4}-.*Z$");
		length > 0 and all(.[];
			.tracer_name == "dload" and .tracer_type == "autotracing"
			and (if $debug then
				[.container_id, .container_hostname, .container_namespace] | all(.[]; text)
			else .container_id == $id and .container_hostname == $pod and .container_namespace == $ns end)
			and .hostname == $host and .region == "e2e"
			and (.tracer_id | type == "string" and length > 0)
			and (.container_type | type == "string" and length > 0)
			and (.container_qos | type == "string" and length > 0)
			and (.started_timestamp | timestamp) and (.uploaded_timestamp | timestamp)
			and .uploaded_timestamp >= .started_timestamp
			and (.tracer_data |
				.threshold == $threshold
				and (if $debug then .known_issue | text else .known_issue == $issue end)
				and ([.nr_sleeping, .nr_running, .nr_stopped, .nr_uninterruptible, .nr_iowait] | all(.[]; count))
				and (.load_avg | type == "number" and . >= 0)
				and (.dload_avg | type == "number" and . >= 0)
				and ($debug or .dload_avg > $threshold)
				and (.stack | type == "string")))
	' "${dload_work}/local.json" > /dev/null || fatal "invalid dload event metadata or data; inspect local.json"
	if [[ ${dload_debug} != true ]]; then
		jq -e --slurpfile blocked "${dload_work}/blocked.json" '
			any(.[]; .tracer_data |
				.nr_uninterruptible > 0 and (.stack | split("stacktrace of D task in host:") |
					length == 2 and (.[0] | contains("stacktrace of D task in cgroup:") and contains("Comm: stress-ng-hdd"))
					and (.[1] as $host | any($blocked[0].tasks[] | select(.state == "D");
						.tid as $tid | $host | contains("Comm: stress-ng-hdd\tPid: \($tid)\n")))))
		' "${dload_work}/blocked-events.json" > /dev/null \
			|| fatal "no pre-release event captured a blocked stress-ng worker in container and host stacks"
	fi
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

dload_change_profile_refresh() {
	local interval=$1 result="${dload_work}/profile-refresh.json"
	storage_request "$result" -X PUT "${STORAGE_ADDR}/${dload_index}/_settings" \
		-H 'Content-Type: application/json' --data "{\"index\":{\"refresh_interval\":$interval}}" || return 1
	jq -e '.acknowledged == true' "$result" > /dev/null || return 1
}

dload_profile_index_count() {
	local result=$1
	storage_request "$result" "${STORAGE_ADDR}/${dload_index}/_stats/indexing" || return 1
	jq -er '._all.primaries.indexing.index_total | select(type == "number")' "$result"
}

dload_profile_waiting_for_refresh() {
	local baseline=$1 current
	# The single sampler must have selected this Pod before the index write counts.
	awk -v id="$dload_id" '
		index($0, "msg=\"dload threshold exceeded\"") &&
			index($0, "container_id=\"" id "\"") { found = 1; exit }
		END { exit !found }
	' "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" || return 1
	current=$(dload_profile_index_count "${dload_work}/pending-profile-index.json") || return 1
	((current > baseline)) || return 1
	dload_local_events > "${dload_work}/before-profile-ack.json" || return 1
	jq -e 'length == 0' "${dload_work}/before-profile-ack.json" > /dev/null
}

dload_case_cleanup() {
	local status=$?
	trap - EXIT
	if [[ $dload_refresh_paused == true ]]; then
		dload_change_profile_refresh null || status=1
	fi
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
		assert_dload_logs || status=1
	fi
	exit "${status}"
}

dload_new_remote_event() {
	dload_remote_events || return 1
	jq -e --slurpfile before "${dload_work}/before-restart.json" '
		map(.tracer_id) - ($before[0] | map(.tracer_id)) | length > 0
	' "${dload_work}/remote.json" > /dev/null
}

assert_dload_idle() {
	dload_snapshot "${dload_work}/idle-sample.json" || return 1
	jq -e '.stats.nr_uninterruptible == 0' "${dload_work}/idle-sample.json" > /dev/null || return 1
	dload_local_events > "${dload_work}/baseline-events.json" || return 1
	jq -e 'length == 0' "${dload_work}/baseline-events.json" > /dev/null || return 1
	dload_remote_events || return 1
	jq -e 'length == 0' "${dload_work}/remote.json" > /dev/null || return 1
	dload_status
}

dload_run_case() (
	local name=$1 issue=none pid started_ms old_id profile_index_count
	HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/${name}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	dload_reference_pid=""
	dload_refresh_paused=false
	trap dload_case_cleanup EXIT
	trap 'exit 143' TERM
	trap 'exit 130' INT
	dload_threshold=1 dload_cooldown=2 dload_debug=false dload_disabled=false dload_profiling=true dload_issues='[]'
	dload_index=$DLOAD_INDEX
	case ${name} in
	high-threshold) dload_threshold=8 ;;
	cooldown | restart | kill-recovery) dload_cooldown=60 ;;
	debug)
		dload_threshold=8 dload_cooldown=60 dload_debug=true
		dload_issues=${DLOAD_FIXTURE_ISSUES}
		;;
	classified)
		dload_threshold=0 dload_cooldown=0
		dload_issues=${DLOAD_FIXTURE_ISSUES}
		issue=e2e-dload
		;;
	disabled) dload_disabled=true ;;
	profile-disabled) dload_profiling=false ;;
	publish-failure) dload_index=$DLOAD_REJECTING_INDEX ;;
	esac
	log_info "dload phase=${name} threshold=${dload_threshold} cooldown=${dload_cooldown} debug=${dload_debug}"
	if [[ $name == local-file ]]; then
		STORAGE_ADDR= dload_start
	else
		dload_start
	fi
	dload_create_pod "${name}"
	# The idle shell can briefly enter D while vfork starts sleep.
	wait_until 5 0.2 dload_baseline_ready "${dload_work}/baseline.json" || {
		jq '{nr_uninterruptible: .stats.nr_uninterruptible, tasks: [.tasks[] | {tid, state}]}' \
			"${dload_work}/baseline.json" >&2
		fatal "container baseline did not settle within 5s; inspect ${dload_work}/baseline.json"
	}
	if [[ ${name} == debug ]]; then
		wait_until 30 0.5 dload_local_ready || fatal "debug mode did not save any container event"
		wait_until 30 0.5 dload_remote_ready || fatal "debug events were not uploaded while bamai was running"
		wait_until 20 0.5 dload_debug_ready \
			|| fatal "debug mode did not bypass threshold/cooldown; inspect ${dload_work}/debug-check.err"
		dload_snapshot "${dload_work}/idle-after.json"
		assert_dload_debug_idle "${dload_work}/idle-after.json"
		dload_concurrent_status
		dload_status
		dload_stop
		dload_verify_storage "${name}"
		assert_dload_events none
		dload_debug_ready || fatal "saved debug events did not bypass threshold/cooldown; inspect ${dload_work}/debug-check.err"
		return
	fi
	cpu_metrics_observe "$((dload_interval * 2))" 0.5 assert_dload_idle \
		|| fatal "idle container has D tasks, unexpected events or invalid lifecycle status"
	timeout 25 "${SYSBENCH_BIN}" --loadavg sample --cgroup "${dload_cgroup}" --duration 18s \
		> "${dload_work}/samples.jsonl" 2> "${dload_work}/reference.err" &
	dload_reference_pid=$!
	dload_delay 1000
	dmsetup table "${DLOAD_DM}" > "${dload_work}/dm-table.txt"
	date -u '+%Y-%m-%dT%H:%M:%S.%NZ' > "${dload_work}/triggered-at.txt"
	if [[ $name == pod-lifecycle ]]; then
		# Hold the profiling visibility barrier until the captured Pod is gone.
		dload_refresh_paused=true
		dload_change_profile_refresh '"-1"' || fatal "cannot pause profile index refresh"
		profile_index_count=$(dload_profile_index_count "${dload_work}/profile-index-baseline.json") \
			|| fatal "cannot read the profile index baseline"
	fi
	touch "${dload_work}/go"
	wait_until 8 0.5 dload_blocked || fatal "direct IO did not produce four netlink-counted D tasks"
	dload_log_reference "${name}"
	if [[ $name == pod-lifecycle ]]; then
		wait_until 8 0.25 dload_profile_waiting_for_refresh "$profile_index_count" \
			|| fatal "profile did not reach storage before the ACK; inspect pending-profile-index.json"
	elif [[ ${name} != high-threshold && ${name} != disabled ]]; then
		local expected_events=1
		[[ $name != publish-failure ]] || expected_events=2
		wait_until 20 0.5 dload_local_ready "$expected_events" || fatal "D tasks did not trigger $expected_events dload events"
		if [[ $name != local-file ]]; then
			wait_until 30 0.5 dload_remote_ready || fatal "dload events were not uploaded while bamai was running"
		fi
	fi
	if [[ $name != pod-lifecycle ]]; then
		dload_concurrent_status
	fi
	if [[ ${name} == restart || ${name} == kill-recovery ]]; then
		cp "${dload_work}/remote.json" "${dload_work}/before-restart.json"
		pid=$(< "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid")
		if [[ ${name} == kill-recovery ]]; then
			kill -KILL "${pid}"
			if wait "${pid}"; then fatal "SIGKILL did not terminate bamai"; else
				[[ $? -eq 137 ]] || fatal "bamai did not exit from SIGKILL"
			fi
			huatuo_bamai_stop
			assert_dload_logs || fatal "dload daemon logged an unexpected failure"
		else
			dload_stop
		fi
		cp "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "${HUATUO_BAMAI_TEST_TMPDIR}/before-restart.log"
		dload_start
		wait_until 20 0.5 dload_new_remote_event || fatal "restarted bamai did not resume dload uploads"
		jq -e --slurpfile before "${dload_work}/before-restart.json" \
			'($before[0] | map(.tracer_id)) - map(.tracer_id) | length == 0' \
			"${dload_work}/remote.json" > /dev/null || fatal "restart lost previously uploaded events"
	fi
	if [[ ${name} == pod-lifecycle ]]; then
		dload_reference_stop
		dload_blocked || fatal "stress-ng workers were no longer blocked before Pod deletion"
		old_id=${dload_id}
		started_ms=$(date +%s%3N)
		kubectl --request-timeout=30s delete pod -n "${DLOAD_NS}" "${dload_pod}" --timeout=20s \
			> "${dload_work}/delete.log" 2>&1
		printf 'deletion_elapsed_ms=%s\n' "$(($(date +%s%3N) - started_ms))" | tee "${dload_work}/deletion.txt"
		dload_workers_gone || fatal "stress-ng worker survived Pod deletion"
		assert_huatuo_bamai_containers_absent 'deleted dload container' "${old_id}"
		dload_change_profile_refresh null || fatal "cannot resume profile index refresh"
		dload_refresh_paused=false
		dload_delay 0
		wait_until 15 0.5 dload_local_ready || fatal "captured text event was lost after Pod deletion"
		dload_concurrent_status
		dload_local_events > "${dload_work}/blocked-events.json"
		dload_verify_storage "${name}"
		assert_dload_events none
		dload_create_pod replacement
		[[ ${dload_id} != "${old_id}" ]] || fatal "replacement Pod reused the old container ID"
		dload_delay 1000
		touch "${dload_work}/go"
		wait_until 8 0.5 dload_blocked || fatal "replacement stress-ng workers did not block"
		dload_log_reference "${name}"
		wait_until 20 0.5 dload_local_ready || fatal "replacement container did not trigger dload"
		wait_until 30 0.5 dload_remote_ready || fatal "replacement event did not reach ES"
	fi
	if [[ -n ${dload_reference_pid} ]]; then
		wait "${dload_reference_pid}" || fatal "reference sampling failed; inspect reference.err"
		dload_reference_pid=""
		jq -se 'any(.[]; .stats.nr_uninterruptible == 4 and ([.tasks[] | select(.state == "D")] | length == 4))' \
			"${dload_work}/samples.jsonl" > /dev/null || fatal "reference never observed four D tasks"
	fi
	# EMA can stay above the threshold after delayed reads are released.
	dload_local_events > "${dload_work}/blocked-events.json"
	dload_delay 0
	touch "${dload_work}/stop"
	wait_until 10 0.5 dload_complete \
		|| fatal "stress-ng workload did not stop successfully; inspect ${dload_work}/pod.log and ${HUATUO_BAMAI_TEST_TMPDIR}/tasks-failure.json"
	dload_workers_gone || fatal "stress-ng worker remains after workload completion"
	dload_status
	dload_stop
	dload_verify_storage "${name}"
	case ${name} in
	high-threshold | disabled)
		assert_dload_event_count "${name}" 0
		;;
	cooldown)
		assert_dload_event_count "${name}" 1
		assert_dload_events "${issue}"
		;;
	*) assert_dload_events "${issue}" ;;
	esac
	if [[ $name == positive ]]; then
		dload_verify_flamegraph
	fi
)

APISERVER_PORT=$(allocate_available_port) || fatal "cannot allocate dload query port"
APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
assert_dload_dashboard_link || fatal "dload dashboard link has unexpected scope, identity, type or time bounds"
dload_start_apiserver

for dload_case in positive high-threshold cooldown debug classified disabled profile-disabled local-file publish-failure restart kill-recovery pod-lifecycle; do
	dload_run_case "${dload_case}"
	log_info "PASS: dload ${dload_case}"
done
