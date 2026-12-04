#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# The workload helper decodes stacks; service assertions belong to the case.
set -euo pipefail

assert_dload_profile_files() {
	local events=$1 profiles=$2 publications=$3 logs=$4 output=$5
	local event id directory ready=0 cancelled log root nanos
	mkdir -p "${output}"
	jq -e 'type == "array" and length > 0 and
		all(.[]; (.tracer_id | type == "string" and test("^[A-Za-z0-9_-]+$")) and
			(.tracer_data | type == "object"))' "${events}" > /dev/null \
		|| {
			log_error "invalid dload events: ${events}"
			return 1
		}
	jq -es 'length == 2 and all(.[];
		.timed_out == false and ._shards.failed == 0 and .hits.total.relation == "eq" and
		.hits.total.value == (.hits.hits | length))' "${profiles}" "${publications}" > /dev/null \
		|| {
			log_error "incomplete dload profile/publication search: ${profiles}, ${publications}"
			return 1
		}
	jq -e '.hits.hits | all(.[]; ._source.tracer_id | type == "string" and length > 0) and
		(group_by(._source.tracer_id) | all(.[]; length == 1))' "${profiles}" > /dev/null \
		|| {
			log_error "duplicate or missing profile task IDs: ${profiles}"
			return 1
		}
	while IFS= read -r event; do
		id=$(jq -r '.tracer_id' <<< "${event}")
		directory="${output}/${id}"
		mkdir -p "${directory}"
		printf '%s\n' "${event}" > "${directory}/event.json"
		if jq -e '.tracer_data.profile_status == "failed"' <<< "${event}" > /dev/null; then
			jq -e '.tracer_data | (.profile_error | contains("context canceled")) and
				(.profile_id // "") == "" and (.profile_from_ms // 0) == 0 and (.profile_to_ms // 0) == 0' \
				<<< "${event}" > /dev/null || {
				log_error "invalid cancelled dload profile: ${id}"
				return 1
			}
			cancelled=false
			for log in "${logs}"/*.log; do
				[[ -f ${log} ]] || continue
				if awk -v task="task_id=\"${id}\"" '
					index($0, "msg=\"huatuo-bamai received signal terminated, shutting down\"") { shutdown=1 }
					shutdown && index($0, "msg=\"dload profile publication canceled\"") && index($0, task) { found=1 }
					END { exit !found }' "${log}"; then
					cancelled=true
					break
				fi
			done
			[[ ${cancelled} == true ]] || {
				log_error "dload cancellation lacks this task's shutdown log: ${id}"
				return 1
			}
			continue
		fi
		jq -e '.tracer_data.profile_status == "ready" and .tracer_data.profile_id == .tracer_id and
			(.tracer_data.profile_error // "") == ""' <<< "${event}" > /dev/null \
			|| {
				log_error "dload profile is not ready: ${id}"
				return 1
			}
		jq -e --arg id "${id}" '[.hits.hits[]._source | select(.tracer_id == $id)] | length == 1' \
			"${profiles}" > /dev/null || {
			log_error "dload profile document missing: ${id}"
			return 1
		}
		# jq versions on older test images round nanosecond timestamps on output.
		python3 - "${profiles}" "${id}" "${directory}" << 'PY'
import json
import sys
from pathlib import Path

source, task_id, output = sys.argv[1:]
document = next(hit["_source"] for hit in json.loads(Path(source).read_text())["hits"]["hits"]
                if hit["_source"]["tracer_id"] == task_id)
Path(output, "document.json").write_text(json.dumps(document))
Path(output, "profile.json").write_text(json.dumps(document["profile_data"]["profile"]))
PY
		[[ $? -eq 0 ]] || {
			log_error "cannot extract dload profile: ${id}"
			return 1
		}
		jq -e --arg id "profiling-publication:${id}" 'any(.hits.hits[]; ._id == $id)' "${publications}" > /dev/null \
			|| {
				log_error "dload publication marker missing: ${id}"
				return 1
			}
		jq -e --slurpfile event "${directory}/event.json" '
			. as $document | $event[0] as $event |
			def ms: capture("^(?<seconds>[^.]+)(?<fraction>\\.[0-9]+)?Z$") |
				((.seconds + "Z" | fromdateiso8601) + ((.fraction // "0") | tonumber)) * 1000;
			.tracer_name == "dload" and .tracer_type == "profiling" and
			all(["tracer_id", "container_id", "container_name", "container_hostname", "hostname", "region", "started_timestamp"][];
				. as $field | $document[$field] == $event[$field]) and
			.profile_data.profile_type == "dload:tasks:count:tasks:count" and
			$event.tracer_data.profile_type == .profile_data.profile_type and
			(.profile_data.profile | .string_table[0] == "" and (.sample_type | length) == 1 and
				.string_table[.sample_type[0].type] == "tasks" and .string_table[.sample_type[0].unit] == "count" and
				(.period_type == null) and (.period // 0) == 0 and (.duration_nanos // 0) == 0 and .time_nanos > 0 and
				all(.sample[]; (.value | length) == 1 and .value[0] > 0 and (.value[0] | floor == .))) and
			$event.tracer_data.profile_from_ms < $event.tracer_data.profile_to_ms and
			($event.started_timestamp | ms) >= $event.tracer_data.profile_from_ms and
			($document.uploaded_timestamp | ms) >= ($event.started_timestamp | ms) and
			($document.uploaded_timestamp | ms) <= $event.tracer_data.profile_to_ms
		' "${directory}/document.json" > /dev/null || {
			log_error "dload profile metadata differs: ${id}"
			return 1
		}
		jq -e '. as $profile | INDEX(.function[]; .id) as $functions | INDEX(.location[]; .id) as $locations |
			all(.sample[];
				($locations[.location_id[-1] | tostring].line[0].function_id | tostring) as $function |
				$profile.string_table[$functions[$function].name] as $root |
				[.label[]? | select($profile.string_table[.key] == "dload_scope") | $profile.string_table[.str]] ==
				[if $root == "host" then "host" else "container" end])' "${directory}/profile.json" > /dev/null \
			|| {
				log_error "dload sample scope differs from stack root: ${id}"
				return 1
			}
		root=$(jq -r '[.container_hostname, .container_name, .container_id] | map(select(. != null and . != "")) |
			.[0] | if . == "host" then "host (container)" else . end' <<< "${event}")
		jq -r '.tracer_data.stack' <<< "${event}" > "${directory}/stack.txt"
		"${SYSBENCH_BIN}" --loadavg paths --stack "${directory}/stack.txt" --container-name "${root}" > "${directory}/text-paths.json" \
			|| {
				log_error "cannot decode dload text stacks: ${id}"
				return 1
			}
		"${SYSBENCH_BIN}" --loadavg paths --profile "${directory}/profile.json" > "${directory}/profile-paths.json" \
			|| {
				log_error "cannot decode dload pprof stacks: ${id}"
				return 1
			}
		jq -e --slurpfile text "${directory}/text-paths.json" '.paths == $text[0].paths and (.paths | length > 0)' \
			"${directory}/profile-paths.json" > /dev/null || {
			log_error "dload raw stack paths or weights differ: ${id}"
			return 1
		}
		nanos=$(date -u -d "$(jq -r '.started_timestamp' <<< "${event}")" +%s%N) || return 1
		[[ $(jq -r '.time_nanos' "${directory}/profile-paths.json") == "${nanos}" ]] \
			|| {
				log_error "dload profile snapshot timestamp differs: ${id}"
				return 1
			}
		ready=$((ready + 1))
	done < <(jq -c '.[]' "${events}")
	((ready > 0)) || {
		log_error "no ready dload profile: ${events}"
		return 1
	}
}

assert_dload_dashboard_link() {
	local output=$1
	jq -e '[.. | objects | select(.matcher?.options == "profile_id") | .properties[]? |
		select(.id == "links") | .value[]? | select(.title == "View dload flame graph") | .url] |
		length == 1 and (.[0] | split("?") | length == 2 and .[0] == "/d/continuous-profiling/continuous-profiling")' \
		"${ROOT_DIR}/build/docker/grafana/dashboards/autotracing-event.json" > /dev/null \
		|| fatal "dload dashboard link is missing or has an invalid destination"
	jq '[.. | objects | select(.matcher?.options == "profile_id") | .properties[]? |
		select(.id == "links") | .value[]? | select(.title == "View dload flame graph") | .url][0] |
		split("?")[1] | split("&") | map(capture("^(?<key>[^=]+)=(?<value>.*)$"))' \
		"${ROOT_DIR}/build/docker/grafana/dashboards/autotracing-event.json" > "${output}"
	jq -e '(group_by(.key) | all(.[]; length == 1)) and (from_entries |
		.["var-region"] == "${__data.fields.region:percentencode}" and
		.["var-hostname"] == "${__data.fields.hostname:percentencode}" and
		.["var-scope"] == "_exists_%3Acontainer_id" and
		.["var-container_id"] == "${__data.fields.container_id:percentencode}" and
		.["var-type"] == "dload%3Atasks%3Acount%3Atasks%3Acount" and
		.["var-task_id"] == "${__value.raw:percentencode}" and
		.from == "${__data.fields[\"tracer_data.profile_from_ms\"]:raw}" and
		.to == "${__data.fields[\"tracer_data.profile_to_ms\"]:raw}")' "${output}" > /dev/null \
		|| fatal "dload dashboard link has incorrect scope, identity, type or time parameters; inspect ${output}"
}

assert_dload_profile_query() {
	local directory=$1 mode query result weights expected
	jq '. as $p | INDEX(.function[]; .id) as $functions | INDEX(.location[]; .id) as $locations |
		reduce .sample[] as $sample ({};
			($locations[$sample.location_id[-1] | tostring].line[0].function_id | tostring) as $function |
			$p.string_table[$functions[$function].name] as $root |
			.[$root] = ((.[$root] // 0) + $sample.value[0]))' "${directory}/profile.json" > "${directory}/root-weights.json"
	for mode in all container host; do
		weights="${directory}/root-weights.json"
		expected=$(jq -c --arg mode "${mode}" 'with_entries(select($mode == "all" or
			(if $mode == "host" then .key == "host" else .key != "host" end)))' "${weights}")
		query=$(jq -nc --arg mode "${mode}" --slurpfile event "${directory}/event.json" \
			--slurpfile link "${DLOAD_DIR}/dashboard-link.json" '
			$event[0] as $e | ($link[0] | from_entries) as $link |
			{profileTypeID:($link["var-type"] | gsub("%3A"; ":")),
			 labelSelector:("{scope=\"container\",region=" + ($e.region|tojson) + ",hostname=" + ($e.hostname|tojson) +
				",container_id=" + ($e.container_id|tojson) + ",id=" + ($e.tracer_data.profile_id|tojson) +
				(if $mode == "all" then "" else ",dload_scope=" + ($mode|tojson) end) + "}"),
			 start:($e.tracer_data.profile_from_ms|tostring),end:($e.tracer_data.profile_to_ms|tostring)}')
		result="${directory}/flamegraph-${mode}.json"
		assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" SelectMergeStacktraces "${query}" "${result}"
		jq -e --argjson expected "${expected}" '.flamegraph as $g |
			(($g.levels[1].values // []) | [range(0;length;4) as $i |
				{key:$g.names[.[$i+3]],value:.[$i+1]}] | from_entries) as $roots |
			$roots == $expected and (($g.levels[1].values // [])|length) == 4*($expected|length) and
			($g.total|tonumber) == ([$expected[]]|add // 0)' "${result}" > /dev/null \
			|| fatal "dload ${mode} query roots or task counts differ from raw profile; inspect ${result}"
	done
}

assert_dload_profile_rejections() {
	local original=$1 directory scenario expected status id
	id=$(jq -r '.tracer_id' "${original}/event.json")
	for scenario in missing-profile missing-publication metadata stack-weight; do
		directory="${original}/negative-${scenario}"
		mkdir -p "${directory}"
		jq '[.]' "${original}/event.json" > "${directory}/events.json"
		jq '{timed_out:false,_shards:{failed:0},hits:{total:{value:1,relation:"eq"},hits:[{_source:.}]}}' \
			"${original}/document.json" > "${directory}/profiles.json"
		jq -n --arg id "profiling-publication:${id}" \
			'{timed_out:false,_shards:{failed:0},hits:{total:{value:1,relation:"eq"},hits:[{_id:$id}]}}' \
			> "${directory}/publications.json"
		case ${scenario} in
		missing-profile)
			jq '.hits.total.value=0 | .hits.hits=[]' "${directory}/profiles.json" > "${directory}/changed.json"
			mv "${directory}/changed.json" "${directory}/profiles.json"
			expected='dload profile document missing'
			;;
		missing-publication)
			jq '.hits.total.value=0 | .hits.hits=[]' "${directory}/publications.json" > "${directory}/changed.json"
			mv "${directory}/changed.json" "${directory}/publications.json"
			expected='dload publication marker missing'
			;;
		metadata)
			jq '.hits.hits[0]._source.region="mismatched-region"' "${directory}/profiles.json" > "${directory}/changed.json"
			mv "${directory}/changed.json" "${directory}/profiles.json"
			expected='dload profile metadata differs'
			;;
		stack-weight)
			jq '.hits.hits[0]._source.profile_data.profile.sample[0].value[0]+=1' "${directory}/profiles.json" > "${directory}/changed.json"
			mv "${directory}/changed.json" "${directory}/profiles.json"
			expected='dload raw stack paths or weights differ'
			;;
		esac
		if assert_dload_profile_files "${directory}/events.json" "${directory}/profiles.json" \
			"${directory}/publications.json" "${directory}" "${directory}/checks" > "${directory}/check.log" 2>&1; then
			fatal "dload checker accepted ${scenario}; inspect ${directory}"
		else
			status=$?
		fi
		[[ ${status} -eq 1 ]] && grep -Fq "${expected}" "${directory}/check.log" \
			|| fatal "dload ${scenario} failed for an unexpected reason; inspect ${directory}/check.log"
	done
}
