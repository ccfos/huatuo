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

# Exercise iluvatar_gpu collection against a fake IXML library, including
# blacklist selection, permission isolation, and session recovery.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

require_commands curl gcc grep

readonly FAKE_SRC="${ROOT_DIR}/integration/testdata/test_iluvatar_ixml.c"
readonly FAKE_LIB="${HUATUO_BAMAI_TEST_TMPDIR}/libixml.so"

cleanup() {
	huatuo_bamai_stop || return 1
}
trap 'iluvatar_exit_status=$?
if ! cleanup && [[ ${iluvatar_exit_status} == 0 || ${iluvatar_exit_status} == 77 ]]; then
	iluvatar_exit_status=1
fi
exit "${iluvatar_exit_status}"' EXIT

write_iluvatar_blacklist_config() {
	{
		printf 'EnabledModules = []\n'
		write_config_blacklist_except loadavg
		write_config_bamai_auth
	} > "${HUATUO_BAMAI_TEST_TMPDIR}/bamai.conf"
}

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

# BlackList selection, with EnabledModules empty, must keep iluvatar_gpu inactive.
write_iluvatar_blacklist_config
integration_huatuo_bamai_start : --region dev --disable-storage --disable-kubelet --log-debug
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-blacklist" \
	|| fatal "cannot fetch metrics with iluvatar_gpu blacklisted"
if grep -q 'huatuo_bamai_iluvatar_gpu_' "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-blacklist.txt"; then
	fatal "blacklisted iluvatar_gpu still exported metrics"
fi
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after blacklist scrape"

# Permission failures stay isolated: healthy GPU metrics remain, scrape fails.
export IXML_FAKE_POWER_PERM=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-perm" \
	|| fatal "cannot fetch metrics during permission failure"
perm_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-perm.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="1"' "${perm_src}" \
	|| fatal "healthy GPU power missing during permission failure; see ${perm_src}"
if grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${perm_src}"; then
	fatal "GPU 0 power should be absent during permission failure; see ${perm_src}"
fi
grep -q 'huatuo_bamai_iluvatar_gpu_info{.*uuid="GPU-fake-0"' "${perm_src}" \
	|| fatal "GPU 0 identity missing during permission failure; see ${perm_src}"
grep -q 'huatuo_bamai_scrape_collector_success{.*collector="iluvatar_gpu"} 0' "${perm_src}" \
	|| fatal "permission failure did not mark iluvatar_gpu scrape unsuccessful; see ${perm_src}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after permission scrape"
unset IXML_FAKE_POWER_PERM

# A transient uninitialized error should recover within the same scrape.
export IXML_FAKE_POWER_UNINIT_ONCE=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-recover" \
	|| fatal "cannot fetch metrics during session recovery"
recover_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-recover.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${recover_src}" \
	|| fatal "GPU 0 power missing after session recovery; see ${recover_src}"
grep -q 'huatuo_bamai_scrape_collector_success{.*collector="iluvatar_gpu"} 1' "${recover_src}" \
	|| fatal "session recovery did not restore iluvatar_gpu scrape success; see ${recover_src}"
