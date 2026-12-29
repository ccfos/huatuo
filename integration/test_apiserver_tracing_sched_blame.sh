#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0
# Verify a scheduler anomaly is readable as soon as the API Job completes.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_sched_blame_workload.sh"
source "${ROOT_DIR}/integration/lib_apiserver_tracing.sh"

sched_blame_container_ready() {
	local id=$1
	curl -fsS "${CURL_TIMEOUT[@]}" -H "Authorization: Bearer ${TRACING_NODE_TOKEN}" \
		"${HUATUO_BAMAI_ADDR}/v1/containers/${id}" -o "${TRACING_RESPONSE}" \
		&& jq -e --arg id "${id}" '.data.id == $id' "${TRACING_RESPONSE}" > /dev/null
}

tracing_disable_kubelet=false
start_tracing_stack sched-blame
(
	cleanup_workload() {
		local status=$?
		if [[ ${namespace_created} == true ]]; then
			kubectl --request-timeout=30s delete namespace "${TEST_NAMESPACE}" --wait=false || status=1
		fi
		exit "${status}"
	}
	trap cleanup_workload EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	prepare_sched_blame_workload
	wait_until 90 1 sched_blame_container_ready "${target_container_id}" \
		|| fatal "huatuo-bamai did not discover container ${target_container_id}"
	touch "${WORK_DIR}/compete"
	mkdir -p "${TRACING_TOOLS_DIR%/bin}/conf"
	write_config_bamai_kubelet 10250 "${KUBELET_CERT}" "${KUBELET_KEY}" > "${TRACING_TOOLS_DIR%/bin}/conf/huatuo-bamai.conf"
	cat >> "${TRACING_TOOLS_DIR%/bin}/conf/huatuo-bamai.conf" << CONFIG
[AutoTracing.SchedBlame]
HighlightContainer = "${TARGET_POD}"
TargetQos = ["integration-highlight-only"]
SliceDropPercent = 0
ExternalAnomalyK = 0.1
CONFIG
	# The detector needs at least 60 one-second samples with a positive historical p99.
	tracing_create sched-blame '["--duration","165"]' 210
	wait_until 215 1 tracing_status_is "${tracing_job_id}" completed || fatal "sched-blame did not complete: $(< "${TRACING_STATUS}")"
	tracing_request GET "/v1/tracing/${tracing_job_id}/raw" 200
	jq -e --arg id "${tracing_job_id}" --arg container "${target_container_id}" 'any(.data.items[];
		.tracer_task_id==$id and .tracer_name=="sched-blame-external" and .container_id==$container
		and .tracer_data.target_container_id==$container[:13] and .tracer_data.external_contention_ns>0)' \
		"${TRACING_RESPONSE}" > /dev/null || fatal "missing confirmed scheduler anomaly for ${target_container_id}: $(< "${TRACING_RESPONSE}")"
)
