#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Exercise MCP through the built apiserver, real Prometheus, and real ES.
# Fixtures describe stored observations; this test starts no kernel collectors.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"
source "${ROOT_DIR}/integration/config.sh"

CURL_TIMEOUT=(--connect-timeout 2 --max-time 65)

readonly API_TOKEN="mcp-admin"
readonly MCP_READER_TOKEN="mcp-reader"
readonly MCP_INDEX=$(storage_test_index huatuo_mcp)
readonly MCP_PROMETHEUS_IMAGE="prom/prometheus:v2.53.3"
readonly MCP_START="2025-01-01T00:00:00Z"
readonly MCP_END="2025-01-01T00:08:00Z"
readonly MCP_OUTPUT_LIMIT=32768
readonly MCP_FILTER_LITERAL=' container.*"\ '

require_commands docker curl jq ss python3 timeout

docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
APISERVER_PORT=$(allocate_available_port) || return 1
readonly APISERVER_PORT
readonly APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"

mcp_prometheus_container="" mcp_import_container="" mcp_prometheus_volume=""
mcp_prometheus_address=""
mcp_fault_backend_pid=""
mcp_output_limit=1048576
cleanup() {
	local status=$?
	trap - EXIT
	huatuo_apiserver_stop || status=1
	if [[ -n ${mcp_fault_backend_pid} ]]; then
		kill "${mcp_fault_backend_pid}" || status=1
		wait "${mcp_fault_backend_pid}" || true
	fi
	if [[ ${status} -ne 0 ]]; then
		storage_dump_logs || true
		if [[ -n ${mcp_prometheus_container} ]]; then docker logs "${mcp_prometheus_container}" >&2 || true; fi
	fi
	if [[ -n ${mcp_prometheus_container} ]]; then docker rm -f "${mcp_prometheus_container}" > /dev/null || status=1; fi
	if [[ -n ${mcp_import_container} ]]; then docker rm -f "${mcp_import_container}" > /dev/null || status=1; fi
	if [[ -n ${mcp_prometheus_volume} ]]; then docker volume rm "${mcp_prometheus_volume}" > /dev/null || status=1; fi
	storage_stop || status=1
	exit "${status}"
}
trap cleanup EXIT

mcp_prometheus_ready() {
	curl -fsS "${CURL_TIMEOUT[@]}" "${mcp_prometheus_address}/-/ready" > /dev/null
}

assert_mcp_payload_integer() {
	local field=$1 expected=$2 value
	value=$(
		python3 - "${MCP_RESPONSE}" "${field}" << 'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as response:
    data = json.load(response)["result"]["structuredContent"]
print(data["documents"][0]["tracer_data"][sys.argv[2]])
PY
	) || fatal "cannot read MCP payload integer ${field}; inspect ${MCP_RESPONSE}"
	assert_eq "${value}" "${expected}" "MCP payload integer ${field}" \
		|| fatal "MCP changed payload integer ${field}"
}

assert_mcp_http() {
	local expected_status=$1 token=$2 request=$3 response_file=$4 status curl_status=0
	local -a headers=(-H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' -H 'MCP-Protocol-Version: 2025-11-25')
	if [[ -n ${token} ]]; then headers+=(-H "Authorization: Bearer ${token}"); fi
	status=$(curl -sS "${CURL_TIMEOUT[@]}" "${headers[@]}" -d "${request}" \
		-o "${response_file}" -w '%{http_code}' "${APISERVER_ADDR}/v1/mcp") || curl_status=$?
	log_info "MCP HTTP ${status}: response=${response_file}"
	if [[ -r ${response_file} ]]; then log_info "MCP response: $(< "${response_file}")"; fi
	assert_eq "${curl_status}" 0 "MCP transport" || return 1
	assert_eq "${status}" "${expected_status}" "MCP HTTP status" || return 1
}

assert_mcp_tool() {
	local tool=$1 arguments=$2 response_file=$3
	assert_mcp_http 200 "${MCP_READER_TOKEN}" \
		"$(jq -nc --arg name "${tool}" --argjson arguments "${arguments}" '{jsonrpc:"2.0",id:1,method:"tools/call",params:{name:$name,arguments:$arguments}}')" \
		"${response_file}" || return 1
	jq -e '
 .error==null and (.result.isError // false)==false and .result.content==[] and
 .result.structuredContent!=null and
 (.result.structuredContent as $data |
 all($data, $data.meta, $data.documents[]?, $data.observations[]?;
     (has("sources") | not) and (has("completeness") | not)) and
 ($data.meta | (.queried_at | type)=="string" and
 (.status=="ok" or .status=="partial") and
 (([.issues[]? | select(.impact=="incomplete")] | length>0) == (.status=="partial")) and
 all(.issues[]?; (.path | startswith("/")) and (.impact=="incomplete" or .impact=="limitation")) and
 ((.issues // [] | length) == (.issues // [] | unique | length))))
 ' "${response_file}" > /dev/null || return 1
}

assert_mcp_tool_error() {
	local tool=$1 arguments=$2 reason=$3 response_file=$4
	assert_mcp_http 200 "${MCP_READER_TOKEN}" \
		"$(jq -nc --arg name "${tool}" --argjson arguments "${arguments}" '{jsonrpc:"2.0",id:1,method:"tools/call",params:{name:$name,arguments:$arguments}}')" \
		"${response_file}" || return 1
	jq -e --arg reason "${reason}" '.result.isError == true and .result.structuredContent == null and (.result.content | length) == 1 and .result.content[0].type == "text" and (.result.content[0].text | fromjson | .reason == $reason)' "${response_file}" > /dev/null \
		|| return 1
}

assert_mcp_invalid_arguments() {
	local tool=$1 arguments=$2 response_file=$3
	assert_mcp_http 200 "${MCP_READER_TOKEN}" \
		"$(jq -nc --arg name "${tool}" --argjson arguments "${arguments}" '{jsonrpc:"2.0",id:1,method:"tools/call",params:{name:$name,arguments:$arguments}}')" \
		"${response_file}" || return 1
	# Schema failures are rejected by the SDK before the typed query executes.
	jq -e '.error==null and .result.isError==true and .result.structuredContent==null and (.result.content|length)==1 and .result.content[0].type=="text" and (.result.content[0].text|length)>0' "${response_file}" > /dev/null || return 1
}

storage_start

if ! docker image inspect "${MCP_PROMETHEUS_IMAGE}" > /dev/null 2>&1; then
	timeout 5m docker pull "${MCP_PROMETHEUS_IMAGE}" > "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-pull.log" 2>&1 || {
		cat "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-pull.log" >&2
		skip "failed to pull ${MCP_PROMETHEUS_IMAGE}"
	}
fi
mcp_prometheus_volume=$(docker volume create)
mcp_import_container=$(docker create --user 0 --entrypoint /bin/promtool \
	--volume "${mcp_prometheus_volume}:/prometheus" "${MCP_PROMETHEUS_IMAGE}" \
	tsdb create-blocks-from openmetrics /tmp/mcp.om /prometheus)
docker cp "${ROOT_DIR}/integration/testdata/test_mcp_metrics.om" "${mcp_import_container}:/tmp/mcp.om"
docker start -a "${mcp_import_container}" > "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-import.log" 2>&1 \
	|| {
		cat "${HUATUO_BAMAI_TEST_TMPDIR}/prometheus-import.log" >&2
		fatal "Prometheus fixture import failed"
	}
mcp_prometheus_container=$(docker run --detach --user 0 --publish 127.0.0.1::9090 \
	--volume "${mcp_prometheus_volume}:/prometheus" "${MCP_PROMETHEUS_IMAGE}" \
	--config.file=/etc/prometheus/prometheus.yml --storage.tsdb.path=/prometheus --storage.tsdb.retention.time=100y)
mcp_prometheus_address="http://127.0.0.1:$(docker port "${mcp_prometheus_container}" 9090/tcp | awk -F: 'NR==1 {print $NF}')"
wait_until 60 1 mcp_prometheus_ready || fatal "Prometheus did not become ready"

jq -nc --arg literal "${MCP_FILTER_LITERAL}" '
 [
  {id:"event-a",region:"test",time:"2025-01-01T00:01:00Z"},
  {id:"event-b",region:"test",time:"2025-01-01T00:02:00Z"},
  {id:"event-end",region:"test",time:"2025-01-01T00:08:00Z"},
  {id:"event-other-region",region:"other",time:"2025-01-01T00:01:00Z"}
 ][] | {index:{_id:.id}}, {
  region:.region,hostname:"node-a",tracer_id:.id,tracer_type:"event",tracer_name:"blk_device_health",
  observed_timestamp:.time,uploaded_timestamp:"2025-01-02T00:00:00Z",
  tracer_data:{type:"block_error",device:"中文设备\"",sector:7}
 } | if .tracer_id=="event-a" then .container_id=$literal else . end
' > "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
# Preserve the exact uint64 literal in the wire fixture; jq numbers may round it.
sed -i 's/"sector":7/"sector":9007199254740993/g' "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
storage_curl --fail -X POST "${STORAGE_ADDR}/${MCP_INDEX}/_bulk?refresh=true" \
	-H 'Content-Type: application/x-ndjson' --data-binary "@${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson" \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/seed-events.json"
jq -e '.errors == false' "${HUATUO_BAMAI_TEST_TMPDIR}/seed-events.json" > /dev/null || fatal "MCP event fixture writes failed"

integration_huatuo_apiserver_start write_config_apiserver_mcp
readonly MCP_RESPONSE="${HUATUO_BAMAI_TEST_TMPDIR}/mcp.json"
mcp_window=$(jq -nc --arg window_start "${MCP_START}" --arg window_end "${MCP_END}" '{start:$window_start,end:$window_end}')
assert_mcp_tool search_objects "$(jq -nc --argjson window "${mcp_window}" '{regions:["test"],query:"node-a",window:$window,scope:{}}')" "${MCP_RESPONSE}" || fatal "search_objects failed before profile data exists"
mcp_object=$(jq -c '.result.structuredContent.objects[0].object.ref' "${MCP_RESPONSE}")
[[ ${mcp_object} != null ]] || fatal "MCP did not discover node-a"
# The first event write creates an index with no started_timestamp mapping.
assert_mcp_tool query_traces "$(jq -nc --argjson object "${mcp_object}" --argjson window "${mcp_window}" '{regions:["test"],object:$object,window:$window}')" "${MCP_RESPONSE}" || fatal "MCP trace query rejected an event-only index"
jq -e '.result.structuredContent.documents == []' "${MCP_RESPONSE}" > /dev/null || fatal "MCP fabricated traces before collection"
assert_mcp_tool query_profiles "$(jq -nc --argjson object "${mcp_object}" --argjson window "${mcp_window}" '{selector:{regions:["test"],object:$object,window:$window,profile_type_id:"process_cpu:cpu:nanoseconds:cpu:nanoseconds"}}')" "${MCP_RESPONSE}" || fatal "MCP Profile query rejected an event-only index"
jq -e '.result.structuredContent.profile | .summary.sample_count==0 and .hotspots==[]' "${MCP_RESPONSE}" > /dev/null || fatal "MCP fabricated Profile data before collection"

jq -nc '
 [
  {label:"IPv4",ipv4:{version:4,ihl:5,tos:0,len:40,id:1,ttl:64,protocol:"TCP",checksum:0,saddr:"10.0.0.1",daddr:"10.0.0.2"}},
  {label:"IPv6",ipv6:{version:6,traffic_class:0,flow_label:0,len:20,next_header:"TCP",hop_limit:64,saddr:"2001:db8::1",daddr:"2001:db8::2"}},
  {label:"ARP",arp:{addr_type:"Ethernet",protocol:"IPv4",hw_address_size:6,prot_address_size:4,operation:"request",sender_mac:"aa:bb:cc:dd:ee:ff",sender_ip:"10.0.0.1",target_mac:"00:00:00:00:00:00",target_ip:"10.0.0.2"}}
 ][] | {index:{_id:("drop-"+.label)}}, {
 region:"test",hostname:"node-a",tracer_id:("drop-"+.label),tracer_type:"event",tracer_name:"dropwatch",
 observed_timestamp:"2025-01-01T00:06:00Z",uploaded_timestamp:"2025-01-02T00:00:00Z",
 tracer_data:{drop_source:"kfree_skb",drop_reason:"test",comm:"worker",pid:1,memory_cgroup_css_addr:"0x0",
 net_namespace_cookie:1,net_namespace_inum:1,netdev_name:"eth0",netdev_ifindex:1,netdev_queue_mapping:0,
 netdev_linkstatus:[],packet_eth_proto:"0x0800",packet_len_bytes:40,layers:.,stack:"test"}
 }' >> "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
jq -nc --arg literal "${MCP_FILTER_LITERAL}" '{index:{_id:"trace-a"}}, {
 region:"test",hostname:"node-a",tracer_id:"trace-a",tracer_type:"autotracing",tracer_name:"iotracing",
 container_id:$literal,
 started_timestamp:"2025-01-01T00:03:00Z",uploaded_timestamp:"2025-01-02T00:00:00Z",
 tracer_data:{reason_snapshot:null,process_file_io_stats:[],io_schedule_timeout_stacks:[]}
}' >> "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
jq -nc '
 [{id:"baseline",time:"2025-01-01T00:01:00Z",weight:100},{id:"target",time:"2025-01-01T00:05:00Z",weight:200}][] |
 {index:{_id:.id}}, {
 region:"test",hostname:"node-a",tracer_id:.id,tracer_type:"profiling",tracer_name:"profiling",
 started_timestamp:.time,uploaded_timestamp:"2025-01-02T00:00:00Z",
 profile_data:{profile_type:"process_cpu:cpu:nanoseconds:cpu:nanoseconds",profile:{
 string_table:["","cpu","nanoseconds","work","main.go","comm","worker","other"],sample_type:[{type:1,unit:2}],
 function:[{id:1,name:3,filename:4}],location:[{id:1,line:[{function_id:1,line:10}]}],
 sample:[{location_id:[1],value:[.weight],label:[{key:5,str:(if .id=="baseline" then 6 else 7 end)}]}]
 }}
 }' >> "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
jq -nc '{index:{_id:"offcpu"}}, {
 region:"test",hostname:"node-a",tracer_id:"offcpu",tracer_type:"profiling",tracer_name:"profiling",
 started_timestamp:"2025-01-01T00:03:00Z",uploaded_timestamp:"2025-01-02T00:00:00Z",
 profile_data:{profile_type:"process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds",profile:{
 string_table:["","offcpu","nanoseconds","wait","main.go","offcpu_reason","blocked","runqueue"],
 sample_type:[{type:1,unit:2}],function:[{id:1,name:3,filename:4}],location:[{id:1,line:[{function_id:1,line:10}]}],
 sample:[{location_id:[1],value:[100],label:[{key:5,str:6}]},{location_id:[1],value:[200],label:[{key:5,str:7}]}]
 }}
}' >> "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
jq -nc '
 ["top","unresolved","loss"][] as $quality |
 {index:{_id:("quality-"+$quality)}}, {
 region:"test",hostname:"node-a",tracer_id:("quality-"+$quality),tracer_type:"profiling",tracer_name:"profiling",
 started_timestamp:(if $quality=="top" then "2025-01-01T00:09:00Z" elif $quality=="unresolved" then "2025-01-01T00:10:00Z" else "2025-01-01T00:11:00Z" end),uploaded_timestamp:"2025-01-02T00:00:00Z",
 profile_data:{profile_type:"process_cpu:cpu:nanoseconds:cpu:nanoseconds",
 metrics:(if $quality=="loss" then {dropped_samples:{collection:1}} else null end),profile:{
 string_table:["","cpu","nanoseconds","work","main.go","comm",$quality,"other"],sample_type:[{type:1,unit:2}],
 function:[{id:1,name:3,filename:(if $quality=="unresolved" then 0 else 4 end)},{id:2,name:7,filename:4}],
 location:[{id:1,line:[{function_id:1,line:10}]},{id:2,line:[{function_id:2,line:20}]}],
 sample:([{location_id:[1],value:[100],label:[{key:5,str:6}]}] +
 (if $quality=="top" then [{location_id:[2],value:[200],label:[{key:5,str:6}]}] else [] end))
 }}
 }' >> "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
# Use a separate window to preserve the existing event pagination fixtures.
jq -nc '
 [
  {id:"event-oom",name:"memory_oom_kill",run_type:"event",time:"2025-01-01T00:30:00Z"},
  {id:"event-future",name:"future_tracer",run_type:"event",time:"2025-01-01T00:30:01Z"},
  {id:"trace-cpusys",name:"cpusys",run_type:"autotracing",time:"2025-01-01T00:30:00Z"},
  {id:"trace-memburst",name:"memburst",run_type:"autotracing",time:"2025-01-01T00:30:01Z"}
 ][] | {index:{_id:.id}}, ({
 region:"test",hostname:"node-a",tracer_id:.id,tracer_type:.run_type,tracer_name:.name,
 uploaded_timestamp:"2025-01-02T00:00:00Z",
 tracer_data:{counter:7,future_field:{value:true},sources:["device-a"],completeness:{status:"observed"}}
 } + { (if .run_type=="event" then "observed_timestamp" else "started_timestamp" end):.time})
 | if .tracer_id=="trace-cpusys" then .tracer_data.flamedata=[{level:0,label:"legacy",value:1,self:1}] else . end
' >> "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
# Identical trigger names exercise all links without any associated Profile windows.
jq -nc '
 [
   {id:"trace-cpuidle-perf",tool:"perf",start:"2025-01-01T00:31:00Z",frames:[{level:0,label:"perf",value:1,self:1}]},
   {id:"trace-cpuidle-profiler",tool:"profiler",start:"2025-01-01T00:31:01.123456789Z",frames:null},
   {id:"trace-cpuidle-empty-perf",tool:"perf",start:"2025-01-01T00:31:02Z",frames:null},
   {id:"trace-cpuidle-invalid-time",tool:"profiler",start:"2025-01-01T00:32:00Z",frames:[{level:0,label:"discard",value:1,self:1}]}
 ][] | {index:{_id:.id}}, {
   region:"test",hostname:"node-a",container_id:"container-cpu",tracer_id:.id,tracer_type:"autotracing",tracer_name:"cpuidle",
   started_timestamp:.start,uploaded_timestamp:"2025-01-01T00:31:05.222123456Z",
   tracer_data:{profile_tool:.tool,flamedata:.frames,counter:7,future_field:{value:true}}
 }
' >> "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
sed -i 's/"counter":7/"counter":9007199254740993/g' "${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson"
storage_curl --fail -X POST "${STORAGE_ADDR}/${MCP_INDEX}/_bulk?refresh=true" \
	-H 'Content-Type: application/x-ndjson' --data-binary "@${HUATUO_BAMAI_TEST_TMPDIR}/observations.ndjson" \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/seed.json"
log_info "seed response: $(cat "${HUATUO_BAMAI_TEST_TMPDIR}/seed.json")"
jq -e '.errors == false' "${HUATUO_BAMAI_TEST_TMPDIR}/seed.json" > /dev/null || fatal "MCP fixture writes failed"

assert_mcp_http 401 "" '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "${MCP_RESPONSE}" || fatal "MCP HTTP contract failed; inspect ${MCP_RESPONSE}"
assert_mcp_http 200 "${MCP_READER_TOKEN}" '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"integration","version":"1"}}}' "${MCP_RESPONSE}" || fatal "MCP HTTP contract failed; inspect ${MCP_RESPONSE}"
jq -e '.result.protocolVersion == "2025-11-25"' "${MCP_RESPONSE}" > /dev/null || fatal "MCP protocol negotiation failed"
assert_mcp_http 200 "${MCP_READER_TOKEN}" '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "${MCP_RESPONSE}" || fatal "MCP HTTP contract failed; inspect ${MCP_RESPONSE}"
jq -e '([.result.tools[].name]|sort) == ["compare_profiles","query_events","query_metrics","query_profiles","query_traces","search_objects","search_observations"]' "${MCP_RESPONSE}" > /dev/null || fatal "MCP advertised unsupported tools or omitted supported tools"
jq -e '.result.tools | map(select(.name=="query_events" or .name=="query_traces")) | length==2 and all(.[]; .outputSchema.properties.documents.items.properties | has("ref") and has("timestamp") and (has("sources") | not) and (has("completeness") | not))' "${MCP_RESPONSE}" > /dev/null || fatal "MCP tracing output schema retained redundant record metadata"
jq -e '.result.tools | map(select(.name=="query_events" or .name=="query_traces")) | length==2 and all(.[]; .outputSchema.properties.documents.items.properties.tracer_data == {not:{type:"null"}})' "${MCP_RESPONSE}" > /dev/null || fatal "MCP tracing schema must accept arbitrary non-null JSON"
jq -e '
 .result.tools[] | select(.name=="query_traces") | .outputSchema.properties.documents.items |
 .properties.view_url.type=="string" and ((.required // []) | index("view_url")==null)
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP query_traces must advertise an optional view_url"
jq -e '
 [.result.tools[] | select(.name|IN("query_metrics","query_events","query_traces","query_profiles","compare_profiles")) |
 [.inputSchema | .. | objects | select(.properties? | has("name") and has("operator") and has("values"))]] |
 length==5 and all(.[]; length>0 and all(.[];
 (.required|sort)==["name","operator","values"] and
 (.additionalProperties==false or .additionalProperties=={not:{}}) and
 .properties.name.minLength==1 and .properties.operator.enum==["eq"] and
 (.properties.values | .minItems==1 and .maxItems==1 and
 (.items.required|sort)==["kind","string"] and
 (.items.additionalProperties==false or .items.additionalProperties=={not:{}}) and
 (.items.properties|keys)==["kind","string"] and
 .items.properties.kind.enum==["string"] and .items.properties.string.minLength==1)))
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP filter schemas must require one nonempty string and explicit eq"

jq -e 'all(.result.tools[].outputSchema | .. | objects; (has("sources")|not) and (has("completeness")|not) and (has("coverage_known")|not))' "${MCP_RESPONSE}" > /dev/null || fatal "MCP schema retained obsolete metadata"

assert_mcp_tool search_objects "$(jq -nc --argjson window "${mcp_window}" '{regions:["test"],query:"node-a",window:$window,scope:{}}')" "${MCP_RESPONSE}" || fatal "search_objects returned an invalid response; inspect ${MCP_RESPONSE}"
mcp_object=$(jq -c '.result.structuredContent.objects[0].object.ref' "${MCP_RESPONSE}")
[[ ${mcp_object} != null ]] || fatal "MCP did not discover node-a"

assert_mcp_tool search_observations "$(jq -nc --argjson object "${mcp_object}" --argjson window "${mcp_window}" '{object:$object,window:$window}')" "${MCP_RESPONSE}" || fatal "search_observations returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.observations | any(.form=="profile") and any(.form=="metric") and any(.form=="event" and (.labels|length)>0)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP observation catalog omitted configured capabilities"
jq -e '.result.structuredContent.observations | all(.[]; (.labels|length)>0 and all(.labels[]; .operators==["eq"]))' "${MCP_RESPONSE}" > /dev/null || fatal "MCP catalog advertised filters beyond equality"

jq -e '
 .result.structuredContent.observations | map(select(.form=="event" or .form=="autotracing")) |
 length==21 and (map(.id)|unique|length)==21 and
 (map(select(.form=="event"))|length)==15 and
 (map(select(.form=="autotracing"))|length)==6 and
 all(.[]; .query_arguments.tracer_types==[.form] and (.query_arguments.tracer_names|length)==1 and
 .query_tool==(if .form=="event" then "query_events" else "query_traces" end)) and
 any(.form=="event" and .query_arguments.tracer_names==["lacp"]) and
 any(.form=="event" and .query_arguments.tracer_names==["sched-blame-external"]) and
 any(.form=="autotracing" and .query_arguments.tracer_names==["memory_threshold_snapshot"])
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP tracing catalog omitted or misclassified stored observation types"

assert_mcp_tool search_observations "$(jq -nc --argjson object "${mcp_object}" --argjson window "${mcp_window}" '{object:$object,window:$window,page:{limit:1}}')" "${MCP_RESPONSE}" || fatal "MCP catalog pagination failed"
jq -e '.result.structuredContent | .next_cursor!=null and .meta.status=="ok" and (.meta|has("issues")|not)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP catalog pagination became incomplete"

mcp_metric_request=$(jq -nc --argjson window "${mcp_window}" '{regions:["test"],names:["mcp_value"],window:$window,filters:[{name:"hostname",operator:"eq",values:[{kind:"string",string:"node-a"}]}],mode:"changes"}')
assert_mcp_tool query_metrics "${mcp_metric_request}" "${MCP_RESPONSE}" || fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | (.changes | length) == 1 and .changes[0].description.sample_count == 8 and .changes[0].description.minimum == 10 and .changes[0].description.maximum == 50 and (.changes[0].description.patterns | index("jump_up")) != null and (.series[0].points | all(.sample_time == null))' "${MCP_RESPONSE}" > /dev/null || fatal "MCP change statistics, half-open boundary, or time evidence is incorrect"
for shape in trend pulse fall fluctuation; do
	case ${shape} in
	trend) expected_pattern=trend_up ;;
	pulse) expected_pattern=pulse_up ;;
	fall) expected_pattern=jump_down ;;
	fluctuation) expected_pattern=fluctuation ;;
	esac
	assert_mcp_tool query_metrics "$(jq -c --arg shape "${shape}" '.names=["mcp_shape"]|.filters += [{name:"shape",operator:"eq",values:[{kind:"string",string:$shape}]}]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
	jq -e --arg pattern "${expected_pattern}" '.result.structuredContent.changes[0].description.patterns | index($pattern)!=null' "${MCP_RESPONSE}" > /dev/null || fatal "MCP did not identify ${expected_pattern}"
done
assert_mcp_tool query_metrics "$(jq -c '.names=["mcp_shape"]|.filters += [{name:"shape",operator:"eq",values:[{kind:"string",string:"small"}]}]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | (.changes|length)==0 and (.series|length)==0' "${MCP_RESPONSE}" > /dev/null || fatal "MCP read second-round data for an unchanged series"
assert_mcp_tool query_metrics "$(jq -c '.names=["mcp_shape"]|.filters += [{name:"shape",operator:"eq",values:[{kind:"string",string:"missing"}]}]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.changes[0].description | .sample_count==7 and .missing_reasons.patterns=="sample_count_insufficient"' "${MCP_RESPONSE}" > /dev/null || fatal "MCP inferred complete samples from the display grid"
assert_mcp_tool query_metrics "$(jq -c '.names=["mcp_counter_total"]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.changes[0].description | .minimum==10 and .maximum==600 and (.patterns|index("jump_down"))!=null' "${MCP_RESPONSE}" > /dev/null || fatal "MCP silently corrected a raw counter reset"
assert_mcp_tool query_metrics "$(jq -c '.mode="summary"|del(.names)' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | (.definitions|length)==3 and (.statistics|length)>0 and (.series|length)==0' "${MCP_RESPONSE}" > /dev/null || fatal "MCP full-name summary discovery is incorrect"
assert_mcp_tool query_metrics "$(jq -c '.mode="time_series"' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "query_metrics returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | (.series[0].points|length)==8 and (.changes|length)==0 and (.statistics|length)==0' "${MCP_RESPONSE}" > /dev/null || fatal "MCP time_series mode returned the wrong collections"
jq -e '.result.structuredContent.meta | .status=="ok" and any(.issues[]; .reason=="sample_timestamp_unavailable" and .impact=="limitation") and all(.issues[]; .impact=="limitation")' "${MCP_RESPONSE}" > /dev/null || fatal "MCP timestamp limitation changed query status"
assert_mcp_tool_error query_metrics "$(jq -c '.regions=["test","other"]' <<< "${mcp_metric_request}")" invalid_argument "${MCP_RESPONSE}" || fatal "query_metrics did not reject the request as expected; inspect ${MCP_RESPONSE}"

for mcp_missing_side in baseline target; do
	assert_mcp_tool query_metrics "$(jq -c --arg side "${mcp_missing_side}" '
 .mode="comparison" | .baselines=[{id:"missing",windows:[.window],filters:.filters}]
 | if $side=="baseline" then .baselines[0].filters[0].values[0].string="absent"
   else .filters[0].values[0].string="absent" end
 ' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP comparison rejected missing ${mcp_missing_side} data"
	jq -e --arg side "${mcp_missing_side}" '
 .result.structuredContent.comparisons | length>0 and all(.[];
 .comparable==false and .reason=="comparison_data_missing" and
 (.[$side] | .labels=={} and .objects==[] and (has("sources")|not) and .value==null))
 ' "${MCP_RESPONSE}" > /dev/null || fatal "MCP comparison did not preserve missing ${mcp_missing_side} data"
done
assert_mcp_tool query_metrics "$(jq -c '
 .mode="comparison" | .names=["mcp_shape"] | .baselines=[{id:"ambiguous",windows:[.window]}]
 ' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP comparison rejected ambiguous series"
jq -e '.result.structuredContent.comparisons | length>0 and all(.[]; .comparable==false and .reason=="comparison_ambiguous" and .target.labels=={} and .baseline.labels=={})' "${MCP_RESPONSE}" > /dev/null || fatal "MCP comparison did not preserve ambiguous series"

# Cross a run-type boundary as well as tracer names while paging stored JSON.
mcp_json_request=$(jq -nc --argjson object "${mcp_object}" '{regions:["test"],object:$object,window:{start:"2025-01-01T00:30:00Z",end:"2025-01-01T00:31:00Z"},tracer_types:["event","autotracing"],page:{limit:1}}')
for mcp_json_id in trace-cpusys trace-memburst event-oom event-future; do
	assert_mcp_tool query_traces "${mcp_json_request}" "${MCP_RESPONSE}" || fatal "MCP rejected mixed stored JSON"
	jq -e --arg id "${mcp_json_id}" '
 .result.structuredContent | (.documents|length)==1 and .documents[0].tracer_id==$id and
 (.documents[0].tracer_data | .future_field=={value:true} and
 .sources==["device-a"] and .completeness=={status:"observed"}) and
 (if $id=="trace-cpusys" then
    (.documents[0] | .view_url==null and .tracer_data.flamedata[0].label=="legacy")
  else true end) and
 .meta.status=="ok" and ((.next_cursor!=null)==($id!="event-future"))
 ' "${MCP_RESPONSE}" > /dev/null || fatal "MCP changed a stored payload or its continuation"
	assert_mcp_payload_integer counter 9007199254740993
	mcp_json_request=$(jq -c --argjson request "${mcp_json_request}" '.result.structuredContent.next_cursor as $cursor | $request | .page.cursor=($cursor // "")' "${MCP_RESPONSE}")
done

mcp_cpu_request=$(jq -nc --argjson object "${mcp_object}" '
 {object:$object,tracer_names:["cpuidle"],window:{start:"2025-01-01T00:31:00Z",end:"2025-01-01T00:32:00Z"},page:{limit:1}}
')
for mcp_cpu_id in trace-cpuidle-perf trace-cpuidle-profiler trace-cpuidle-empty-perf; do
	assert_mcp_tool query_traces "${mcp_cpu_request}" "${MCP_RESPONSE}" || fatal "MCP CPU trace query failed"
	jq -e --arg id "${mcp_cpu_id}" '
 .result.structuredContent |
 (.documents | length)==1 and .meta.status=="ok" and ((.next_cursor!=null)==($id!="trace-cpuidle-empty-perf")) and
 (.documents[0] |
    .tracer_id==$id and .tracer_name=="cpuidle" and .tracer_type=="autotracing" and
    (.tracer_data | (has("flamedata")|not) and .future_field=={value:true} and
      .profile_tool==(if $id=="trace-cpuidle-profiler" then "profiler" else "perf" end)))
 ' "${MCP_RESPONSE}" > /dev/null || fatal "MCP CPU trace metadata or pagination is incorrect for ${mcp_cpu_id}"
	mcp_cpu_view=$(python3 -c '
import json, sys
from urllib.parse import parse_qs, urlsplit

with open(sys.argv[1]) as response:
    document = json.load(response)["result"]["structuredContent"]["documents"][0]
url = urlsplit(document["view_url"])
print(json.dumps({
    "base": f"{url.scheme}://{url.netloc}", "path": url.path,
    "query": parse_qs(url.query, keep_blank_values=True),
    "counter": str(document["tracer_data"]["counter"]),
}))
' "${MCP_RESPONSE}") || fatal "MCP returned an invalid CPU trace URL"
	jq -e --arg id "${mcp_cpu_id}" '
 .base=="https://profiles.example" and .counter=="9007199254740993" and
 if $id=="trace-cpuidle-profiler" then
   .path=="/d/continuous-profiling" and .query=={
     orgId:["1"],from:["1735691461123"],to:["1735691465223"],
     "var-task_id":[$id],"var-region":["test"],"var-hostname":["node-a"],
     "var-container_id":["container-cpu"],"var-scope":["_exists_:container_id"],
     "var-type":["process_cpu:cpu:nanoseconds:cpu:nanoseconds"]
   }
 else
   .path=="/d/autotracing-flame-redirect" and .query=={"var-id":[$id]}
 end
 ' <<< "${mcp_cpu_view}" > /dev/null || fatal "MCP CPU trace URL or integer is incorrect for ${mcp_cpu_id}"
	mcp_cpu_request=$(jq -c --argjson request "${mcp_cpu_request}" '.result.structuredContent.next_cursor as $cursor | $request | .page.cursor=($cursor // "")' "${MCP_RESPONSE}")
done
mcp_perf_request=$(jq -c '.tracer_ids=["trace-cpuidle-perf"] | del(.page.cursor)' <<< "${mcp_cpu_request}")
mcp_invalid_time_request=$(jq -c '.tracer_ids=["trace-cpuidle-invalid-time"] | .window.end="2025-01-01T00:33:00Z"' <<< "${mcp_perf_request}")
assert_mcp_tool query_traces "${mcp_invalid_time_request}" "${MCP_RESPONSE}" || fatal "MCP rejected a trace with invalid link timestamps"
jq -e '
 .result.structuredContent | .meta.status=="partial" and (.documents|length)==1 and
 any(.meta.issues[]; .path=="/documents/0/view_url" and .reason=="execution_failed") and
 (.documents[0] | .tracer_id=="trace-cpuidle-invalid-time" and (has("view_url")|not) and
   (.tracer_data | (has("flamedata")|not) and .profile_tool=="profiler" and .future_field=={value:true}))
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP failed to keep the reduced trace and report its link error"
assert_mcp_tool query_events "$(jq -c '.tracer_types=["autotracing"]' <<< "${mcp_perf_request}")" "${MCP_RESPONSE}" || fatal "MCP event query failed for a stored CPU trace"
jq -e '.result.structuredContent.documents[0] | .view_url==null and .tracer_data.flamedata[0].label=="perf"' "${MCP_RESPONSE}" > /dev/null || fatal "MCP event query changed the stored CPU trace"

assert_mcp_tool query_events "$(jq -c 'del(.page.cursor,.tracer_types)|.tracer_names=["future_tracer"]' <<< "${mcp_json_request}")" "${MCP_RESPONSE}" || fatal "MCP rejected an explicit historical tracer name"
jq -e '.result.structuredContent | (.documents|length)==1 and .documents[0].tracer_name=="future_tracer" and .documents[0].tracer_type=="event"' "${MCP_RESPONSE}" > /dev/null || fatal "MCP historical tracer selection failed"

mcp_event_request=$(jq -nc --argjson object "${mcp_object}" --argjson window "${mcp_window}" '{regions:["test"],object:$object,window:$window,tracer_names:["blk_device_health"],page:{limit:1}}')
assert_mcp_tool query_events "${mcp_event_request}" "${MCP_RESPONSE}" || fatal "query_events returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | (.documents | length) == 1 and .documents[0].timestamp == "2025-01-01T00:01:00Z" and .next_cursor != null and .meta.status=="ok" and (.meta|has("issues")|not)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP event primary time or pagination is incorrect"
assert_mcp_payload_integer sector 9007199254740993
jq -e '.result.structuredContent.documents[0] | .region == "test" and .hostname == "node-a" and .tracer_name == "blk_device_health" and .tracer_type == "event" and .observed_timestamp == "2025-01-01T00:01:00.000000000Z" and .uploaded_timestamp == "2025-01-02T00:00:00.000000000Z" and (.tracer_data | type) == "object" and (has("payload") | not)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP event did not preserve its stored document fields"
mcp_cursor=$(jq -r '.result.structuredContent.next_cursor' "${MCP_RESPONSE}")
assert_mcp_tool query_events "$(jq -c --arg cursor "${mcp_cursor}" '.page.cursor=$cursor' <<< "${mcp_event_request}")" "${MCP_RESPONSE}" || fatal "query_events returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | (.documents | length) == 1 and .documents[0].tracer_id == "event-b" and .next_cursor == null' "${MCP_RESPONSE}" > /dev/null || fatal "MCP cursor skipped, duplicated, or included an out-of-window record"
assert_mcp_tool_error query_traces "$(jq -c --arg cursor "${mcp_cursor}" '.tracer_types=["event"]|.page.cursor=$cursor' <<< "${mcp_event_request}")" invalid_argument "${MCP_RESPONSE}" || fatal "query_traces did not reject the request as expected; inspect ${MCP_RESPONSE}"
assert_mcp_tool_error query_events "$(jq -c --arg cursor "${mcp_cursor}x" '.page.cursor=$cursor' <<< "${mcp_event_request}")" invalid_argument "${MCP_RESPONSE}" || fatal "query_events did not reject the request as expected; inspect ${MCP_RESPONSE}"
assert_mcp_tool query_events "$(jq -c '.tracer_names=["dropwatch"]|.page.limit=10' <<< "${mcp_event_request}")" "${MCP_RESPONSE}" || fatal "MCP rejected packet addresses in dropwatch output"
jq -e '.result.structuredContent.documents | length==3 and any(.[]; .tracer_data.layers.ipv4.saddr=="10.0.0.1" and .tracer_data.layers.ipv4.daddr=="10.0.0.2") and any(.[]; .tracer_data.layers.ipv6.saddr=="2001:db8::1" and .tracer_data.layers.ipv6.daddr=="2001:db8::2") and any(.[]; .tracer_data.layers.arp.sender_ip=="10.0.0.1" and .tracer_data.layers.arp.target_ip=="10.0.0.2")' "${MCP_RESPONSE}" > /dev/null || fatal "MCP changed stored packet addresses"
assert_mcp_tool query_traces "$(jq -c 'del(.tracer_names)' <<< "${mcp_event_request}")" "${MCP_RESPONSE}" || fatal "query_traces returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.documents[0] | .tracer_type == "autotracing" and .tracer_id == "trace-a" and .started_timestamp == "2025-01-01T00:03:00.000000000Z" and .timestamp == "2025-01-01T00:03:00Z" and (.tracer_data | type) == "object" and (has("payload") | not)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP AutoTracing query crossed record types"

mcp_selector=$(jq -nc --argjson object "${mcp_object}" --argjson window "${mcp_window}" '{regions:["test"],object:$object,window:$window,profile_type_id:"process_cpu:cpu:nanoseconds:cpu:nanoseconds"}')
assert_mcp_tool query_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{selector:$selector}')" "${MCP_RESPONSE}" || fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.profile | .summary.sample_count == 2 and .summary.total_weight == 300 and .summary.unit == "nanoseconds" and .summary.kind == "cpu" and .summary.mode == "oncpu" and (.hotspots | length) == 1 and .hotspots[0].total_ratio == 1 and .view_url == null and (has("format") | not) and (has("flamegraph") | not)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP Profile summary or hotspot contract is incorrect"
assert_mcp_tool query_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{selector:($selector|.filters=[{name:"comm",operator:"eq",values:[{kind:"string",string:"worker"}]}]),sort_by:"self",top_n:1}')" "${MCP_RESPONSE}" || fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.profile | .summary.sample_count == 1 and .summary.total_weight == 100 and .hotspots[0].self_weight == 100 and (.summary.filters | length) == 1' "${MCP_RESPONSE}" > /dev/null || fatal "MCP sample labels were not applied before aggregation"
jq -e '.result.structuredContent.profile.view_url == null' "${MCP_RESPONSE}" > /dev/null || fatal "MCP linked an observation window to a page with upload-time semantics"
assert_mcp_tool query_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{selector:($selector|.filters=[{name:"comm",operator:"eq",values:[{kind:"string",string:"absent"}]}])}')" "${MCP_RESPONSE}" || fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.profile | .summary.sample_count == 0 and .hotspots == [] and .view_url == null' "${MCP_RESPONSE}" > /dev/null || fatal "MCP fabricated hotspots or a view link for an empty selection"
assert_mcp_tool_error query_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{selector:($selector|.filters=[{name:"hostname",operator:"eq",values:[{kind:"string",string:"node-b"}]}])}')" invalid_argument "${MCP_RESPONSE}" || fatal "query_profiles did not reject the request as expected; inspect ${MCP_RESPONSE}"
assert_mcp_tool_error query_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{selector:($selector|.filters=[{name:"undeclared",operator:"eq",values:[{kind:"string",string:"value"}]}])}')" unsupported "${MCP_RESPONSE}" || fatal "query_profiles did not reject the request as expected; inspect ${MCP_RESPONSE}"
assert_mcp_tool query_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{selector:($selector|.profile_type_id="process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"|.filters=[{name:"offcpu_reason",operator:"eq",values:[{kind:"string",string:"blocked"}]}])}')" "${MCP_RESPONSE}" || fatal "query_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.profile | .summary.sample_count == 1 and .summary.total_weight == 100 and .summary.mode == "offcpu"' "${MCP_RESPONSE}" > /dev/null || fatal "MCP off-CPU sample query used document-level matching"
assert_mcp_tool search_observations "$(jq -nc --argjson object "${mcp_object}" --argjson window "${mcp_window}" '{object:$object,window:$window,forms:["profile"],ids:["process_offcpu:offcpu:nanoseconds:offcpu:nanoseconds"]}')" "${MCP_RESPONSE}" || fatal "search_observations returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent.observations | length==1 and (.[0].labels | any(.name=="hostname" and .operators==["eq"])) and (.[0].labels | any(.name=="offcpu_reason" and .operators==["eq"])) and (.[0] | has("fields") | not) and (.[0] | has("formats") | not)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP catalog labels diverged from query capabilities or ignored ids"
assert_mcp_tool compare_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{baseline:($selector|.window.end="2025-01-01T00:04:00Z"),target:($selector|.window.start="2025-01-01T00:04:00Z"),method:"both",normalization:"none",match_by:"stack",top_n:1}')" "${MCP_RESPONSE}" || fatal "compare_profiles returned an invalid response; inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent | .comparable == true and .differences[0].delta == 100 and .differences[0].change_ratio == 1' "${MCP_RESPONSE}" > /dev/null || fatal "MCP Profile comparison is incorrect"

for mcp_quality in top unresolved loss; do
	assert_mcp_tool query_profiles "$(jq -nc --argjson selector "${mcp_selector}" --arg quality "${mcp_quality}" '{selector:($selector|.window=(if $quality=="top" then {start:"2025-01-01T00:08:00Z",end:"2025-01-01T00:10:00Z"} elif $quality=="unresolved" then {start:"2025-01-01T00:10:00Z",end:"2025-01-01T00:11:00Z"} else {start:"2025-01-01T00:11:00Z",end:"2025-01-01T00:12:00Z"} end)|.filters=[{name:"comm",operator:"eq",values:[{kind:"string",string:$quality}]}]),top_n:1}')" "${MCP_RESPONSE}" || fatal "MCP quality Profile query failed"
	case ${mcp_quality} in
	top)
		jq -e '.result.structuredContent | .profile.summary.sample_count==2 and (.profile.hotspots|length)==1 and .profile.hotspots[0].total_ratio<1 and .meta.status=="ok" and (.meta|has("issues")|not)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP requested Top N became incomplete"
		;;
	unresolved)
		jq -e '.result.structuredContent.meta | .status=="ok" and (.issues|length)==1 and .issues[0]=={path:"/profile",reason:"stack_frame_unresolved",impact:"limitation"}' "${MCP_RESPONSE}" > /dev/null || fatal "MCP unresolved frames did not remain a limitation"
		;;
	loss)
		jq -e '.result.structuredContent | .profile.summary.sample_count==1 and .meta.status=="partial" and (.meta.issues|length)==1 and .meta.issues[0]=={path:"/profile",reason:"sample_loss_detected",impact:"incomplete"}' "${MCP_RESPONSE}" > /dev/null || fatal "MCP reported sample loss was not incomplete"
		;;
	esac
done

# The same filter contract applies to each tool and each comparison side.
mcp_invalid_filters=$(jq -nc '
 {name:"hostname",operator:"eq",values:[{kind:"string",string:"node-a"}]} as $base |
 (["ne","in","regex","not_regex","exists","not_exists","unknown",""] | map(. as $op|$base|.operator=$op)) + [
 ($base|del(.operator)), ($base|.name=""), ($base|.values=[]), ($base|del(.values)),
 ($base|.values=null), ($base|.values[0].string=""), ($base|.values += .values),
 ($base|.values=[{kind:"integer",integer:1}]), ($base|.values[0].kind="unknown"),
 ($base|del(.values[0].string)), ($base|.values[0].integer=1), ($base|.extra=true),
 ($base|.values[0].extra=true)
 ] | .[]')
while IFS= read -r mcp_invalid_filter; do
	assert_mcp_invalid_arguments query_metrics "$(jq -c --argjson filter "${mcp_invalid_filter}" '.filters=[$filter]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP metrics accepted invalid filter: ${mcp_invalid_filter}"
	assert_mcp_invalid_arguments query_metrics "$(jq -c --argjson filter "${mcp_invalid_filter}" '.mode="comparison"|.baselines=[{id:"before",windows:[.window],filters:[$filter]}]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP metric baseline accepted invalid filter: ${mcp_invalid_filter}"
	for mcp_tool in query_events query_traces; do
		assert_mcp_invalid_arguments "${mcp_tool}" "$(jq -c --argjson filter "${mcp_invalid_filter}" 'del(.tracer_names)|.filters=[$filter]' <<< "${mcp_event_request}")" "${MCP_RESPONSE}" || fatal "${mcp_tool} accepted invalid filter: ${mcp_invalid_filter}"
	done
	assert_mcp_invalid_arguments query_profiles "$(jq -nc --argjson selector "${mcp_selector}" --argjson filter "${mcp_invalid_filter}" '{selector:($selector|.filters=[$filter])}')" "${MCP_RESPONSE}" || fatal "MCP Profile accepted invalid filter: ${mcp_invalid_filter}"
	for mcp_side in baseline target; do
		assert_mcp_invalid_arguments compare_profiles "$(jq -nc --arg side "${mcp_side}" --argjson selector "${mcp_selector}" --argjson filter "${mcp_invalid_filter}" '{baseline:$selector,target:$selector,method:"both",normalization:"none",match_by:"stack"}|.[$side].filters=[$filter]')" "${MCP_RESPONSE}" || fatal "MCP Profile ${mcp_side} accepted invalid filter: ${mcp_invalid_filter}"
	done
done <<< "${mcp_invalid_filters}"

for mcp_literal in 'node-.*' ' node-a ' NODE-A; do
	assert_mcp_tool query_metrics "$(jq -c --arg value "${mcp_literal}" '.mode="time_series"|.filters[0].values[0].string=$value' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP rejected a literal metric label"
	jq -e '.result.structuredContent.series==[]' "${MCP_RESPONSE}" > /dev/null || fatal "MCP changed metric label whitespace, case, or regex meaning"
done
assert_mcp_tool query_metrics "$(jq -c '.mode="time_series"|.filters[0].values[0].string="node.*"|.max_series=1' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP regex-shaped equality matched other nodes"
jq -e '.result.structuredContent | (.series|length)==1 and .series[0].labels.hostname=="node.*" and all(.series[0].points[]; .value==7)' "${MCP_RESPONSE}" > /dev/null || fatal "MCP did not match the stored regex-shaped label literally"

for mcp_mode in time_series summary changes comparison; do
	for mcp_names in omitted empty; do
		mcp_all_metrics_request=$(jq -c --arg mode "${mcp_mode}" --arg names "${mcp_names}" '
 .mode=$mode | if $names=="omitted" then del(.names) else .names=[] end |
 if $mode=="comparison" then .baselines=[{id:"same",windows:[.window]}] else . end
 ' <<< "${mcp_metric_request}")
		assert_mcp_tool query_metrics "${mcp_all_metrics_request}" "${MCP_RESPONSE}" || fatal "MCP ${mcp_mode} lost the ${mcp_names} names query"
		jq -e '.result.structuredContent.definitions|map(.name)|sort==["mcp_counter_total","mcp_shape","mcp_value"]' "${MCP_RESPONSE}" > /dev/null || fatal "MCP full-name query ignored its exact node filter"
	done
done
assert_mcp_tool query_metrics "$(jq -c '.mode="summary"|.regions=[]|.filters += [{name:"region",operator:"eq",values:[{kind:"string",string:"test"}]}]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP did not resolve an equality region filter"
assert_mcp_tool_error query_metrics "$(jq -c '.filters += [{name:"region",operator:"eq",values:[{kind:"string",string:"other"}]}]' <<< "${mcp_metric_request}")" invalid_argument "${MCP_RESPONSE}" || fatal "MCP accepted a conflicting region filter"
assert_mcp_tool query_metrics "$(jq -c '.mode="comparison"|.baselines=[{id:"other-node",windows:[.window],filters:[{name:"hostname",operator:"eq",values:[{kind:"string",string:"node-b"}]}]}]' <<< "${mcp_metric_request}")" "${MCP_RESPONSE}" || fatal "MCP rejected baseline equality filters"
jq -e '.result.structuredContent.statistics | (map(.labels.hostname)|unique)==["node-a","node-b"] and all(.[]|select(.labels.hostname=="node-b"); .value==1 or (.function=="stddev" and .value==0) or (.function=="count" and .value==8))' "${MCP_RESPONSE}" > /dev/null || fatal "MCP did not apply the metric baseline filters"

for mcp_tool in query_events query_traces; do
	mcp_id=event-a
	mcp_tracer=blk_device_health
	if [[ ${mcp_tool} == query_traces ]]; then
		mcp_id=trace-a
		mcp_tracer=iotracing
	fi
	assert_mcp_tool "${mcp_tool}" "$(jq -c --arg tracer "${mcp_tracer}" --arg literal "${MCP_FILTER_LITERAL}" '.tracer_names=[$tracer]|.page.limit=10|.filters=[{name:"container_id",operator:"eq",values:[{kind:"string",string:$literal}]},{name:"hostname",operator:"eq",values:[{kind:"string",string:"node-a"}]}]' <<< "${mcp_event_request}")" "${MCP_RESPONSE}" || fatal "${mcp_tool} rejected exact filters"
	jq -e --arg id "${mcp_id}" --arg literal "${MCP_FILTER_LITERAL}" '.result.structuredContent.documents | length==1 and .[0].tracer_id==$id and .[0].container_id==$literal' "${MCP_RESPONSE}" > /dev/null || fatal "${mcp_tool} changed literal equality or ignored AND filters"
	assert_mcp_tool "${mcp_tool}" "$(jq -c --arg tracer "${mcp_tracer}" '.tracer_names=[$tracer]|.filters=[{name:"container_id",operator:"eq",values:[{kind:"string",string:" container.+"}]}]' <<< "${mcp_event_request}")" "${MCP_RESPONSE}" || fatal "${mcp_tool} rejected a regex-shaped literal"
	jq -e '.result.structuredContent.documents==[]' "${MCP_RESPONSE}" > /dev/null || fatal "${mcp_tool} interpreted equality as a regex"
done
for mcp_literal in 'worker|other' ' worker ' WORKER; do
	assert_mcp_tool query_profiles "$(jq -nc --argjson selector "${mcp_selector}" --arg value "${mcp_literal}" '{selector:($selector|.filters=[{name:"comm",operator:"eq",values:[{kind:"string",string:$value}]}])}')" "${MCP_RESPONSE}" || fatal "MCP rejected a literal Profile sample filter"
	jq -e '.result.structuredContent.profile.summary.sample_count==0' "${MCP_RESPONSE}" > /dev/null || fatal "MCP changed Profile label whitespace, case, or regex meaning"
done
assert_mcp_tool compare_profiles "$(jq -nc --argjson selector "${mcp_selector}" '{baseline:($selector|.filters=[{name:"comm",operator:"eq",values:[{kind:"string",string:"worker"}]}]),target:($selector|.filters=[{name:"comm",operator:"eq",values:[{kind:"string",string:"other"}]}]),method:"both",normalization:"none",match_by:"stack"}')" "${MCP_RESPONSE}" || fatal "MCP rejected equality filters on Profile comparison sides"
jq -e '.result.structuredContent | .comparable==true and .baseline.total_weight==100 and .target.total_weight==200 and .differences[0].delta==100' "${MCP_RESPONSE}" > /dev/null || fatal "MCP did not apply both Profile comparison filters"

# Each document fits alone but exceeds the limit when duplicated as JSON text.
jq -nc '
 ["large-a","large-b"][] | {index:{_id:.}}, {
 region:"test",hostname:"node-a",tracer_id:.,tracer_type:"event",tracer_name:"blk_device_health",
 observed_timestamp:"2025-01-01T00:07:00Z",uploaded_timestamp:"2025-01-02T00:00:00Z",
 tracer_data:{type:"block_error",device:"中文设备",sector:1,details:("中\\\"\n"*2000)}
 }' > "${HUATUO_BAMAI_TEST_TMPDIR}/large-observations.ndjson"
storage_curl --fail -X POST "${STORAGE_ADDR}/${MCP_INDEX}/_bulk?refresh=true" \
	-H 'Content-Type: application/x-ndjson' --data-binary "@${HUATUO_BAMAI_TEST_TMPDIR}/large-observations.ndjson" \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/seed-large.json"
jq -e '.errors == false' "${HUATUO_BAMAI_TEST_TMPDIR}/seed-large.json" > /dev/null || fatal "MCP large fixture writes failed"
huatuo_apiserver_stop
mcp_output_limit=${MCP_OUTPUT_LIMIT}
mcp_dashboard_base_url=""
integration_huatuo_apiserver_start write_config_apiserver_mcp
unset mcp_dashboard_base_url
assert_mcp_tool query_traces "${mcp_perf_request}" "${MCP_RESPONSE}" || fatal "MCP CPU trace query failed without a Grafana URL"
jq -e '
 .result.structuredContent | .meta.status=="ok" and (.documents|length)==1 and
 (.documents[0] | .tracer_id=="trace-cpuidle-perf" and (has("view_url")|not) and
   (.tracer_data | (has("flamedata")|not) and .profile_tool=="perf" and .future_field=={value:true}))
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP failed to reduce a CPU trace without a Grafana URL"
mcp_large_request=$(jq -c '.tracer_ids=["large-a","large-b"]|.page={limit:2}' <<< "${mcp_event_request}")
for mcp_large_id in large-a large-b; do
	assert_mcp_tool query_events "${mcp_large_request}" "${MCP_RESPONSE}" || fatal "MCP rejected a single-copy payload below the output limit"
	jq -e --arg id "${mcp_large_id}" --slurpfile seed "${HUATUO_BAMAI_TEST_TMPDIR}/large-observations.ndjson" '
 .result.structuredContent | (.documents|length)==1 and .documents[0].tracer_id==$id and
 .documents[0].tracer_data.details==$seed[1].tracer_data.details
 ' "${MCP_RESPONSE}" > /dev/null || fatal "MCP output pagination changed or skipped a large payload"
	mcp_payload_size=$(python3 -c 'import json,sys; print(len(json.dumps(json.load(open(sys.argv[1],encoding="utf-8"))["result"]["structuredContent"],ensure_ascii=False,separators=(",", ":")).encode()))' "${MCP_RESPONSE}") \
		|| fatal "cannot measure MCP structured response size; inspect ${MCP_RESPONSE}"
	((mcp_payload_size > MCP_OUTPUT_LIMIT / 2 && mcp_payload_size <= MCP_OUTPUT_LIMIT)) || fatal "MCP output fixture does not exercise the single-copy budget"
	mcp_cursor=$(jq -r '.result.structuredContent.next_cursor // ""' "${MCP_RESPONSE}")
	if [[ ${mcp_large_id} == large-a ]]; then
		[[ -n ${mcp_cursor} ]] || fatal "MCP did not paginate at the output limit"
		mcp_large_request=$(jq -c --arg cursor "${mcp_cursor}" '.page.cursor=$cursor' <<< "${mcp_large_request}")
	else
		[[ -z ${mcp_cursor} ]] || fatal "MCP returned a cursor after the last large payload"
	fi
done
jq -c 'if has("tracer_data") then .tracer_data.details*=4 else . end' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/large-observations.ndjson" > "${HUATUO_BAMAI_TEST_TMPDIR}/oversized-observations.ndjson"
storage_curl --fail -X POST "${STORAGE_ADDR}/${MCP_INDEX}/_bulk?refresh=true" \
	-H 'Content-Type: application/x-ndjson' --data-binary "@${HUATUO_BAMAI_TEST_TMPDIR}/oversized-observations.ndjson" \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/seed-oversized.json"
jq -e '.errors == false' "${HUATUO_BAMAI_TEST_TMPDIR}/seed-oversized.json" > /dev/null || fatal "MCP oversized fixture writes failed"
assert_mcp_tool_error query_events "$(jq -c 'del(.page.cursor)' <<< "${mcp_large_request}")" output_limit_exceeded "${MCP_RESPONSE}" || fatal "MCP accepted a payload above the output limit"
# Exercise tool errors and partial results through the running apiserver.
# The fixture controls backend failures; Shell owns the public-contract assertions.
huatuo_apiserver_stop
printf '%s\n' timeout > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
python3 "${ROOT_DIR}/integration/testdata/test_mcp_query_backend.py" \
	"${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode" \
	"${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-port" \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend.log" 2>&1 &
mcp_fault_backend_pid=$!
wait_until 10 1 test -s "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-port" || fatal "MCP fault backend did not bind a port"
mcp_prometheus_address="http://127.0.0.1:$(< "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-port")"
wait_until 10 1 curl -fsS "${CURL_TIMEOUT[@]}" "${mcp_prometheus_address}/ready" > /dev/null || fatal "MCP fault backend did not become ready"
integration_huatuo_apiserver_start write_config_apiserver_mcp
mcp_fault_request=$(jq -nc --argjson window "${mcp_window}" '{regions:["test"],names:["mcp_value"],window:$window,mode:"time_series",max_series:1}')
for mcp_fault_mode in timeout denied failure budget; do
	printf '%s\n' "${mcp_fault_mode}" > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
	case ${mcp_fault_mode} in
	timeout) mcp_fault_reason=timeout ;;
	denied) mcp_fault_reason=backend_access_denied ;;
	failure) mcp_fault_reason=query_failed ;;
	budget) mcp_fault_reason=evaluation_limit_exceeded ;;
	esac
	assert_mcp_tool_error query_metrics "${mcp_fault_request}" "${mcp_fault_reason}" "${MCP_RESPONSE}" || fatal "MCP backend error classification changed for ${mcp_fault_mode}"
	jq -e '.result.content[0].text | fromjson | .retryable==false and (.message|length)>0' "${MCP_RESPONSE}" > /dev/null || fatal "MCP tool error omitted its public policy"
	jq -e 'tostring | (contains("private-backend-diagnostics") or contains("backend.invalid") or contains("private-index")) | not' "${MCP_RESPONSE}" > /dev/null || fatal "MCP exposed backend diagnostics"
done
printf '%s\n' partial > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
assert_mcp_tool query_metrics "$(jq -c '.names += ["mcp_fault"]' <<< "${mcp_fault_request}")" "${MCP_RESPONSE}" || fatal "MCP discarded successful results after a backend timeout"
jq -e '
 .result.structuredContent |
 .meta.status=="partial" and (.series|length)==1 and .series[0].metric_id=="mcp_value" and
 any(.meta.issues[]; .reason=="execution_timed_out" and .metric_id=="mcp_fault" and .path=="/series") and
 (tostring | contains("private-backend-diagnostics") | not)
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP partial timeout classification or retained data changed"

# Reuse the same service process and query routes against controlled ES failures.
huatuo_apiserver_stop
mcp_elasticsearch_address=${mcp_prometheus_address}
printf '%s\n' es_page > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
integration_huatuo_apiserver_start write_config_apiserver_mcp
mcp_fault_event_request=$(jq -c '.page={limit:1}|del(.tracer_ids)' <<< "${mcp_event_request}")
printf '%s\n' es_json > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
assert_mcp_tool query_events "$(jq -c '.page.limit=2' <<< "${mcp_fault_event_request}")" "${MCP_RESPONSE}" || fatal "MCP rejected JSON beyond the float64 range"
jq -e '.result.structuredContent | (.documents|length)==2 and .next_cursor==null and .meta.status=="ok" and all(.documents[]; .tracer_data.sources==["device-a"] and .tracer_data.completeness=={status:"observed"})' "${MCP_RESPONSE}" > /dev/null || fatal "MCP changed generic JSON fields or query status"
assert_mcp_payload_integer counter "$(printf '1%0399d' 0)"
printf '%s\n' es_json_null > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
assert_mcp_tool_error query_events "${mcp_fault_event_request}" query_failed "${MCP_RESPONSE}" || fatal "MCP accepted a null stored payload"
for mcp_fault_mode in es_window es_denied es_failure es_timeout es_timeout_shard; do
	printf '%s\n' "${mcp_fault_mode}" > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
	case ${mcp_fault_mode} in
	es_window) mcp_fault_reason=result_window_exceeded ;;
	es_denied) mcp_fault_reason=backend_access_denied ;;
	es_failure) mcp_fault_reason=query_failed ;;
	es_timeout | es_timeout_shard) mcp_fault_reason=timeout ;;
	esac
	assert_mcp_tool_error query_events "${mcp_fault_event_request}" "${mcp_fault_reason}" "${MCP_RESPONSE}" || fatal "MCP ES error classification changed for ${mcp_fault_mode}"
	jq -e 'tostring | (contains("private-backend-diagnostics") or contains("backend.invalid") or contains("private-index")) | not' "${MCP_RESPONSE}" > /dev/null || fatal "MCP exposed ES diagnostics"

	# The same backend failure crosses the Profile service and HTTP error mapping.
	mcp_profile_status=503
	mcp_profile_code=service_unavailable
	if [[ ${mcp_fault_mode} == es_window ]]; then
		mcp_profile_status=400
		mcp_profile_code=invalid_request
	fi
	assert_profile_query "${APISERVER_ADDR}" "${API_TOKEN}" SelectMergeStacktraces \
		'{"profileTypeID":"process_cpu:cpu:nanoseconds:cpu:nanoseconds","labelSelector":"{scope=\"host\",region=\"test\",hostname=\"node-a\"}","start":1735689600000,"end":1735690080000}' \
		"${HUATUO_BAMAI_TEST_TMPDIR}/profile-query-error.json" "${mcp_profile_status}"
	jq -e --arg code "${mcp_profile_code}" '
 .error.code==$code and (.error.message|length)>0 and
 (tostring | (contains("private-backend-diagnostics") or contains("backend.invalid") or contains("private-index")) | not)
 ' "${HUATUO_BAMAI_TEST_TMPDIR}/profile-query-error.json" > /dev/null || fatal "Profile HTTP error contract changed for ${mcp_fault_mode}"
done

printf '%s\n' es_partial > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
assert_mcp_tool query_events "${mcp_fault_event_request}" "${MCP_RESPONSE}" || fatal "MCP discarded partial ES results"
jq -e '
 .result.structuredContent | .meta.status=="partial" and (.documents|length)==1 and
 .documents[0].tracer_id=="event-a" and (.next_cursor // "")=="" and
 (.meta.issues|length)==2 and
 any(.meta.issues[]; .path=="/documents" and .reason=="execution_timed_out" and .impact=="incomplete") and
 any(.meta.issues[]; .path=="/documents" and .reason=="shard_failed" and .retryable==true) and
 (tostring | (contains("private-backend-diagnostics") or contains("private-index")) | not)
' "${MCP_RESPONSE}" > /dev/null || fatal "MCP lost simultaneous ES failures or returned an unsafe cursor"

printf '%s\n' es_page > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
assert_mcp_tool query_events "${mcp_fault_event_request}" "${MCP_RESPONSE}" || fatal "MCP normal ES pagination failed"
jq -e '.result.structuredContent | .meta.status=="ok" and (.documents|length)==1 and .documents[0].tracer_id=="event-a" and (.next_cursor|length)>0' "${MCP_RESPONSE}" > /dev/null || fatal "MCP normal page omitted its continuation cursor"
mcp_cursor=$(jq -r '.result.structuredContent.next_cursor' "${MCP_RESPONSE}")
assert_mcp_tool query_events "$(jq -c --arg cursor "${mcp_cursor}" '.page.cursor=$cursor' <<< "${mcp_fault_event_request}")" "${MCP_RESPONSE}" || fatal "MCP normal ES continuation failed"
jq -e '.result.structuredContent | .meta.status=="ok" and (.documents|length)==1 and .documents[0].tracer_id=="event-b" and (.next_cursor // "")==""' "${MCP_RESPONSE}" > /dev/null || fatal "MCP continuation duplicated or skipped an ES result"

# Each subquery fits; the combined identities must use the same budget error.
printf '%s\n' merged > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
for mcp_mode in time_series summary; do
	mcp_merged_request=$(jq -c --arg mode "${mcp_mode}" '.mode=$mode|.names=["mcp_value","mcp_other"]' <<< "${mcp_fault_request}")
	assert_mcp_tool_error query_metrics "${mcp_merged_request}" evaluation_limit_exceeded "${MCP_RESPONSE}" || fatal "MCP merged ${mcp_mode} budget was misclassified"
	assert_mcp_tool query_metrics "$(jq -c '.max_series=2' <<< "${mcp_merged_request}")" "${MCP_RESPONSE}" || fatal "MCP rejected a merged result at the series limit"
	jq -e '.result.structuredContent.definitions|length==2' "${MCP_RESPONSE}" > /dev/null || fatal "MCP series boundary fixture did not return both metrics"
done
printf '%s\n' comparison > "${HUATUO_BAMAI_TEST_TMPDIR}/mcp-backend-mode"
mcp_comparison_request=$(jq -c '.mode="comparison"|.baselines=[{id:"before",windows:[{start:"2024-12-31T23:00:00Z",end:"2024-12-31T23:08:00Z"}]}]' <<< "${mcp_fault_request}")
assert_mcp_tool_error query_metrics "${mcp_comparison_request}" evaluation_limit_exceeded "${MCP_RESPONSE}" || fatal "MCP cross-window series budget was misclassified"
assert_mcp_tool query_metrics "$(jq -c '.max_series=2' <<< "${mcp_comparison_request}")" "${MCP_RESPONSE}" || fatal "MCP rejected comparison identities at the series limit"
jq -e '.result.structuredContent.statistics|map(.labels.cpu)|unique|length==2' "${MCP_RESPONSE}" > /dev/null || fatal "MCP comparison fixture did not exercise distinct window identities"
assert_log_has_no_failure "${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log" huatuo-apiserver || fatal "apiserver logged an unexpected failure; inspect ${HUATUO_BAMAI_TEST_TMPDIR}/apiserver.log"
