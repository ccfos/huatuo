#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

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
		def ready: .tracer_data.profile_status == "ready" and
			(.tracer_data.profile_error // "") == "";
		all(.[]; (.tracer_id | length > 0) and
			(.tracer_data | (has("profile_id") or has("profile_from_ms") or has("profile_to_ms")) | not)) and
		if $expected == "absent" then length == 0
		elif $expected == "disabled" then
			length > 0 and all(.[]; .tracer_data.profile_status == "disabled" and
				(.tracer_data.profile_error // "") == "")
		elif $expected == "failed" then
			def rejected: .tracer_data.profile_error | startswith("dload profile commit:");
			(map(select(rejected)) | length) >= 2 and
			all(.[]; .tracer_data.profile_status == "failed" and
				(rejected or (.tracer_data.profile_error | contains("context canceled"))))
		elif $expected == "ready" then
			any(.[]; ready) and all(.[]; ready or (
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
		{($pod + "[stack_scope=container]"): ($parts[0] | tasks),
		 "host[stack_scope=host]": ($parts[1] | tasks)}
	' "$event" > "$weights"
	for mode in all container host; do
		expected=$(jq -c --arg mode "$mode" 'with_entries(select($mode == "all" or
			(.key | endswith("[stack_scope=" + $mode + "]"))))' "$weights")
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
		first(.. | objects | select(.title? == "Dload flame graphs")) |
		(.targets[0].query | contains("tracer_data.profile_status.keyword:\"ready\"")) and
		any(.fieldConfig.overrides[];  .matcher.options == "view_url" and
			any(.properties[]; .id == "links" and
				.value[0].url == "${__value.raw:raw}"))
	' "${ROOT_DIR}/build/docker/grafana/dashboards/autotracing-event.json" > /dev/null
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
