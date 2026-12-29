#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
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

# Exercise the standalone command and daemon metrics with real scheduler hooks,
# perf transport, and kubelet discovery. Exact attribution has unit coverage.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

source "${ROOT_DIR}/integration/lib_sched_blame_workload.sh"

readonly SCHED_BLAME_BIN="${ROOT_DIR}/_output/bin/sched-blame"
readonly BPF_DIR="${ROOT_DIR}/_output/bpf"
readonly CHECKER="${ROOT_DIR}/integration/testdata/test_sched_blame_csv.py"
readonly TRACER_LOG="${HUATUO_BAMAI_TEST_TMPDIR}/sched-blame.log"
readonly RATIO_FILE="${HUATUO_BAMAI_TEST_TMPDIR}/ratios.csv"
readonly PHASE_FILE="${HUATUO_BAMAI_TEST_TMPDIR}/phases.tsv"
tracer_pid=""

cleanup() {
	local status=$?
	trap - EXIT
	# The runner allows five seconds for signal cleanup. Request Kubernetes
	# deletion first, without waiting for finalizers, before stopping the tracer.
	if [[ ${namespace_created} == true && (${status} == 130 || ${status} == 143) ]]; then
		kubectl --request-timeout=2s delete namespace "${TEST_NAMESPACE}" --wait=false || true
		namespace_created=false
	fi
	if [[ -n ${tracer_pid} ]]; then
		stop_by_pid "${tracer_pid}" 2
		wait "${tracer_pid}" 2> /dev/null || true
	fi
	huatuo_bamai_stop || status=1
	if [[ ${namespace_created} == true ]]; then
		if [[ ${status} -ne 0 ]]; then
			kubectl --request-timeout=10s -n "${TEST_NAMESPACE}" get pods -o yaml \
				> "${HUATUO_BAMAI_TEST_TMPDIR}/pods-at-exit.yaml" 2>&1 || true
			kubectl --request-timeout=10s -n "${TEST_NAMESPACE}" logs "${TARGET_POD}" \
				> "${HUATUO_BAMAI_TEST_TMPDIR}/target-at-exit.log" 2>&1 || true
			kubectl --request-timeout=10s -n "${TEST_NAMESPACE}" logs "${COMPETITOR_POD}" \
				> "${HUATUO_BAMAI_TEST_TMPDIR}/competitor-at-exit.log" 2>&1 || true
		fi
		kubectl --request-timeout=40s delete namespace "${TEST_NAMESPACE}" \
			--wait=true --timeout=30s || status=1
	fi
	exit "${status}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

[[ -x ${SCHED_BLAME_BIN} ]] || fatal "Missing ${SCHED_BLAME_BIN}; run make build"
for object in sched_blame.o cgroup_css_events.o cgroup_css_sync.o; do
	[[ -r ${BPF_DIR}/${object} ]] || fatal "Missing ${BPF_DIR}/${object}; run make build"
done
prepare_sched_blame_workload

cat > "${HUATUO_BAMAI_TEST_TMPDIR}/sched-blame.conf" << EOF
[Log]
    Level = "debug"
[Pod.KubeletSync]
    Mode = "ClientCertificate"
    CredentialFile = "${KUBELET_CERT},${KUBELET_KEY}"
[AutoTracing.SchedBlame]
    TargetContainerScope = "normal"
    SliceDropPercent = 0
    ExternalAnomalyK = 1.0
    SliceBatchSize = 128
    PerfEventPerCPUBufferBytes = 524288
    PollIntervalMs = 100
    PerfEventWatermarkBytes = 8192
    PerfEventQueueRecords = 8192
EOF
"${SCHED_BLAME_BIN}" --config "${HUATUO_BAMAI_TEST_TMPDIR}/sched-blame.conf" \
	--bpf-path-dir "${BPF_DIR}" --output-file "${HUATUO_BAMAI_TEST_TMPDIR}/events.txt" \
	--highlight-container "${TARGET_POD}" --ratio-debug-file "${RATIO_FILE}" --log-debug \
	> "${TRACER_LOG}" 2>&1 &
tracer_pid=$!

tracer_started() {
	kill -0 "${tracer_pid}" 2> /dev/null || fatal "sched-blame exited during startup"
	grep -Fq 'transport=perf_event_array' "${TRACER_LOG}"
}
wait_until 60 1 tracer_started || fatal "sched-blame did not attach and start collection"

printf 'phase\tcontainer_id\tstart\tend\n' > "${PHASE_FILE}"
capture_phase() {
	local phase=$1 container_id=$2 start end
	start=$(date +%s.%N)
	log_info "sched-blame phase=${phase} cpu=${SELECTED_CPU} target=${container_id}"
	wait_until 30 1 python3 "${CHECKER}" ready "${RATIO_FILE}" "${container_id}" "${start}" \
		|| fatal "sched-blame did not collect valid runtime samples during ${phase}"
	kill -0 "${tracer_pid}" 2> /dev/null || fatal "sched-blame exited during ${phase}"
	end=$(date +%s.%N)
	printf '%s\t%s\t%s\t%s\n' "${phase}" "${container_id}" "${start}" "${end}" >> "${PHASE_FILE}"
}

capture_phase baseline "${target_container_id}"
touch "${WORK_DIR}/compete"
capture_phase competing "${target_container_id}"
kubectl --request-timeout=40s -n "${TEST_NAMESPACE}" delete pod "${COMPETITOR_POD}" \
	--wait=true --timeout=30s
capture_phase recovered "${target_container_id}"

kubectl --request-timeout=40s -n "${TEST_NAMESPACE}" delete pod "${TARGET_POD}" \
	--wait=true --timeout=30s
wait_until 70 1 grep -Fq \
	"removed target dense_id=0 container=${TARGET_POD} id=${target_container_id:0:13}" "${TRACER_LOG}" \
	|| fatal "sched-blame did not remove the deleted highlighted target"
# Immediate slot reuse accepts late records. Check identity and history reset,
# not exact charges in the first replacement interval.
start_workload "${TARGET_POD}" target
replacement_container_id=${workload_container_id}
[[ ${replacement_container_id} != "${target_container_id}" ]] \
	|| fatal "recreated pod retained the old container ID"
# Kubelet discovery can lag Pod readiness. Start sampling after assignment.
wait_until 70 1 grep -Fq \
	"assigned target dense_id=0 container=${TARGET_POD} id=${replacement_container_id:0:13}" "${TRACER_LOG}" \
	|| fatal "sched-blame did not assign the replacement container ${replacement_container_id:0:13}"
capture_phase replacement "${replacement_container_id}"

assert_process_shutdown_by_pid "${tracer_pid}" 15 || fatal "sched-blame did not shut down cleanly"
tracer_pid=""
assert_log_has_no_failure "${TRACER_LOG}" sched-blame
[[ -f ${HUATUO_BAMAI_TEST_TMPDIR}/events.txt ]] || fatal "command did not create its output file"
python3 "${CHECKER}" verify "${RATIO_FILE}" "${PHASE_FILE}" "${TRACER_LOG}" "${TARGET_POD}"
log_info "sched-blame live collection verified"

write_config_bamai_sched_blame_metrics() {
	write_config_enabled_modules sched_blame
	write_config_bamai_http
	write_config_bamai_auth
	write_config_bamai_kubelet 10250 "${KUBELET_CERT}" "${KUBELET_KEY}"
	cat << EOF

[AutoTracing.SchedBlame]
    HighlightContainer = "${TARGET_POD}"
    # A nonmatching QoS excludes every candidate except the highlight.
    TargetQos = ["integration-highlight-only"]
EOF
}

check_sched_blame_scrape() {
	local id=${1:-}
	huatuo_bamai_collect_metrics || return 1
	awk -v id="${id}" -v ns="${TEST_NAMESPACE}" '
		/^huatuo_bamai_sched_blame_container_(external|internal)_contention_percent\{/ {
			if (index($0, "container_id=\"" id "\"") == 0 ||
			    index($0, "container_namespace=\"" ns "\"") == 0 ||
			    $2 !~ /^[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?$/ || $2 + 0 > 100)
				bad = 1
			if ($1 ~ /^huatuo_bamai_sched_blame_container_external_/)
				external++
			else
				internal++
		}
		/^huatuo_bamai_scrape_collector_success\{/ && /[{,]collector="sched_blame"[,}]/ {
			status++
			if ($2 != (id != "" ? 1 : 0))
				bad = 1
		}
		END {
			expected = (id != "")
			exit (bad || status != 1 || external != expected || internal != expected)
		}
	' "${HUATUO_BAMAI_TEST_TMPDIR}/metrics.txt"
}

integration_huatuo_bamai_start write_config_bamai_sched_blame_metrics \
	--region integration --disable-storage
wait_until 30 1 check_sched_blame_scrape "${replacement_container_id}" \
	|| fatal "expected both SchedBlame gauges and a successful scrape; see metrics.txt"

kubectl --request-timeout=40s -n "${TEST_NAMESPACE}" delete pod "${TARGET_POD}" \
	--wait=true --timeout=30s
wait_until 70 1 grep -Fq \
	"removed target dense_id=0 container=${TARGET_POD} id=${replacement_container_id:0:13}" \
	"${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log" \
	|| fatal "daemon did not remove the deleted target"
wait_until 15 1 check_sched_blame_scrape \
	|| fatal "expected no SchedBlame gauges and no-data scrape status; see metrics.txt"
assert_huatuo_bamai_shutdown
log_info "sched-blame daemon metrics verified"
