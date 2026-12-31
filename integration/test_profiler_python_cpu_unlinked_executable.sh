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

# Verify Python discovery and sampling when the executable path ends in the
# kernel's deleted marker, including a literal suffix and an in-place upgrade.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"

readonly PYTHON_TOOL_BIN="${ROOT_DIR}/_output/bin/profiler"
readonly PYTHON_FIXTURE="${ROOT_DIR}/integration/testdata/test_profiler_python_cpu.py"
readonly PYTHON_PROFILER_DURATION=10

require_commands python3 timeout
readonly PYTHON_PYSPY_BIN="${PROFILER_TOOL_DIR}/py-spy"
[[ -f "${PYTHON_PYSPY_BIN}" && -x "${PYTHON_PYSPY_BIN}" ]] || fatal "missing or non-executable py-spy: ${PYTHON_PYSPY_BIN}"

python_work_dir=$(mktemp -d "${HUATUO_BAMAI_TEST_TMPDIR}/profiler-python-unlinked.XXXXXX")
readonly PYTHON_BIN="$(python3 -c 'import sys; print(sys.executable)')"
readonly PYTHON_HOME="$(python3 -c 'import sys; print(sys.base_prefix)')"
python_probe_pid=""
python_literal_pid=""
python_replaced_pid=""
python_linked_pid=""

cleanup() {
	local status=$?
	[[ -n "${python_probe_pid}" ]] && stop_by_pid "${python_probe_pid}" 5 || true
	[[ -n "${python_literal_pid}" ]] && stop_by_pid "${python_literal_pid}" 5 || true
	[[ -n "${python_replaced_pid}" ]] && stop_by_pid "${python_replaced_pid}" 5 || true
	[[ -n "${python_linked_pid}" ]] && stop_by_pid "${python_linked_pid}" 5 || true
	if [[ ${status} -eq 0 || ${status} -eq 77 ]]; then
		rm -rf -- "${python_work_dir}"
	else
		log_error "integration test failed; artifacts preserved at ${python_work_dir}"
	fi
	return "${status}"
}

trap cleanup EXIT

py_spy_supports_target() {
	timeout --kill-after=1 5 "${PYTHON_PYSPY_BIN}" dump --pid "$1" \
		> "${python_work_dir}/py-spy-probe.out" 2> "${python_work_dir}/py-spy-probe.err"
}

profile_explicit_pid() {
	local pid=$1
	local binary_path=$2
	local output=$3

	if ! "${PYTHON_TOOL_BIN}" \
		--type cpu \
		--language python \
		--pid "${pid}" \
		--binary-match-path "${binary_path}" \
		--tool-path "${PROFILER_TOOL_DIR}" \
		--duration "${PYTHON_PROFILER_DURATION}" \
		--aggr-interval "${PYTHON_PROFILER_DURATION}" \
		--freq 99 \
		--output-format collapsed \
		--output-path "${output}" \
		> "${output}.out" 2> "${output}.err"; then
		fatal "profiler failed for an unlinked Python executable (see ${output}.err)"
	fi
	assert_profiler_output_file "${output}" || fatal "Python profile verification failed"
	assert_profiler_stack_contains "${output}" "${pid}" independent_hot_method || fatal "Python profile verification failed"
}

# Probe a normal interpreter independently of the filename cases below.
"${PYTHON_BIN}" "${PYTHON_FIXTURE}" independent > "${python_work_dir}/probe.out" 2> "${python_work_dir}/probe.err" &
python_probe_pid=$!
python_probe_start=$(process_start_time "${python_probe_pid}") || fatal "Python probe exited at startup"
wait_until 10 1 test -s "${python_work_dir}/probe.out" || fatal "Python probe did not start"
if py_spy_supports_target "${python_probe_pid}"; then
	stop_by_pid "${python_probe_pid}" 5
	python_probe_pid=""
else
	python_probe_status=$?
	assert_process_alive "${python_probe_pid}" "${python_probe_start}" "Python probe" || fatal "Python probe exited"
	python_probe_error="${python_work_dir}/py-spy-probe.err"
	if grep -qE 'Permission denied|Operation not permitted' "${python_probe_error}"; then
		fatal "py-spy could not attach to the probe (see ${python_probe_error})"
	fi
	# Use the same unsupported-interpreter diagnostics as the exception tests.
	if [[ ${python_probe_status} -eq 1 ]] && grep -qE \
		'^Error: (Unsupported version of Python: [0-9].*|Failed to find python version from target process)$' \
		"${python_probe_error}"; then
		skip "py-spy does not support $(python3 --version 2>&1)"
	fi
	fatal "py-spy probe exited ${python_probe_status} (see ${python_probe_error})"
fi

# A literal filename may end in the same text as the kernel marker. The path
# must remain unchanged when it identifies the running inode.
readonly PYTHON_LITERAL="${python_work_dir}/python (deleted)"
cp "${PYTHON_BIN}" "${PYTHON_LITERAL}"
chmod +x "${PYTHON_LITERAL}"
PYTHONHOME="${PYTHON_HOME}" "${PYTHON_LITERAL}" "${PYTHON_FIXTURE}" independent \
	> "${python_work_dir}/literal.out" 2> "${python_work_dir}/literal.err" &
python_literal_pid=$!
wait_until 10 1 test -s "${python_work_dir}/literal.out" || fatal "literal-suffix Python did not start"
kill -0 "${python_literal_pid}" || fatal "literal-suffix Python exited immediately"
log_info "profiling Python with a literal deleted suffix pid=${python_literal_pid}"
profile_explicit_pid "${python_literal_pid}" "${PYTHON_LITERAL}" "${python_work_dir}/literal.folded"
log_info "Python with a literal deleted suffix is still discovered and profiled"

# An in-place upgrade unlinks the running image while the original path is
# replaced. The kernel marker must not prevent the original path from matching.
readonly PYTHON_REPLACED="${python_work_dir}/python-replaced"
cp "${PYTHON_BIN}" "${PYTHON_REPLACED}"
chmod +x "${PYTHON_REPLACED}"
PYTHONHOME="${PYTHON_HOME}" "${PYTHON_REPLACED}" "${PYTHON_FIXTURE}" independent \
	> "${python_work_dir}/replaced.out" 2> "${python_work_dir}/replaced.err" &
python_replaced_pid=$!
wait_until 10 1 test -s "${python_work_dir}/replaced.out" || fatal "replaced Python did not start"
kill -0 "${python_replaced_pid}" || fatal "replaced Python exited immediately"

rm -f "${PYTHON_REPLACED}"
wait_until 5 1 bash -c '[[ "$(readlink "/proc/$1/exe")" == *" (deleted)" ]]' bash "${python_replaced_pid}" \
	|| fatal "/proc/${python_replaced_pid}/exe is not marked deleted"
cp "${PYTHON_BIN}" "${PYTHON_REPLACED}"
chmod +x "${PYTHON_REPLACED}"

log_info "profiling Python after an in-place executable replacement pid=${python_replaced_pid}"
profile_explicit_pid "${python_replaced_pid}" "${PYTHON_REPLACED}" "${python_work_dir}/replaced.folded"
log_info "Python with a replaced executable is still discovered and profiled"

# A hard link ending in the marker keeps the running image reachable after the
# original name is unlinked. procfs then reports text that is both a kernel
# marker and a live file name, and the live path is the one that matches.
readonly PYTHON_LINKED="${python_work_dir}/python-linked"
readonly PYTHON_LINKED_MARKED="${PYTHON_LINKED} (deleted)"
cp "${PYTHON_BIN}" "${PYTHON_LINKED}"
chmod +x "${PYTHON_LINKED}"
PYTHONHOME="${PYTHON_HOME}" "${PYTHON_LINKED}" "${PYTHON_FIXTURE}" independent \
	> "${python_work_dir}/linked.out" 2> "${python_work_dir}/linked.err" &
python_linked_pid=$!
wait_until 10 1 test -s "${python_work_dir}/linked.out" || fatal "hard-linked Python did not start"
kill -0 "${python_linked_pid}" || fatal "hard-linked Python exited immediately"

ln "${PYTHON_LINKED}" "${PYTHON_LINKED_MARKED}"
rm -f "${PYTHON_LINKED}"
[[ -e "${PYTHON_LINKED_MARKED}" ]] || fatal "hard link to the running image is missing"
wait_until 5 1 bash -c '[[ "$(readlink "/proc/$1/exe")" == *" (deleted)" ]]' bash "${python_linked_pid}" \
	|| fatal "/proc/${python_linked_pid}/exe is not marked deleted"

log_info "profiling Python whose running image is reachable only through the marked path pid=${python_linked_pid}"
profile_explicit_pid "${python_linked_pid}" "${PYTHON_LINKED_MARKED}" "${python_work_dir}/linked.folded"
log_info "Python behind a same-inode marked hard link is discovered and profiled"
