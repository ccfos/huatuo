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

# Verify that Debug publishes real stacks on cgroup v2 without D-state load statistics.
set -euo pipefail

readonly CURL_TIMEOUT=(--connect-timeout 2 --max-time 5)
source "${ROOT_DIR}/e2e/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/e2e/lib_dload_observations.sh"

[[ ${HUATUO_TEST_CGROUP_MODE} == unified ]] || skip "Dload Debug test requires cgroup v2"
require_commands curl jq kubectl crictl ip python3
require_readable "${KUBELET_CERT}" "${KUBELET_KEY}"

readonly DLOAD_DIR="${HUATUO_BAMAI_TEST_TMPDIR}"
readonly DLOAD_PREFIX="dload-debug-${BASHPID}-${RANDOM}"
source "${ROOT_DIR}/e2e/lib_dload_storage.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"

readonly DLOAD_WORKER=dload-comm-worker
readonly DLOAD_THRESHOLD=1000000
dload_work=${DLOAD_DIR}
dload_debug=true
dload_id=""
dload_pod_created=false
dload_discovery_pid=""

cleanup() {
	local status=$?
	huatuo_bamai_stop || status=1
	huatuo_apiserver_stop "${DLOAD_DIR}/apiserver" || status=1
	if [[ -n ${dload_discovery_pid} ]]; then
		stop_by_pid "${dload_discovery_pid}"
		wait "${dload_discovery_pid}" || true
	fi
	if [[ ${dload_pod_created} == true ]]; then
		kubectl -n "${BUSINESS_POD_NS}" delete pod "${DLOAD_PREFIX}" --ignore-not-found --timeout=90s || status=1
	fi
	if ((status != 0)); then
		storage_dump_logs || status=1
	fi
	storage_stop || status=1
	exit "${status}"
}
trap cleanup EXIT

write_config_bamai_dload_debug() {
	local dload_interval=1 dload_threshold=${DLOAD_THRESHOLD} dload_cooldown=60
	local dload_disabled=false dload_issues='[]' dload_profiling=true
	write_config_bamai_dload_autotracing
	cat << EOF
[Pod.KubeletSync]
    Mode = "ReadOnly"
    KubeletAddress = "127.0.0.1:${dload_discovery_port}"
EOF
}

dload_start_thread_pod() {
	local node addresses
	addresses=$(ip -j address | jq '[.[].addr_info[].local]')
	node=$(kubectl --request-timeout=10s get nodes -o json | jq -er --argjson addresses "$addresses" '
		[.items[] | select(any(.status.addresses[]; .type == "InternalIP" and
			(.address as $ip | $addresses | index($ip) != null))) | .metadata.name]
		| select(length == 1) | .[0]') || fatal "cannot identify the local Kubernetes node"
	compile_user_fixture "${ROOT_DIR}/integration/testdata/test_profiler_cpu_thread_group.user.c" \
		"${DLOAD_DIR}/${DLOAD_WORKER}" -static -pthread
	jq -n --arg name "$DLOAD_PREFIX" --arg node "$node" --arg image "$BUSINESS_POD_IMAGE" \
		--arg worker "/$DLOAD_WORKER" --arg path "${DLOAD_DIR}/${DLOAD_WORKER}" '
		{apiVersion:"v1",kind:"Pod",metadata:{name:$name},spec:{
			nodeName:$node,restartPolicy:"Never",terminationGracePeriodSeconds:1,automountServiceAccountToken:false,
			containers:[{name:"worker",image:$image,imagePullPolicy:"IfNotPresent",command:[$worker],
				resources:{requests:{cpu:"10m",memory:"4Mi","ephemeral-storage":"1Mi"}},
				volumeMounts:[{name:"worker",mountPath:$worker,readOnly:true}]}],
			volumes:[{name:"worker",hostPath:{path:$path,type:"File"}}]}}' > "${DLOAD_DIR}/pod.json"
	kubectl --request-timeout=15s -n "$BUSINESS_POD_NS" create -f "${DLOAD_DIR}/pod.json"
	dload_pod_created=true
	if ! kubectl -n "$BUSINESS_POD_NS" wait "pod/${DLOAD_PREFIX}" --for=condition=Ready --timeout=90s; then
		kubectl -n "$BUSINESS_POD_NS" describe pod "$DLOAD_PREFIX" >&2
		fatal "Dload worker Pod ${DLOAD_PREFIX} did not become ready on ${node}"
	fi

	# Debug samples one container per tick. Give this agent only the test Pod from kubelet.
	mkdir "${DLOAD_DIR}/discovery"
	wait_until 15 0.5 dload_pod_discovered || fatal "local kubelet did not report the running Pod ${DLOAD_PREFIX}"
	dload_id=$(jq -er '.items[0].status.containerStatuses[0].containerID | sub("^[^:]+://";"")' "${DLOAD_DIR}/discovery/pods")
	dload_pid=$(crictl inspect -o json "$dload_id" | jq -er '.info.pid | tonumber | select(. > 0)')
	wait_until 5 0.1 dload_worker_ready || fatal "expected a blocked worker thread under /proc/${dload_pid}/task"
	dload_comm=$(< "/proc/${dload_tid}/comm")
	[[ -n $dload_comm && $DLOAD_WORKER == "$dload_comm"?* ]] || fatal "expected a truncated kernel comm for ${DLOAD_WORKER}, got '${dload_comm}'"
	log_info "Dload workload container=${dload_id} comm=${dload_comm} TID=${dload_tid} TGID=${dload_pid}"

	dload_discovery_port=$(allocate_available_port) || fatal "cannot allocate the Dload Pod discovery port"
	python3 -m http.server "${dload_discovery_port}" --bind 127.0.0.1 --directory "${DLOAD_DIR}/discovery" \
		> "${DLOAD_DIR}/discovery.log" 2>&1 &
	dload_discovery_pid=$!
	wait_until 5 0.1 curl -fs "${CURL_TIMEOUT[@]}" -o /dev/null "http://127.0.0.1:${dload_discovery_port}/pods" \
		|| fatal "Dload Pod discovery failed; inspect discovery.log"
}

dload_pod_discovered() {
	kubelet_pods_json | jq -e --arg pod "$DLOAD_PREFIX" --arg ns "$BUSINESS_POD_NS" '
		.items |= map(select(.metadata.name == $pod and .metadata.namespace == $ns and .status.phase == "Running")
			| .spec.containers |= map(select(.name == "worker"))
			| .status.containerStatuses |= map(select(.name == "worker" and (.containerID | strings | length > 0)))
			| select(.status.containerStatuses | length == 1))
		| select(.items | length == 1)' > "${DLOAD_DIR}/discovery/pods"
}

dload_worker_ready() {
	local task
	for task in "/proc/$dload_pid/task/"*; do
		if [[ ${task##*/} != "$dload_pid" && $(awk '$1 == "Tgid:" {print $2}' "$task/status") == "$dload_pid" && -n $(< "$task/stack") ]]; then
			dload_tid=${task##*/}
			return 0
		fi
	done
	return 1
}

dload_debug_profile_ready() {
	dload_local_events | jq -e --arg id "$dload_id" '
		[first(.[] | select(.container_id == $id and .tracer_data.profile_status == "ready"))]
		| select(length == 1)' > "${dload_work}/local.json"
}

assert_dload_debug_event() {
	local events=$1
	jq -e --argjson threshold "${DLOAD_THRESHOLD}" --arg name "$DLOAD_WORKER" --arg tid "$dload_tid" '
		.[0] | .tracer_type == "autotracing" and .tracer_name == "dload"
		and (.tracer_id | type == "string" and length > 0) and .tracer_task_id == .tracer_id
		and (.tracer_data as $data |
			$data.threshold == $threshold
			and $data.profile_type == "dload:tasks:count:tasks:count"
			and ($data.stack | split("stacktrace of D task in host:\n") | length == 2 and
				(.[0] | contains("stacktrace of D task in cgroup:\n") and
				contains("\nComm: " + $name + "\tPid: " + $tid + "\n")) and (.[1] | startswith("Comm: ")))
			and all(["nr_sleeping", "nr_running", "nr_stopped", "nr_uninterruptible",
				"nr_iowait", "load_avg", "dload_avg"][]; . as $field | $data | has($field) | not))
	' "${events}" > /dev/null || return 1
}

dload_query_thread_profile() {
	local comm=$dload_comm pid=$dload_pid tid=$dload_tid selector profile_type end_ms request response
	profile_type=$(jq -er '.[0].tracer_data.profile_type' "${dload_work}/local.json")
	selector=$(jq -r '.[0] | "{scope=\"container\",container_id=" + (.container_id|tojson) +
		",tracer_task_id=" + (.tracer_task_id|tojson) + ",stack_scope=\"container\""' "${dload_work}/local.json")

	end_ms=$(unix_time_millis)
	request=$(jq -nc --arg base "$selector" --arg type "$profile_type" --argjson end_ms "$end_ms" '{end:$end_ms,matchers:[($base + ",__profile_type__=" + ($type|tojson) + "}")]}')
	response="${dload_work}/label-names.json"
	assert_profile_query "$APISERVER_ADDR" "$DLOAD_API_TOKEN" LabelNames "$request" "$response"
	jq -e '(["comm","pid","stack_scope"] - .names) == []' "$response" > /dev/null || fatal "Dload sample labels missing from $response"

	request=$(jq -c '.name = "comm"' <<< "$request")
	response="${dload_work}/comm-values.json"
	assert_profile_query "$APISERVER_ADDR" "$DLOAD_API_TOKEN" LabelValues "$request" "$response"
	jq -e --arg comm "$comm" '.names == [$comm]' "$response" > /dev/null \
		|| fatal "expected kernel comm '$comm' for thread $tid; inspect $response"

	request=$(jq -c --arg comm "$comm" '.name = "pid" | .matchers[0] |= (rtrimstr("}") + ",comm=" + ($comm|tojson) + "}")' <<< "$request")
	response="${dload_work}/pid-values.json"
	assert_profile_query "$APISERVER_ADDR" "$DLOAD_API_TOKEN" LabelValues "$request" "$response"
	jq -e --arg pid "$pid" --arg tid "$tid" '.names | index($pid) != null and index($tid) == null' "$response" > /dev/null \
		|| fatal "expected host TGID $pid for sampled thread $tid; inspect $response"

	request=$(jq -nc --arg base "$selector" --arg type "$profile_type" --arg comm "$comm" --arg pid "$pid" --argjson end_ms "$end_ms" \
		'{end:$end_ms,profileTypeID:$type,labelSelector:($base + ",comm=" + ($comm|tojson) + ",pid=" + ($pid|tojson) + "}")}')
	response="${dload_work}/thread-flamegraph.json"
	assert_profile_query "$APISERVER_ADDR" "$DLOAD_API_TOKEN" SelectMergeStacktraces "$request" "$response"
	# The leader and the worker block in sigwait with the same kernel comm and TGID.
	jq -e '.flamegraph | (.total|tonumber) == 2 and
		(.levels[2].values | length == 4 and .[1] == 2)' "$response" > /dev/null \
		|| fatal "expected both container threads for comm=$comm pid=$pid; inspect $response"
}

dload_storage_start
dload_start_apiserver
dload_start_thread_pod
integration_huatuo_bamai_start write_config_bamai_dload_debug --region e2e
wait_until 30 0.5 dload_debug_profile_ready || fatal "Dload Debug did not publish a profile for ${DLOAD_PREFIX}; inspect events/dload and huatuo.log"
assert_dload_debug_event "${dload_work}/local.json" || fatal "invalid cgroup v2 Dload Debug event; inspect local.json"
assert_huatuo_bamai_shutdown_with_signal TERM
assert_huatuo_bamai_log_clean || fatal "bamai logged an error during cgroup v2 Dload Debug"

dload_verify_profile_storage ready
dload_query_thread_profile
dload_tracer_id=$(jq -er '.[0].tracer_id' "${dload_work}/local.json")
storage_request "${dload_work}/stored-event.json" "${STORAGE_ADDR}/${DLOAD_INDEX}/_doc/${dload_tracer_id}"
jq -e --slurpfile local "${dload_work}/local.json" '.found and ._source == $local[0][0]' "${dload_work}/stored-event.json" > /dev/null || fatal "published Dload Debug event differs from the local event"
log_info "Dload Debug published a cgroup v2 profile for tracer_id=${dload_tracer_id}"
