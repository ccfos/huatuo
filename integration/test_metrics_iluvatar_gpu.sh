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
# blacklist selection, EnabledModules priority, permission isolation, and
# session recovery without reusing failed retry samples.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/config.sh"

require_commands curl gcc grep

readonly ILUVATAR_FAKE_SOURCE="${ROOT_DIR}/integration/testdata/test_iluvatar_ixml.c"
readonly ILUVATAR_FAKE_LIBRARY="${HUATUO_BAMAI_TEST_TMPDIR}/libixml.so"

cleanup() {
	huatuo_bamai_stop || return 1
}
trap 'iluvatar_exit_status=$?
if ! cleanup && [[ ${iluvatar_exit_status} == 0 || ${iluvatar_exit_status} == 77 ]]; then
	iluvatar_exit_status=1
fi
exit "${iluvatar_exit_status}"' EXIT

gcc -shared -fPIC -o "${ILUVATAR_FAKE_LIBRARY}" "${ILUVATAR_FAKE_SOURCE}" \
	|| fatal "cannot compile fake IXML library"

export HUATUO_ILUVATAR_IXML_LIB="${ILUVATAR_FAKE_LIBRARY}"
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
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu_blacklist \
	--region dev --disable-storage --disable-kubelet --log-debug
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-blacklist" \
	|| fatal "cannot fetch metrics with iluvatar_gpu blacklisted"
if grep -q 'huatuo_bamai_iluvatar_gpu_' "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-blacklist.txt"; then
	fatal "blacklisted iluvatar_gpu still exported metrics"
fi
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after blacklist scrape"

# A nonempty EnabledModules list ignores BlackList; omitting iluvatar_gpu keeps it inactive.
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu_other_modules
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-enabled-modules" \
	|| fatal "cannot fetch metrics with EnabledModules excluding iluvatar_gpu"
if grep -q 'huatuo_bamai_iluvatar_gpu_' "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-enabled-modules.txt"; then
	fatal "iluvatar_gpu exported metrics while omitted from EnabledModules"
fi
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after EnabledModules scrape"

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
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after recovery scrape"
unset IXML_FAKE_POWER_UNINIT_ONCE

# First-scrape power must not reappear when the retry returns permission.
export IXML_FAKE_TEMP_UNINIT_ONCE=1
export IXML_FAKE_POWER_PERM_AFTER_REINIT=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-perm" \
	|| fatal "cannot fetch metrics during retry permission failure"
retry_perm_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-perm.txt"
if grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${retry_perm_src}"; then
	fatal "retry permission failure reused first-scrape GPU 0 power; see ${retry_perm_src}"
fi
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="1"' "${retry_perm_src}" \
	|| fatal "healthy GPU power missing after retry permission failure; see ${retry_perm_src}"
grep -q 'huatuo_bamai_scrape_collector_success{.*collector="iluvatar_gpu"} 0' "${retry_perm_src}" \
	|| fatal "retry permission failure did not mark scrape unsuccessful; see ${retry_perm_src}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after retry permission scrape"
unset IXML_FAKE_TEMP_UNINIT_ONCE
unset IXML_FAKE_POWER_PERM_AFTER_REINIT

# First-scrape power must not reappear when the retry reports not supported.
export IXML_FAKE_TEMP_UNINIT_ONCE=1
export IXML_FAKE_POWER_NS_AFTER_REINIT=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-ns" \
	|| fatal "cannot fetch metrics during retry not-supported power"
retry_ns_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-ns.txt"
if grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${retry_ns_src}"; then
	fatal "retry not-supported power reused first-scrape GPU 0 power; see ${retry_ns_src}"
fi
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="1"' "${retry_ns_src}" \
	|| fatal "healthy GPU power missing after retry not-supported power; see ${retry_ns_src}"
grep -q 'huatuo_bamai_scrape_collector_success{.*collector="iluvatar_gpu"} 1' "${retry_ns_src}" \
	|| fatal "retry not-supported power should keep scrape successful; see ${retry_ns_src}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after retry not-supported scrape"
unset IXML_FAKE_TEMP_UNINIT_ONCE
unset IXML_FAKE_POWER_NS_AFTER_REINIT

# Retry enumeration is the current snapshot after GPU reorder.
export IXML_FAKE_TEMP_UNINIT_ONCE=1
export IXML_FAKE_SWAP_UUID_AFTER_REINIT=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-swap" \
	|| fatal "cannot fetch metrics during retry GPU reorder"
retry_swap_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-swap.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_info{.*gpu="0".*uuid="GPU-fake-1"' "${retry_swap_src}" \
	|| grep -q 'huatuo_bamai_iluvatar_gpu_info{.*uuid="GPU-fake-1".*gpu="0"' "${retry_swap_src}" \
	|| fatal "retry snapshot did not publish reordered GPU 0 identity; see ${retry_swap_src}"
if grep -q 'huatuo_bamai_iluvatar_gpu_info{.*gpu="0".*uuid="GPU-fake-0"' "${retry_swap_src}"; then
	fatal "first-scrape GPU 0 identity leaked into retry snapshot; see ${retry_swap_src}"
fi
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after retry reorder scrape"
unset IXML_FAKE_TEMP_UNINIT_ONCE
unset IXML_FAKE_SWAP_UUID_AFTER_REINIT

# Retry enumeration failure must not keep first-scrape GPU samples.
export IXML_FAKE_TEMP_UNINIT_ONCE=1
export IXML_FAKE_COUNT_PERM_AFTER_REINIT=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-count" \
	|| fatal "cannot fetch metrics during retry enumeration failure"
retry_count_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-retry-count.txt"
if grep -q 'huatuo_bamai_iluvatar_gpu_info{' "${retry_count_src}"; then
	fatal "retry enumeration failure kept first-scrape GPU identity; see ${retry_count_src}"
fi
if grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{' "${retry_count_src}"; then
	fatal "retry enumeration failure kept first-scrape GPU power; see ${retry_count_src}"
fi
grep -q 'huatuo_bamai_scrape_collector_success{.*collector="iluvatar_gpu"} 0' "${retry_count_src}" \
	|| fatal "retry enumeration failure did not mark scrape unsuccessful; see ${retry_count_src}"
