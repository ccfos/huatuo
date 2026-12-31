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

# Verify the config-to-storage irqtracing path with deterministic proc/stat
# samples and the real CLI/BPF subprocess.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"
source "${ROOT_DIR}/integration/config.sh"

require_commands jq ss docker
docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
tracepoint_available irq softirq_raise || skip "irq/softirq_raise is unavailable"
tracepoint_available irq softirq_entry || skip "irq/softirq_entry is unavailable"

readonly IRQTRACING_FIXTURE_ROOT="${HUATUO_BAMAI_TEST_TMPDIR}/irqtracing-fixture"
readonly IRQTRACING_STAT="${IRQTRACING_FIXTURE_ROOT}/proc/stat"
readonly IRQTRACING_RESULT="${HUATUO_BAMAI_TEST_TMPDIR}/irq-result.json"
readonly IRQTRACING_PUBLICATION="${HUATUO_BAMAI_TEST_TMPDIR}/irq-publication.json"
readonly IRQTRACING_INDEX=$(storage_test_index irqtracing-integration)

mkdir -p \
	"${IRQTRACING_FIXTURE_ROOT}/bin" \
	"${IRQTRACING_FIXTURE_ROOT}/bpf" \
	"${IRQTRACING_FIXTURE_ROOT}/proc" \
	"${IRQTRACING_FIXTURE_ROOT}/sys" \
	"${IRQTRACING_FIXTURE_ROOT}/dev"

cp "${HUATUO_BAMAI_BIN}" "${IRQTRACING_FIXTURE_ROOT}/bin/huatuo-bamai"
cp "${ROOT_DIR}/_output/bin/irqtracing" "${IRQTRACING_FIXTURE_ROOT}/bin/irqtracing"
cp "${ROOT_DIR}/_output/bpf/irqtracing.o" "${IRQTRACING_FIXTURE_ROOT}/bpf/irqtracing.o"

write_stat_sample() {
	printf 'cpu0 %d 0 0 900 0 %d 0 0\n' "$1" "$2" > "${IRQTRACING_STAT}"
	wait_until 5 0.05 stat_sample_consumed \
		|| fatal "huatuo-bamai did not finish reading the proc/stat sample"
}

# Waiting for the reader to close the FIFO preserves one sample per open. If
# the next writer opens earlier, Scanner can consume both samples before EOF.
stat_sample_consumed() {
	local pid fd
	[[ -r "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid" ]] || return 1
	pid=$(< "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid")
	for fd in "/proc/${pid}/fd/"*; do
		[[ -e "${fd}" ]] || continue
		[[ "${fd}" -ef "${IRQTRACING_STAT}" ]] && return 1
	done
	return 0
}

serve_stat_samples() {
	local mode=$1
	if [[ $mode == spike ]]; then
		write_stat_sample 100 0
		write_stat_sample 150 0
		write_stat_sample 200 0
	fi

	local irq=0
	while :; do
		irq=$((irq + 50))
		write_stat_sample 200 "${irq}"
	done
}

irq_profile_is_published() {
	local mode=$1 tracer_task_id
	storage_curl --fail -H 'Content-Type: application/json' \
		"${STORAGE_ADDR}/${IRQTRACING_INDEX}*/_search" \
		-d '{"query":{"term":{"tracer_name.keyword":"irqtracing"}}}' \
		> "${IRQTRACING_RESULT}" || return 1
	tracer_task_id=$(jq -er --arg mode "$mode" '
		.hits.hits | select(all(.[]; ._id == ._source.tracer_id)) | map(._source) as $documents |
		($documents | map(select(.tracer_type == "autotracing" and .tracer_data.mode == $mode))) as $events |
		($documents | map(select(.tracer_type == "profiling" and .tracer_task_id == $events[0].tracer_id))) as $profiles |
		select(($events | length) == 1 and ($profiles | length) == 1 and
		    ($events[0] | .tracer_id != "" and .tracer_task_id == .tracer_id and .started_timestamp == $profiles[0].started_timestamp and ($profiles[0].observed_timestamp | type) == "string" and
		        .uploaded_timestamp >= $profiles[0].uploaded_timestamp and
		        (.tracer_data | .profile_status == "ready" and .profile_cpu == 0 and
		            .irq_sample_interval_secs == 1 and .irq_percent == 100 and
		            (if $mode == "spike" then
		                .irq_percent_delta == 100 and .irq_percent_delta_threshold == 1 and .irq_cpus_threshold == 1 and
		                .profile_should_cpus == [{cpu:0, previous_usage:0, current_usage:100, delta_usage:100}]
		            else
		                .irq_percent_threshold == 100 and .irq_sample_threshold == 10 and
		                .profile_should_cpus == [{cpu:0, previous_usage:100, current_usage:100, delta_usage:0}]
		            end))) and
		    ($profiles[0] | .tracer_id != .tracer_task_id and .profile_data.profile_type == "irqtracing:irq:count:irq:count" and
		        .profile_data.profile.time_nanos > 0 and .profile_data.profile.duration_nanos > 0 and
		        (has("tracer_data") | not))) | $events[0].tracer_id
	' "${IRQTRACING_RESULT}") || return 1
	storage_curl --fail -H 'Content-Type: application/json' \
		"${STORAGE_ADDR}/${IRQTRACING_INDEX}*/_search" \
		-d "$(jq -nc --arg id "profiling-publication:${tracer_task_id}" '{query:{ids:{values:[$id]}}}')" \
		> "${IRQTRACING_PUBLICATION}" || return 1
	jq -e '.hits.hits | length == 1' "${IRQTRACING_PUBLICATION}" > /dev/null
}

write_irqtracing_test_config() {
	write_config_bamai_irqtracing_autotracing
	write_config_storage_local "${HUATUO_BAMAI_TEST_TMPDIR}/events"
}

mkfifo "${IRQTRACING_STAT}"
irqtracing_stat_writer_pid=""
stop_irqtracing_case() {
	huatuo_bamai_stop "${HUATUO_BAMAI_TEST_TMPDIR}" || true
	if [[ -n "${irqtracing_stat_writer_pid}" ]]; then
		kill "${irqtracing_stat_writer_pid}" 2> /dev/null || true
		wait "${irqtracing_stat_writer_pid}" 2> /dev/null || true
		irqtracing_stat_writer_pid=""
	fi
}

cleanup_stat_writer() {
	local status=$?
	if ((status != 0)); then storage_dump_logs || true; fi
	stop_irqtracing_case
	storage_stop || true
}
trap cleanup_stat_writer EXIT

storage_start

HUATUO_BAMAI_BIN="${IRQTRACING_FIXTURE_ROOT}/bin/huatuo-bamai"
for mode in spike sustained; do
	serve_stat_samples "$mode" &
	irqtracing_stat_writer_pid=$!

	integration_huatuo_bamai_start \
		write_irqtracing_test_config \
		--region dev \
		--procfs-prefix "${IRQTRACING_FIXTURE_ROOT}" \
		--disable-kubelet \
		--log-level debug

	wait_until 30 1 irq_profile_is_published "$mode" \
		|| fatal "IRQ ${mode} event, profiling window or publication marker is missing; inspect irq-result.json and irq-publication.json"
	stop_irqtracing_case
done
