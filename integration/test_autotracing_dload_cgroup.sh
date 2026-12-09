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

# Verify Dload's inactive sampler on non-Legacy cgroups.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_cpu_metrics.sh"

[[ ${HUATUO_TEST_CGROUP_MODE} != legacy ]] || skip "requires a non-Legacy cgroup hierarchy"
readonly DLOAD_INTERVAL=1

write_config_bamai_dload_cgroup() {
	local dload_interval=${DLOAD_INTERVAL} dload_threshold=1 dload_cooldown=2
	local dload_disabled=false dload_issues='[]' dload_debug=false dload_profiling=false
	write_config_bamai_dload_autotracing
}

dload_unsupported_logged() {
	grep -Fq 'skipping dload tracing because cgroup v2 lacks load statistics' \
		"${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"
}

assert_dload_unsupported() {
	[[ ! -s ${HUATUO_BAMAI_TEST_TMPDIR}/events/dload ]] && assert_cpu_tracing_status dload 1
}

cpu_metrics_prepare
integration_huatuo_bamai_start write_config_bamai_dload_cgroup --region e2e --disable-kubelet
wait_until 10 0.5 dload_unsupported_logged \
	|| fatal "${HUATUO_TEST_CGROUP_MODE}: missing dload unsupported-mode log"
cpu_metrics_observe "$((DLOAD_INTERVAL * 2))" 0.5 assert_dload_unsupported \
	|| fatal "${HUATUO_TEST_CGROUP_MODE}: unsupported mode saved events or changed lifecycle status"
assert_huatuo_bamai_shutdown_with_signal TERM
[[ ! -s ${HUATUO_BAMAI_TEST_TMPDIR}/events/dload ]] || fatal "unsupported Dload mode saved events during shutdown"
assert_huatuo_bamai_log_clean || fatal "bamai logged an error in unsupported Dload mode"
