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

# Verify Dload profile publication, failure, and query of real stacks.
set -euo pipefail

readonly CURL_TIMEOUT=(--connect-timeout 2 --max-time 5)
source "${ROOT_DIR}/e2e/lib_dload_fixture.sh"
source "${ROOT_DIR}/e2e/lib_dload_observations.sh"
source "${ROOT_DIR}/e2e/lib_dload_workload.sh"
source "${ROOT_DIR}/e2e/lib_dload_storage.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"

readonly DLOAD_API_TOKEN=e2e-dload-admin
readonly DLOAD_REJECTING_INDEX="${DLOAD_INDEX}_reject"

cleanup() {
	local status=$?
	dload_fixture_cleanup || status=1
	huatuo_apiserver_stop "${DLOAD_DIR}/apiserver" || status=1
	storage_dump_logs || status=1
	storage_stop || status=1
	exit "${status}"
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

write_config_apiserver_dload() {
	API_TOKEN=$DLOAD_API_TOKEN write_config_apiserver_base
	write_config_apiserver_elasticsearch "${STORAGE_ADDR}" "${STORAGE_USERNAME}" "${STORAGE_PASSWORD}" "${DLOAD_INDEX}"
}

dload_start_apiserver() {
	local HUATUO_BAMAI_TEST_TMPDIR="${DLOAD_DIR}/apiserver"
	local port
	port=$(allocate_available_port) || fatal "cannot allocate dload query port"
	APISERVER_PORT=${port}
	APISERVER_ADDR="http://127.0.0.1:${port}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	integration_huatuo_apiserver_start write_config_apiserver_dload
}

dload_verify_flamegraph() {
	local event="${dload_work}/profile-event.json" weights="${dload_work}/root-weights.json"
	local mode expected query result task_id region view window
	# Select a ready event that captured the same known worker in both scopes.
	jq -e --slurpfile blocked "${dload_work}/blocked.json" '
		first(.[] | select(.tracer_data.profile_status == "ready") |
			(.tracer_data.stack | split("stacktrace of D task in host:")) as $parts |
			select(($parts | length) == 2 and any($blocked[0].tasks[] | select(.state == "D");
				"Comm: stress-ng-hdd\tPid: \(.tid)\n" as $worker |
				all($parts[]; contains($worker)))))
	' "${dload_work}/blocked-events.json" > "$event" \
		|| fatal "no matching ready dload event has the known worker in both scopes; inspect blocked-events.json"

	task_id=$(jq -er .tracer_id "$event")
	region=$(jq -er .region "$event")
	view="${dload_work}/flamegraph-view.json"
	fetch_autotracing_views "${APISERVER_ADDR}" "${DLOAD_API_TOKEN}" dload "$region" "$view" \
		|| fatal "cannot fetch the published dload flame graph link"
	window=$(profile_view_window "$(< "$view")" "$task_id" "$(jq -er .tracer_data.profile_type "$event")") \
		|| fatal "dload flame graph link is missing its task, type or time range"

	# Count task records from the event. Frame ordering and pprof encoding are covered by Go tests.
	jq '
		def tasks: split("\n") | map(select(startswith("Comm: "))) | length;
		.container_hostname as $pod | (.tracer_data.stack | split("stacktrace of D task in host:")) as $parts |
		{("[stack_scope=container,container=" + $pod + "]"): ($parts[0] | tasks),
		 "[stack_scope=host]": ($parts[1] | tasks)}
	' "$event" > "$weights"
	for mode in all container host; do
		expected=$(jq -c --arg mode "$mode" 'with_entries(select($mode == "all" or
			(.key | startswith("[stack_scope=" + $mode))))' "$weights")
		query=$(jq -nc --arg mode "$mode" --argjson window "$window" --slurpfile event "$event" '
			$event[0] as $e |
			{profileTypeID:$e.tracer_data.profile_type,
			 labelSelector:("{scope=\"container\",region=" + ($e.region|tojson) + ",hostname=" + ($e.hostname|tojson) +
				",container_id=" + ($e.container_id|tojson) + ",id=" + ($e.tracer_id|tojson) +
				(if $mode == "all" then "" else ",stack_scope=" + ($mode|tojson) end) + "}"),
			 start:$window.from,end:$window.to}')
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
		first(.. | objects | select(.id? == 51 and .title? == "details")) |
		(.targets[0].query | contains("tracer_name:dload") and (contains("profile_status") | not)) and
		(.targets[1] | (.url | contains("autotracing-views?tracer_name=dload")) and
			([.columns[].selector] == ["_id", "view_url"])) and
		(.transformations | map(.id) == ["merge", "filterByValue", "organize"]) and
		(.transformations[1].options.filters[0] | .fieldName == "_index" and .config.id == "isNotNull") and
		(.transformations[2].options.indexByName.view_url == 0) and
		any(.fieldConfig.overrides[];  .matcher.options == "view_url" and
			any(.properties[]; .id == "links" and
				.value[0].url == "${__value.raw:raw}"))
	' "${ROOT_DIR}/build/docker/grafana/dashboards/autotracing-event.json" > /dev/null
}

dload_capture_profile() {
	local name=$1 expected=$2 count=$3
	dload_case_start "${name}"
	dload_observe_idle
	dload_sample_workload
	dload_block_workload
	wait_until 20 0.5 dload_local_ready "${count}" || fatal "${name}: D tasks did not trigger ${count} local events"
	wait_until 30 0.5 dload_remote_ready || fatal "${name}: events did not reach ES while bamai was running"
	dload_concurrent_status
	dload_finish_workload
	dload_verify_storage "${expected}"
	assert_dload_events none || fatal "${name}: invalid stored event; inspect local.json"
}

run_dload_published_case() (
	dload_capture_profile positive ready 1
	dload_verify_flamegraph
	log_info "PASS: dload profile publication and query"
)

run_dload_profile_disabled_case() (
	dload_profiling=false
	dload_capture_profile profile-disabled disabled 1
	log_info "PASS: dload profile disabled"
)

run_dload_publish_failure_case() (
	dload_index=${DLOAD_REJECTING_INDEX}
	# Reject profiling documents while accepting text events in the same index.
	storage_request "${DLOAD_DIR}/reject-index-created.json" -X PUT "${STORAGE_ADDR}/${dload_index}" \
		-H 'Content-Type: application/json' \
		--data '{"settings":{"number_of_shards":1,"number_of_replicas":0},"mappings":{"properties":{"profile_data":{"type":"keyword"}}}}'
	assert_storage_index_created "${DLOAD_DIR}/reject-index-created.json"
	dload_capture_profile publish-failure failed 2
	log_info "PASS: dload profile publication failure"
)

dload_fixture_start
require_commands python3
dload_storage_start
assert_dload_dashboard_link || fatal "Dload details must show the published flame graph link in the first column"
dload_start_apiserver
run_dload_published_case
run_dload_profile_disabled_case
run_dload_publish_failure_case
