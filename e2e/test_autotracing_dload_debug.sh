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
require_commands curl jq
require_readable "${KUBELET_CERT}" "${KUBELET_KEY}"

readonly DLOAD_DIR="${HUATUO_BAMAI_TEST_TMPDIR}"
readonly DLOAD_PREFIX="dload-debug-${BASHPID}-${RANDOM}"
source "${ROOT_DIR}/e2e/lib_dload_storage.sh"

dload_kubelet_port=${KUBELET_PODS_API##*:}
readonly DLOAD_KUBELET_PORT=${dload_kubelet_port%%/*}
readonly DLOAD_KUBELET_CONTAINERS="${DLOAD_DIR}/kubelet-containers.json"
readonly DLOAD_THRESHOLD=1000000
dload_work=${DLOAD_DIR}
dload_debug=true
dload_id=""

cleanup() {
	local status=$?
	huatuo_bamai_stop || status=1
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
}

dload_debug_profile_ready() {
	dload_local_events | jq -e --slurpfile containers "${DLOAD_KUBELET_CONTAINERS}" '
		first(.[] | select(.container_id as $id | $containers[0] | index($id))
			| select(.tracer_data.profile_status == "ready"
				and (.tracer_data.stack | contains("stacktrace of D task in cgroup:")
					and contains("stacktrace of D task in host:")))) | [.]
	' > "${dload_work}/local.json"
}

assert_dload_debug_event() {
	local events=$1
	jq -e --argjson threshold "${DLOAD_THRESHOLD}" '
		.[0] | .tracer_type == "autotracing" and .tracer_name == "dload"
		and (.tracer_id | type == "string" and length > 0)
		and (.tracer_data as $data |
			$data.threshold == $threshold
			and $data.profile_type == "dload:tasks:count:tasks:count"
			and all(["nr_sleeping", "nr_running", "nr_stopped", "nr_uninterruptible",
				"nr_iowait", "load_avg", "dload_avg"][]; . as $field | $data | has($field) | not))
	' "${events}" > /dev/null || return 1
}

kubelet_pods_json | jq -e '
	[.items[] | select(.status.phase == "Running") | .status.containerStatuses[]?
		| .containerID // empty | sub("^[^:]+://"; "")]
	| select(length > 0)
' > "${DLOAD_KUBELET_CONTAINERS}" || fatal "kubelet has no running containers for Dload Debug"

dload_storage_start
integration_huatuo_bamai_start write_config_bamai_dload_debug --region e2e
wait_until 30 0.5 dload_debug_profile_ready || fatal "Dload Debug did not publish container and host stacks on cgroup v2; inspect events/dload and huatuo.log"
assert_dload_debug_event "${dload_work}/local.json" || fatal "invalid cgroup v2 Dload Debug event; inspect local.json"
assert_huatuo_bamai_shutdown_with_signal TERM
assert_huatuo_bamai_log_clean || fatal "bamai logged an error during cgroup v2 Dload Debug"

dload_verify_profile_storage ready
jq -e '.hits.hits[0]._source.profile_data.profile.sample | length > 0' "${dload_work}/profiles.json" > /dev/null || fatal "published Dload Debug profile has no task samples"
dload_tracer_id=$(jq -er '.[0].tracer_id' "${dload_work}/local.json")
storage_request "${dload_work}/stored-event.json" "${STORAGE_ADDR}/${DLOAD_INDEX}/_doc/${dload_tracer_id}"
jq -e --slurpfile local "${dload_work}/local.json" '.found and ._source == $local[0][0]' "${dload_work}/stored-event.json" > /dev/null || fatal "published Dload Debug event differs from the local event"
log_info "Dload Debug published a cgroup v2 profile for tracer_id=${dload_tracer_id}"
