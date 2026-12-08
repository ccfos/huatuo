#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# Exercise the real IRQ CLI through the profiling API, publication and queries.
# Compare flamegraph roots with collected labels to catch query regressions.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_continuous_profiling.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"

readonly IRQ_PROFILE_TYPE='irqtracing:irq:count:irq:count'
readonly IRQ_PROFILE_DURATION=8
readonly IRQ_PROFILE_TOOL_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/irq-tools"
readonly IRQ_PROFILE_BPF_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/irq-bpf"
# Existing configuration writers and status helpers consume these shared inputs.
API_TOKEN=integration-admin
OTHER_API_TOKEN=integration-other
ES_PASSWORD=huatuo-integration

require_commands curl jq ss docker python3 timeout taskset awk
docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
tracepoint_available irq softirq_raise || skip "irq/softirq_raise is unavailable"
tracepoint_available irq softirq_entry || skip "irq/softirq_entry is unavailable"

APISERVER_PORT=$(allocate_available_port) || fatal "failed to allocate an apiserver port"
APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
irq_profile_load_pid=""

cleanup() {
	local status=$?
	if [[ -n ${irq_profile_load_pid} ]]; then
		stop_by_pid "${irq_profile_load_pid}" 5 || true
		wait "${irq_profile_load_pid}" || true
	fi
	continuous_profiling_cleanup "${status}"
}
trap cleanup EXIT

irq_profile_request() {
	local method=$1 path=$2 expected=$3 body=${4:-} status curl_status=0
	local -a args=()
	irq_profile_response="${HUATUO_BAMAI_TEST_TMPDIR}/response.json"
	[[ -z ${body} ]] || args=(-H 'Content-Type: application/json' --data-binary "${body}")
	status=$(curl -sS "${CURL_TIMEOUT[@]}" -X "${method}" \
		-H "Authorization: Bearer ${API_TOKEN}" "${args[@]}" \
		-o "${irq_profile_response}" -w '%{http_code}' \
		"${APISERVER_ADDR}${path}" 2> "${irq_profile_response}.err") || curl_status=$?
	report_http_response "${method} ${path}" "${irq_profile_response}" "${irq_profile_response}.err"
	[[ ${curl_status} == 0 && ${status} == "${expected}" ]] \
		|| fatal "${method} ${path}: curl=${curl_status}, HTTP=${status}, expected ${expected}"
}

assert_irq_profile_window() {
	jq -e --arg type "${IRQ_PROFILE_TYPE}" '
        def valid_losses:
            type == "object" and all(.[];
                type == "number" and . >= 0 and floor == .);
        .data.items | length == 1 and all(.[];
            .profile_type == $type and .profile != null and
            .profile.duration_nanos > 0 and
            ((has("dropped_samples") | not) or (.dropped_samples | valid_losses)))
    ' "$1" > /dev/null || return 1
}

assert_irq_profile_roots() {
	local result=$1 groups=$2 context=${3:-}
	# The encoded offset is relative to the previous frame's end on the same level.
	jq -e --argjson groups "${groups}" --arg context "${context}" '
	def frames($graph; $depth):
	    $graph.levels[$depth].values as $values |
	    [foreach range(0; $values | length; 4) as $i ({end: 0};
		(.end + $values[$i]) as $start |
		$values[$i + 1] as $weight |
		{start: $start, end: ($start + $weight), weight: $weight,
		 name: $graph.names[$values[$i + 3]]})];
	.flamegraph as $graph |
	($groups | with_entries(select($context == "" or .key == $context) | .key += " (total)")) as $expected |
	frames($graph; 1) as $roots |
	frames($graph; 2) as $details |
	([$roots[].name] | sort) == ($expected | keys) and
	($details | length) == ([$expected[] | length] | add) and
	all($roots[];
	    . as $root | $expected[$root.name] as $children |
	    $root.weight == ($children | add) and
	    ([$details[] | select(.start >= $root.start and .end <= $root.end)] as $actual |
		($actual | length) == ($children | length) and
		($actual | map({key: .name, value: .weight}) | from_entries) == $children)) and
	($graph.total | tonumber) == ([$expected[] | add] | add) and
	($graph.levels | length) > 3
    ' "${result}" > /dev/null || {
		printf 'IRQ flamegraph roots, identity groups or weights differ from raw samples: context=%s. Inspect %s and irq-raw.json.\n' \
			"${context:-all}" "${result}" >&2
		return 1
	}
}

write_config_bamai_irq_profiling() {
	write_config_blacklist_except
	write_config_bamai_http
	write_config_bamai_auth "integration-node-token"
	write_config_bamai_elasticsearch "${STORAGE_ADDR}" "elastic" "${ES_PASSWORD}" \
		"$(storage_test_index huatuo_continuous_profiling_test)"
	write_config_storage_local ""
}

mkdir -p "${IRQ_PROFILE_TOOL_DIR}"
cp "${ROOT_DIR}/_output/bin/irqtracing" "${IRQ_PROFILE_TOOL_DIR}/irqtracing"
cp -a "${ROOT_DIR}/_output/bpf" "${IRQ_PROFILE_BPF_DIR}"
mapfile -t irq_profile_cpu_ids < <(profiler_allowed_cpu_ids)
[[ ${#irq_profile_cpu_ids[@]} -gt 0 ]] || fatal "no allowed CPU for IRQ workload"
readonly IRQ_PROFILE_CPU=${irq_profile_cpu_ids[0]}
storage_start
integration_huatuo_bamai_start write_config_bamai_irq_profiling \
	--region integration --disable-kubelet \
	--tools-bin-dir "${IRQ_PROFILE_TOOL_DIR}" --bpf-dir "${IRQ_PROFILE_BPF_DIR}"
integration_huatuo_apiserver_start write_config_apiserver_continuous_profiling

irq_profile_request GET "/v1/profiling/flamegraph/metadata?profile_type=${IRQ_PROFILE_TYPE}" 200
jq -e '.default_grouping_label_keys == ["irq_context", "comm", "pid", "irq_vector"]' \
	"${irq_profile_response}" > /dev/null || fatal "IRQ flamegraph grouping label keys are invalid"

# Nodes and the standalone CLI share the single-CPU limit; the API accepts ranges.
irq_profile_request POST /v1/profiling 201 \
	'{"hostname":"127.0.0.1","duration_seconds":8,"scope":"host","type":"irq","mode":"softirq","host_cpu_list":"3,1-3"}'
irq_profile_rejected_id=$(jq -er '.data.request_id' "${irq_profile_response}")
jq -e '.data.host_cpu_list == "1-3"' "${irq_profile_response}" > /dev/null || fatal "IRQ CPU list was not normalized"
wait_until 30 1 continuous_profile_status_is "${irq_profile_rejected_id}" failed \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-rejected.json" || fatal "IRQ multi-CPU request did not fail"
jq -e '.data.terminal.message | contains("supports only one target CPU")' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-rejected.json" > /dev/null || fatal "IRQ selection error was not propagated"

# Keep loopback softirq activity present throughout collection without requiring PMU sampling.
timeout 120 taskset -c "${IRQ_PROFILE_CPU}" python3 -c '
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(("127.0.0.1", 0))
destination = s.getsockname()
while True:
    s.sendto(b"irq", destination)
' > "${HUATUO_BAMAI_TEST_TMPDIR}/irq-load.log" 2>&1 &
irq_profile_load_pid=$!

irq_profile_request POST /v1/profiling 201 \
	"{\"hostname\":\"127.0.0.1\",\"duration_seconds\":${IRQ_PROFILE_DURATION},\"scope\":\"host\",\"type\":\"irq\",\"mode\":\"softirq\",\"host_cpu_list\":\"${IRQ_PROFILE_CPU},${IRQ_PROFILE_CPU}-${IRQ_PROFILE_CPU}\"}"
cp "${irq_profile_response}" "${HUATUO_BAMAI_TEST_TMPDIR}/create-irq.json"
irq_profile_id=$(jq -er '.data.request_id' "${irq_profile_response}")
jq -e --arg cpu "${IRQ_PROFILE_CPU}" '.data | .host_cpu_list == $cpu and .type == "irq" and .mode == "softirq" and (has("language") | not)' \
	"${irq_profile_response}" > /dev/null || fatal "IRQ creation metadata is invalid"
irq_profile_started=${SECONDS}
wait_until 90 1 continuous_profile_completed "${irq_profile_id}" \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-status.json" \
	|| fatal "IRQ did not complete: ${continuous_profile_status_diagnostic}; last response: $(< "${HUATUO_BAMAI_TEST_TMPDIR}/irq-status.json")"
record_test_timing irq-profiling collection-and-publication "${irq_profile_started}"

irq_profile_request GET "/v1/profiling/${irq_profile_id}" 200
jq -e --arg cpu "${IRQ_PROFILE_CPU}" '.data.host_cpu_list == $cpu' "${irq_profile_response}" > /dev/null || fatal "IRQ task lost its CPU condition"
jq -e '.data.result_url | contains("irqtracing%3Airq%3Acount%3Airq%3Acount")' \
	"${irq_profile_response}" > /dev/null || fatal "IRQ result URL is missing its profile type"
irq_profile_request GET "/v1/profiling/${irq_profile_id}/raw" 200
cp "${irq_profile_response}" "${HUATUO_BAMAI_TEST_TMPDIR}/irq-raw.json"
assert_irq_profile_window "${irq_profile_response}" \
	|| fatal "IRQ window or loss diagnostics are invalid"
storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/irq-profile-docs.json" -X POST \
	"${STORAGE_ADDR}/$(storage_test_index huatuo_continuous_profiling_test)/_search" -H 'Content-Type: application/json' \
	--data "$(jq -nc --arg id "$irq_profile_id" '{query:{bool:{filter:[{term:{"tracer_id.keyword":$id}},{term:{"tracer_type.keyword":"profiling"}}]}}}')"
irq_profile_document=$(jq -er '.hits.hits[0]._id' "${HUATUO_BAMAI_TEST_TMPDIR}/irq-profile-docs.json") || fatal "IRQ profile document is missing"
irq_profile_request GET "/v1/profiling/flamegraph/autotracing-view?kind=irq&region=integration&id=${irq_profile_document}" 200
irq_profile_window=$(profile_view_window "$(< "$irq_profile_response")" "$irq_profile_id" "$IRQ_PROFILE_TYPE") || fatal "IRQ window link is invalid"
# Raw samples are the independent reference; collection may have no victim samples.
irq_profile_reference=$(jq -ce '
    .data.items[0].profile as $profile |
    def sample_label($sample; $name):
	$sample.label | map(select($profile.string_table[.key] == $name) |
	    $profile.string_table[.str]) | .[0];
    def vector_name:
	. as $number | tonumber as $index |
	["HI", "TIMER", "NET_TX", "NET_RX", "BLOCK", "IRQ_POLL", "TASKLET", "SCHED", "HRTIMER", "RCU"][$index]
	    // $number;
    ($profile.sample_type | to_entries[] |
        select($profile.string_table[.value.type] == "irq" and
            $profile.string_table[.value.unit] == "count") | .key) as $index |
    [$profile.sample[] as $sample |
	{
	    context: sample_label($sample; "irq_context"),
	    comm: sample_label($sample; "comm"),
	    pid: sample_label($sample; "pid"),
	    vector: (sample_label($sample; "irq_vector") | vector_name),
	    weight: ($sample.value[$index] | tonumber)
	}] as $samples |
    def groups:
	reduce .[] as $sample ({};
	    $sample.context as $context |
	    if ($context | IN("source", "victim")) and ($sample.pid | type == "string") then
		"\($context)[comm=\($sample.comm),pid=\($sample.pid),irq_vector=\($sample.vector)]" as $group |
		.[$context][$group] += $sample.weight
	    else error("IRQ sample has no valid context or PID") end);
    first($samples[] | select(.context == "source")) | .pid as $source_pid |
    ($samples | map(.pid) | unique) as $pids |
    first(range(0; ($pids | length) + 1) | tostring |
	. as $pid | select($pids | index($pid) == null)) as $missing_pid |
    {
	groups: ($samples | groups),
	source_pid: $source_pid,
	source_pid_groups: ($samples | map(select(.context == "source" and .pid == $source_pid)) | groups),
	missing_pid: $missing_pid
    }
' "${HUATUO_BAMAI_TEST_TMPDIR}/irq-raw.json") \
	|| fatal "cannot calculate IRQ identity groups from raw samples; inspect irq-raw.json"
irq_profile_groups=$(jq -c '.groups' <<< "${irq_profile_reference}")
irq_profile_weights=$(jq -c 'with_entries(.value |= add)' <<< "${irq_profile_groups}")
log_info "IRQ raw sample weights: ${irq_profile_weights}"

irq_profile_selector=$(jq -nr --arg id "${irq_profile_id}" --arg type "${IRQ_PROFILE_TYPE}" \
	'"{scope=\"host\",id="+($id|tojson)+",__profile_type__="+($type|tojson)+"}"')
irq_profile_query=$(jq -nc --arg s "${irq_profile_selector}" '{matchers:[$s],end:"4102444800000"}')
assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" LabelNames "${irq_profile_query}" \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-labels.json"
jq -e '.names | index("irq_context") != null and index("irq_type") != null and index("irq_vector") != null and
    index("cpu") != null and index("pid") != null and index("comm") != null' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-labels.json" > /dev/null || fatal "IRQ sample labels are missing"
for irq_profile_label in irq_context irq_type irq_vector cpu pid comm; do
	irq_profile_query=$(jq -nc --arg s "${irq_profile_selector}" --arg name "${irq_profile_label}" \
		'{name:$name,matchers:[$s],end:"4102444800000"}')
	assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" LabelValues "${irq_profile_query}" \
		"${HUATUO_BAMAI_TEST_TMPDIR}/irq-${irq_profile_label}.json"
	jq -e '.names | length > 0' "${HUATUO_BAMAI_TEST_TMPDIR}/irq-${irq_profile_label}.json" > /dev/null \
		|| fatal "IRQ label ${irq_profile_label} has no values"
done
jq -e --arg cpu "${IRQ_PROFILE_CPU}" '.names == [$cpu]' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-cpu.json" > /dev/null || fatal "IRQ collected a CPU outside the selection"
jq -e '.names == ["softirq"]' "${HUATUO_BAMAI_TEST_TMPDIR}/irq-irq_type.json" > /dev/null \
	|| fatal "IRQ type is not softirq"
jq -e '.names | index("source") != null and all(.[]; . == "source" or . == "victim")' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-irq_context.json" > /dev/null || fatal "IRQ contexts are invalid"
for irq_profile_case in all source victim source_pid; do
	if [[ ${irq_profile_case} == victim ]] && ! jq -e '.victim > 0' <<< "${irq_profile_weights}" > /dev/null; then
		continue
	fi
	irq_profile_expected_groups=${irq_profile_groups}
	case ${irq_profile_case} in
	all)
		irq_profile_context=""
		irq_profile_filter=""
		;;
	source_pid)
		irq_profile_context=source
		irq_profile_filter=$(jq -r '",irq_context=\"source\",pid=" + (.source_pid | tojson)' <<< "${irq_profile_reference}")
		irq_profile_expected_groups=$(jq -c '.source_pid_groups' <<< "${irq_profile_reference}")
		;;
	*)
		irq_profile_context=${irq_profile_case}
		irq_profile_filter=",irq_context=\"${irq_profile_context}\""
		;;
	esac
	irq_profile_query=$(jq -nc --arg type "${IRQ_PROFILE_TYPE}" --arg id "${irq_profile_id}" \
		--arg filter "${irq_profile_filter}" --argjson window "$irq_profile_window" \
		'{profileTypeID:$type,labelSelector:("{scope=\"host\",id="+($id|tojson)+$filter+"}"),start:$window.from,end:$window.to}')
	irq_profile_graph="${HUATUO_BAMAI_TEST_TMPDIR}/irq-flamegraph-${irq_profile_case}.json"
	assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" SelectMergeStacktraces "${irq_profile_query}" \
		"${irq_profile_graph}"
	assert_irq_profile_roots "${irq_profile_graph}" "${irq_profile_expected_groups}" "${irq_profile_context}" \
		|| fatal "IRQ flamegraph case ${irq_profile_case} failed"
done
irq_profile_missing_pid=$(jq -er '.missing_pid' <<< "${irq_profile_reference}")
irq_profile_query=$(jq -nc --arg type "${IRQ_PROFILE_TYPE}" --arg id "${irq_profile_id}" \
	--arg pid "${irq_profile_missing_pid}" \
	'{profileTypeID:$type,labelSelector:("{scope=\"host\",id="+($id|tojson)+",irq_context=\"source\",pid="+($pid|tojson)+"}"),end:"4102444800000"}')
irq_profile_graph="${HUATUO_BAMAI_TEST_TMPDIR}/irq-flamegraph-missing-pid.json"
assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" SelectMergeStacktraces "${irq_profile_query}" "${irq_profile_graph}"
jq -e '.flamegraph | ((.total // "0") | tonumber) == 0 and (.levels | length) == 1' "${irq_profile_graph}" > /dev/null \
	|| fatal "IRQ query returned samples for PID ${irq_profile_missing_pid}, which is absent from raw data. Inspect ${irq_profile_graph}."

irq_profile_vector=$(jq -er '.names[0]' "${HUATUO_BAMAI_TEST_TMPDIR}/irq-irq_vector.json")
irq_profile_query=$(jq -nc --arg type "${IRQ_PROFILE_TYPE}" --arg id "${irq_profile_id}" \
	--arg vector "${irq_profile_vector}" \
	'{profileTypeID:$type,labelSelector:("{scope=\"host\",id="+($id|tojson)+",irq_type=\"softirq\",irq_vector="+($vector|tojson)+"}"),end:"4102444800000"}')
assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" SelectMergeStacktraces "${irq_profile_query}" \
	"${HUATUO_BAMAI_TEST_TMPDIR}/irq-flamegraph.json"
jq -e '.flamegraph.total | tonumber > 0' "${HUATUO_BAMAI_TEST_TMPDIR}/irq-flamegraph.json" > /dev/null \
	|| fatal "IRQ vector ${irq_profile_vector} returned no samples"

storage_request "${HUATUO_BAMAI_TEST_TMPDIR}/irq-metadata.json" \
	-H 'Content-Type: application/json' \
	"${STORAGE_ADDR}/$(storage_test_index huatuo_continuous_profiling_test)*/_search" \
	-d "$(jq -nc --arg id "${irq_profile_id}" '{query:{term:{"tracer_id.keyword":$id}}}')"
jq -e --slurpfile raw "${HUATUO_BAMAI_TEST_TMPDIR}/irq-raw.json" '
    (.hits.hits | length == 1 and all(.[]._source;
        .tracer_name == "irqtracing" and .tracer_type == "profiling")) and
    ((.hits.hits[0]._source.profile_data.metrics.dropped_samples // {}) ==
        ($raw[0].data.items[0].dropped_samples // {}))
' "${HUATUO_BAMAI_TEST_TMPDIR}/irq-metadata.json" > /dev/null \
	|| fatal "IRQ metadata or loss counts differ between storage and raw results"
