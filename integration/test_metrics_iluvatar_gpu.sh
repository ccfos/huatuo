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
readonly ILUVATAR_LOG="${HUATUO_BAMAI_TEST_TMPDIR}/huatuo.log"

cleanup() {
	huatuo_bamai_stop || return 1
}
trap 'iluvatar_exit_status=$?
if ! cleanup && [[ ${iluvatar_exit_status} == 0 || ${iluvatar_exit_status} == 77 ]]; then
	iluvatar_exit_status=1
fi
exit "${iluvatar_exit_status}"' EXIT

iluvatar_compile_fake_library() {
	local output=$1
	shift
	gcc -shared -fPIC -o "${output}" "${ILUVATAR_FAKE_SOURCE}" "$@" \
		|| fatal "cannot compile fake IXML library ${output}"
}

iluvatar_assert_bamai_alive() {
	local pid
	pid=$(cat "${HUATUO_BAMAI_TEST_TMPDIR}/huatuo-bamai.pid")
	kill -0 "${pid}" || fatal "huatuo-bamai pid=${pid} exited; see ${ILUVATAR_LOG}"
}

iluvatar_compile_fake_library "${ILUVATAR_FAKE_LIBRARY}"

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

# Serial permission must keep UUID identity for the affected GPU.
export IXML_FAKE_SERIAL_PERM=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-serial" \
	|| fatal "cannot fetch metrics during serial permission failure"
serial_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-serial.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_info{.*uuid="GPU-fake-0"' "${serial_src}" \
	|| fatal "GPU 0 UUID missing after serial permission failure; see ${serial_src}"
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${serial_src}" \
	|| fatal "GPU 0 power missing after serial permission failure; see ${serial_src}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after serial permission scrape"
unset IXML_FAKE_SERIAL_PERM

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

# Wrapped permission plus uninitialized errors must still recover the session.
export IXML_FAKE_SERIAL_PERM=1
export IXML_FAKE_POWER_UNINIT_ONCE=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-wrapped" \
	|| fatal "cannot fetch metrics during mixed permission and session errors"
wrapped_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-wrapped.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${wrapped_src}" \
	|| fatal "GPU 0 power missing after recovering mixed errors; see ${wrapped_src}"
grep -q 'huatuo_bamai_iluvatar_gpu_info{.*uuid="GPU-fake-0"' "${wrapped_src}" \
	|| fatal "GPU 0 UUID missing after recovering mixed errors; see ${wrapped_src}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after mixed error scrape"
unset IXML_FAKE_SERIAL_PERM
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
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after retry enumeration scrape"
unset IXML_FAKE_TEMP_UNINIT_ONCE
unset IXML_FAKE_COUNT_PERM_AFTER_REINIT

# Init failure must disable the collector without crashing the process.
export IXML_FAKE_INIT_FAIL=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
iluvatar_assert_bamai_alive
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-init-fail" \
	|| fatal "cannot fetch metrics after IXML init failure"
if grep -q 'huatuo_bamai_iluvatar_gpu_' "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-init-fail.txt"; then
	fatal "init failure still exported iluvatar GPU metrics"
fi
grep -q 'iluvatar: GPU collector disabled' "${ILUVATAR_LOG}" \
	|| fatal "init failure did not log collector disable reason; see ${ILUVATAR_LOG}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after init failure scrape"
unset IXML_FAKE_INIT_FAIL

# Failed re-init after a recoverable error must keep the process alive.
export IXML_FAKE_TEMP_UNINIT_ONCE=1
export IXML_FAKE_REINIT_FAIL=1
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
iluvatar_assert_bamai_alive
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-reinit-fail" \
	|| fatal "cannot fetch metrics after failed IXML re-init"
iluvatar_assert_bamai_alive
grep -q 'huatuo_bamai_scrape_collector_success{.*collector="iluvatar_gpu"} 0' \
	"${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-reinit-fail.txt" \
	|| fatal "failed re-init did not mark scrape unsuccessful"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after failed re-init scrape"
unset IXML_FAKE_TEMP_UNINIT_ONCE
unset IXML_FAKE_REINIT_FAIL

# Missing optional telemetry symbols must not disable healthy metrics.
iluvatar_compile_fake_library "${HUATUO_BAMAI_TEST_TMPDIR}/libixml-nofan.so" -DIXML_FAKE_OMIT_FAN
export HUATUO_ILUVATAR_IXML_LIB="${HUATUO_BAMAI_TEST_TMPDIR}/libixml-nofan.so"
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-nofan" \
	|| fatal "cannot fetch metrics with missing fan symbol"
nofan_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-nofan.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"' "${nofan_src}" \
	|| fatal "power metric missing when fan symbol is absent; see ${nofan_src}"
if grep -q 'huatuo_bamai_iluvatar_gpu_fan_speed_percent{' "${nofan_src}"; then
	fatal "fan metric exported when the symbol is absent; see ${nofan_src}"
fi
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after missing fan scrape"

# NVML-compatible aliases must initialize and report the same watt value.
iluvatar_compile_fake_library "${HUATUO_BAMAI_TEST_TMPDIR}/libixml-nvml.so" -DIXML_FAKE_NVML_ONLY
export HUATUO_ILUVATAR_IXML_LIB="${HUATUO_BAMAI_TEST_TMPDIR}/libixml-nvml.so"
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-nvml" \
	|| fatal "cannot fetch metrics from NVML-compatible fake library"
nvml_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-nvml.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_board_power_watts{.*gpu="0"} 40' "${nvml_src}" \
	|| fatal "NVML-compatible power metric is not 40 watts; see ${nvml_src}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after NVML alias scrape"

# Legacy PCI symbols must publish the legacy bus ID.
iluvatar_compile_fake_library "${HUATUO_BAMAI_TEST_TMPDIR}/libixml-legacy-pci.so" \
	-DIXML_FAKE_NVML_ONLY -DIXML_FAKE_PCI_LEGACY
export HUATUO_ILUVATAR_IXML_LIB="${HUATUO_BAMAI_TEST_TMPDIR}/libixml-legacy-pci.so"
integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-legacy-pci" \
	|| fatal "cannot fetch metrics from legacy PCI fake library"
legacy_src="${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-legacy-pci.txt"
grep -q 'huatuo_bamai_iluvatar_gpu_info{.*bdf="0000:01:00.0"' "${legacy_src}" \
	|| fatal "legacy PCI bus ID missing; see ${legacy_src}"
huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after legacy PCI scrape"

# Loader falls back to default CoreX paths, so isolate missing-library cases
# to hosts that do not already provide libixml.so.
if [[ ! -e /usr/local/corex/lib64/libixml.so && ! -e /usr/local/corex/lib/libixml.so ]]; then
	printf 'int ixmlShutdown(void) { return 0; }\n' > "${HUATUO_BAMAI_TEST_TMPDIR}/missing.c"
	gcc -shared -fPIC -o "${HUATUO_BAMAI_TEST_TMPDIR}/libixml-missing-sym.so" \
		"${HUATUO_BAMAI_TEST_TMPDIR}/missing.c" \
		|| fatal "cannot compile symbol-incomplete IXML library"
	export HUATUO_ILUVATAR_IXML_LIB="${HUATUO_BAMAI_TEST_TMPDIR}/libixml-missing-sym.so"
	integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
	iluvatar_assert_bamai_alive
	fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-missing-sym" \
		|| fatal "cannot fetch metrics with a symbol-incomplete library"
	if grep -q 'huatuo_bamai_iluvatar_gpu_' "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-missing-sym.txt"; then
		fatal "symbol-incomplete library still exported iluvatar GPU metrics"
	fi
	huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after missing symbol scrape"

	export HUATUO_ILUVATAR_IXML_LIB="${HUATUO_BAMAI_TEST_TMPDIR}/missing-libixml.so"
	integration_huatuo_bamai_start write_config_bamai_iluvatar_gpu
	iluvatar_assert_bamai_alive
	fetch_metrics_response "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-missing-lib" \
		|| fatal "cannot fetch metrics with a missing IXML library"
	if grep -q 'huatuo_bamai_iluvatar_gpu_' "${HUATUO_BAMAI_TEST_TMPDIR}/iluvatar-missing-lib.txt"; then
		fatal "missing IXML library still exported iluvatar GPU metrics"
	fi
	huatuo_bamai_stop || fatal "cannot stop huatuo-bamai after missing library scrape"
fi
