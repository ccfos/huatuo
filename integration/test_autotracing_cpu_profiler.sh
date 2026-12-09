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

# Verify the CPU tool selection, real profiler/toolstream publication, and event
# correlation through the Grafana link endpoint.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/lib_continuous_profiling.sh"
source "${ROOT_DIR}/integration/lib_apiserver_query.sh"
source "${ROOT_DIR}/integration/config.sh"

require_commands curl jq ss docker
docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
require_readable /sys/kernel/btf/vmlinux

readonly CPU_PROFILER_FIXTURE="${HUATUO_BAMAI_TEST_TMPDIR}/cpu-profiler-fixture"
readonly CPU_PROFILER_STAT="${CPU_PROFILER_FIXTURE}/proc/stat"
readonly CPU_PROFILER_EVENT="${HUATUO_BAMAI_TEST_TMPDIR}/events/cpusys"
readonly CPU_PROFILER_API_TOKEN=cpu-profiler-integration-admin
cpu_profiler_load_pid=""
cpu_profiler_stat_writer_pid=""

cleanup_cpu_profiler() {
	local status=$?
	stop_and_wait_by_pid "${cpu_profiler_load_pid}" 5 || true
	if ((status != 0)); then storage_dump_logs || true; fi
	huatuo_bamai_stop "${HUATUO_BAMAI_TEST_TMPDIR}" || true
	huatuo_apiserver_stop "${HUATUO_BAMAI_TEST_TMPDIR}" || true
	stop_and_wait_by_pid "${cpu_profiler_stat_writer_pid}" 5 || true
	storage_stop || true
}
trap cleanup_cpu_profiler EXIT

write_config_cpu_profiler_apiserver() {
	write_config_apiserver_http "127.0.0.1:${APISERVER_PORT}"
	write_config_apiserver_agent 11008 integration-node-token
	write_config_apiserver_admin "${CPU_PROFILER_API_TOKEN}"
	write_config_apiserver_elasticsearch "${STORAGE_ADDR}" integration integration cpu-profiler-integration
}

cpu_profiler_stat_sample_consumed() {
	local pid fd
	[[ -r "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid" ]] || return 1
	pid=$(< "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid")
	[[ -d "/proc/${pid}/fd" ]] || return 1
	for fd in "/proc/${pid}/fd/"*; do
		[[ -e "${fd}" ]] || continue
		[[ "${fd}" -ef "${CPU_PROFILER_STAT}" ]] && return 1
	done
	return 0
}

write_cpu_profiler_stat_sample() {
	printf 'cpu %d 0 %d 800\n' "$1" "$2" > "${CPU_PROFILER_STAT}"
	# Do not let the next writer join a reader that still owns this sample.
	wait_until 5 0.05 cpu_profiler_stat_sample_consumed \
		|| fatal "huatuo-bamai did not finish reading the CPU statistics sample"
}

serve_cpu_profiler_stat_samples() {
	write_cpu_profiler_stat_sample 100 100
	write_cpu_profiler_stat_sample 190 110
	# Keep later reads unblocked without creating another usage delta.
	while :; do
		write_cpu_profiler_stat_sample 210 190
	done
}

cpusys_trigger_ready() {
	local event_file=$1
	[[ -s $event_file ]] || return 1
	jq -e '
	.tracer_data.profile_tool == "profiler" and
	.tracer_name == "cpusys" and .tracer_type == "autotracing" and
	.tracer_data.system_percent == 80 and
	.tracer_data.system_percent_delta == 70 and
	.tracer_data.flamedata == null and
	(.tracer_id | length > 0)
	' "$event_file" > /dev/null || return 1
}

cpu_profiler_view_ready() {
	local task_id=$1 response=$2
	fetch_autotracing_views "${APISERVER_ADDR}" "${CPU_PROFILER_API_TOKEN}" cpusys dev "$response" || return 1
	profile_view_window "$(< "$response")" "$task_id" 'process_cpu:cpu:nanoseconds:cpu:nanoseconds' > /dev/null
}

mkdir -p "${CPU_PROFILER_FIXTURE}/proc" "${CPU_PROFILER_FIXTURE}/sys"
mkfifo "${CPU_PROFILER_STAT}"
storage_start

# The synthetic counters only trigger profiling; real sampling needs CPU activity.
bash -c 'while :; do :; done' &
cpu_profiler_load_pid=$!
kill -0 "${cpu_profiler_load_pid}" 2> /dev/null \
	|| fatal "CPU profiling workload exited before collection"

serve_cpu_profiler_stat_samples &
cpu_profiler_stat_writer_pid=$!
# Only the CPU sampler may consume the FIFO; unrelated tracers are not under test.
integration_huatuo_bamai_start \
	write_config_bamai_cpusys_profiler \
	--region dev \
	--procfs-prefix "${CPU_PROFILER_FIXTURE}" \
	--disable-tracing blk_iostat \
	--disable-tracing irqtracing \
	--disable-tracing tcp_retransmit \
	--disable-kubelet \
	--log-debug

cpu_profiler_deadline=$((SECONDS + 45))
wait_until 45 1 cpusys_trigger_ready "$CPU_PROFILER_EVENT" \
	|| fatal "CPU trigger event missing; inspect ${CPU_PROFILER_EVENT}"
cpu_profiler_task_id=$(jq -er .tracer_id "$CPU_PROFILER_EVENT")
wait_until "$((cpu_profiler_deadline - SECONDS))" 1 profiling_publication_ready \
	'cpu-profiler-integration*' "$cpu_profiler_task_id" \
	'process_cpu:cpu:nanoseconds:cpu:nanoseconds' "$HUATUO_BAMAI_TEST_TMPDIR" \
	|| fatal "CPU profile or publication marker missing; inspect profiling-publication.json"
APISERVER_PORT=$(allocate_available_port) || fatal "failed to allocate a CPU test apiserver port"
APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
integration_huatuo_apiserver_start write_config_cpu_profiler_apiserver
cpu_profiler_view="${HUATUO_BAMAI_TEST_TMPDIR}/cpu-profiler-view.json"
wait_until 20 1 cpu_profiler_view_ready "$cpu_profiler_task_id" "$cpu_profiler_view" \
	|| fatal "cpusys flame graph link is missing its task, type or time range. Inspect ${cpu_profiler_view}"
cat "${CPU_PROFILER_EVENT}"
assert_log_has_no_failure "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" "huatuo-bamai"
