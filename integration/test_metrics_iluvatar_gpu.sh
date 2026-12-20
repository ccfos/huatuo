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

# Exercise iluvatar_gpu collection against a fake IXML library and, when
# present, the live CoreX library.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

require_commands curl gcc grep

readonly FAKE_SRC="${ROOT_DIR}/core/metrics/iluvatar/ixml/testdata/fake_ixml.c"
readonly FAKE_LIB="${HUATUO_BAMAI_TEST_TMPDIR}/libixml.so"

cleanup() {
	huatuo_bamai_stop || return 1
}
trap 'iluvatar_exit_status=$?
if ! cleanup && [[ ${iluvatar_exit_status} == 0 || ${iluvatar_exit_status} == 77 ]]; then
	iluvatar_exit_status=1
fi
exit "${iluvatar_exit_status}"' EXIT

gcc -shared -fPIC -o "${FAKE_LIB}" "${FAKE_SRC}" \
	|| fatal "cannot compile fake IXML library"

export HUATUO_ILUVATAR_IXML_LIB="${FAKE_LIB}"
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu

fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-metrics" \
	|| fatal "cannot fetch iluvatar metrics"
assert_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-metrics"
metrics_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-metrics.txt"

grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${metrics_src}" \
	|| fatal "missing fake GPU 0 power metric; see ${metrics_src}"
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="1"' "${metrics_src}" \
	|| fatal "missing fake GPU 1 power metric; see ${metrics_src}"
grep -q 'huatuo_bamai_iluvatar_gpu_info{.*uuid="GPU-fake-0"' "${metrics_src}" \
	|| fatal "missing fake GPU 0 identity metric; see ${metrics_src}"
grep -q 'huatuo_bamai_scrape_collector_success{.*collector="iluvatar_gpu"} 1' "${metrics_src}" \
	|| fatal "iluvatar_gpu collector did not report success; see ${metrics_src}"

huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after fake library scrape"

# Enabling a different module must keep iluvatar_gpu inactive.
write_config_enabled_modules loadavg > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
write_config_bamai_auth >> "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
integration_huatuo_bamai_start : --region dev --disable-storage --disable-kubelet --log-debug
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-blacklist" \
	|| fatal "cannot fetch metrics with iluvatar_gpu disabled"
if grep -q 'huatuo_bamai_iluvatar_gpu_' "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-blacklist.txt"; then
	fatal "disabled iluvatar_gpu still exported metrics"
fi
