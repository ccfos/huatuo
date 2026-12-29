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

# Start Elasticsearch and compare Dload events and profile documents.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_storage.sh"

readonly DLOAD_API_TOKEN=e2e-dload-admin
readonly DLOAD_INDEX="huatuo_e2e_${DLOAD_PREFIX}"
dload_index=${DLOAD_INDEX}

dload_storage_start() {
	require_commands docker
	docker info > "${DLOAD_DIR}/docker-info.log" 2>&1 || skip "Docker is unavailable for dload storage"
	storage_start elasticsearch_v8
	storage_request "${DLOAD_DIR}/index-created.json" -X PUT "${STORAGE_ADDR}/${DLOAD_INDEX}" -H 'Content-Type: application/json' \
		--data '{"settings":{"number_of_shards":1,"number_of_replicas":0}}'
	assert_storage_index_created "${DLOAD_DIR}/index-created.json"
}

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

dload_remote_events() {
	local query
	query=$(jq -n --arg id "${dload_id}" \
		'{size: 1000, query: {bool: {filter: [{term: {"tracer_name.keyword": "dload"}}, {term: {"tracer_type.keyword": "autotracing"}}, {term: {"container_id.keyword": $id}}]}}}') || return 1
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

dload_remote_events_match_local() {
	dload_remote_events || return 1
	jq -e --slurpfile remote "${dload_work}/remote.json" '
		(length == (map(.tracer_id) | unique | length))
		and (sort_by(.tracer_id) == ($remote[0] | sort_by(.tracer_id)))
	' "${dload_work}/local.json" > /dev/null
}

dload_verify_storage() {
	local expected=$1
	dload_local_events > "${dload_work}/local.json"
	dload_log_events "${dload_work##*/}"
	storage_request "${dload_work}/refresh.json" -X POST "${STORAGE_ADDR}/${dload_index}/_refresh"
	jq -e '._shards.failed == 0' "${dload_work}/refresh.json" > /dev/null || fatal "ES refresh failed"
	# Refresh can finish while bamai still has local events queued for bulk indexing.
	wait_until 30 0.5 dload_remote_events_match_local \
		|| fatal "ES did not match local dload events within 30s; inspect ${dload_work}/{local,remote,search}.json"
	log_info "dload storage: phase=${dload_work##*/} pods=$(jq -c 'map(.container_hostname) | unique' "${dload_work}/local.json") local=$(jq length "${dload_work}/local.json") ES=$(jq length "${dload_work}/remote.json")"
	dload_verify_profile_storage "$expected"
}

assert_dload_profile_documents() {
	local events=$1 profiles=$2 publications=$3
	jq -es '
		.[0] as $events | .[1].hits.hits as $profiles | .[2].hits.hits as $publications |
		all(.[1:][];
			.timed_out == false and ._shards.failed == 0 and .hits.total.relation == "eq" and
			.hits.total.value == (.hits.hits | length)) and
		all($profiles[]; ._id == ._source.tracer_id) and
		all($events[]; . as $event |
			[ $profiles[]._source | select(.tracer_task_id == $event.tracer_task_id) ] as $matching |
			[ $publications[] | select(._id == ("profiling-publication:" + $event.tracer_task_id)) ] as $markers |
			if $event.tracer_data.profile_status == "ready" then
				($matching | length) == 1 and ($markers | length) == 1 and
				($matching[0] | . as $profile |
					.tracer_name == "dload" and .tracer_type == "profiling" and .tracer_id != $event.tracer_id and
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
	if [[ $expected == disabled || $expected == failed ]]; then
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
	else
		query=$(jq '{size:1000,query:{bool:{filter:[
			{term:{"tracer_type.keyword":"profiling"}},
			{terms:{"tracer_task_id.keyword":map(.tracer_task_id)}}]}}}' "$events")
		storage_request "${dload_work}/profiles.json" -X POST "${STORAGE_ADDR}/${dload_index}/_search" \
			-H 'Content-Type: application/json' --data "$query"
	fi

	query=$(jq '{size:1000,query:{ids:{values:map("profiling-publication:" + .tracer_task_id)}}}' "$events")
	storage_request "${dload_work}/publications.json" -X POST "${STORAGE_ADDR}/${dload_index}/_search" \
		-H 'Content-Type: application/json' --data "$query"
	assert_dload_profile_documents "$events" "${dload_work}/profiles.json" "${dload_work}/publications.json" \
		|| fatal "dload event and profile publication differ; inspect ${dload_work}"
}
