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

# Verify invalid Dload settings fail at bamai startup.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

require_commands timeout

run_dload_config_case() (
	local setting=$1 expected=$2 status=0
	local dload_interval=1 dload_threshold=1 dload_cooldown=2
	local dload_disabled=false dload_issues='[]' dload_debug=false dload_profiling=false
	HUATUO_BAMAI_TEST_TMPDIR="${HUATUO_BAMAI_TEST_TMPDIR}/${setting}"
	mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}"
	case ${setting} in
	interval) dload_interval=-1 ;;
	threshold) dload_threshold=-1 ;;
	cooldown) dload_cooldown=-1 ;;
	esac
	local log_file="${HUATUO_BAMAI_TEST_TMPDIR}/expected-error.log"
	write_config_bamai_dload_autotracing > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
	timeout --kill-after=1 15 "${HUATUO_BAMAI_BIN}" --region dev --disable-kubelet --disable-storage \
		--config-dir "${HUATUO_BAMAI_TEST_TMPDIR}" --config bamai.conf \
		> "${log_file}" 2>&1 || status=$?
	[[ ${status} == 1 ]] || fatal "${setting}: expected invalid config exit 1, got ${status}; inspect ${log_file}"
	grep -Fq "${expected}" "${log_file}" \
		|| fatal "${setting}: missing expected configuration error; expected '${expected}'; inspect ${log_file}"
)

run_dload_config_case interval 'dload sampling interval must be positive'
run_dload_config_case threshold 'dload threshold must be non-negative'
run_dload_config_case cooldown 'dload tracing interval must be non-negative'
