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

# Verify container discovery profiles a Python process whose running image was
# unlinked and replaced at the same path.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"

readonly PYTHON_TOOL_BIN="${ROOT_DIR}/_output/bin/profiler"
readonly PYTHON_FIXTURE="${ROOT_DIR}/integration/testdata/test_profiler_python_cpu.py"
readonly PYTHON_CONTAINER_IMAGE="${PYTHON_PROFILER_CONTAINER_IMAGE:-python:3.11-slim}"
readonly PYTHON_PROFILER_DURATION=10

require_commands timeout
readonly PYTHON_PYSPY_BIN="${PROFILER_TOOL_DIR}/py-spy"
[[ -f "${PYTHON_PYSPY_BIN}" && -x "${PYTHON_PYSPY_BIN}" ]] || fatal "missing or non-executable py-spy: ${PYTHON_PYSPY_BIN}"
command -v docker > /dev/null || skip "docker is not installed"

python_work_dir=$(mktemp -d "${HUATUO_BAMAI_TEST_TMPDIR}/profiler-python-container-unlinked.XXXXXX")
readonly PYTHON_RUNTIME_DIR="${python_work_dir}/container"
python_docker_container_id=""

cleanup() {
	local status=$?
	if [[ -n "${python_docker_container_id}" ]]; then
		if [[ ${status} -ne 0 && ${status} -ne 77 ]]; then
			docker logs "${python_docker_container_id}" > "${PYTHON_RUNTIME_DIR}/container.log" 2>&1 || true
		fi
		docker rm -f "${python_docker_container_id}" > /dev/null 2>&1 || true
	fi
	if [[ ${status} -eq 0 || ${status} -eq 77 ]]; then
		rm -rf -- "${python_work_dir}"
	else
		log_error "integration test failed; artifacts preserved at ${python_work_dir}"
	fi
	return "${status}"
}

trap cleanup EXIT

assert_profiler_folded_contains() {
	local folded=$1
	local method=$2
	grep -q "${method}" "${folded}" || {
		printf '%s\n' "stack ${method} not found in ${folded}" >&2
		return 1
	}
}

docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"
if ! docker image inspect "${PYTHON_CONTAINER_IMAGE}" > /dev/null 2>&1; then
	log_info "pulling container image: ${PYTHON_CONTAINER_IMAGE}"
	timeout 5m docker pull "${PYTHON_CONTAINER_IMAGE}" > "${python_work_dir}/pull.log" 2>&1 \
		|| skip "container image is unavailable: ${PYTHON_CONTAINER_IMAGE}"
fi

mkdir -p "${PYTHON_RUNTIME_DIR}"

# Exec Python as PID 1 so the host can observe both transitions through procfs.
python_docker_container_id=$(docker run --detach \
	--volume "${PYTHON_FIXTURE}:/src/test_profiler_python_cpu.py:ro" \
	--volume "${PYTHON_RUNTIME_DIR}:/work" \
	"${PYTHON_CONTAINER_IMAGE}" \
	sh -c '
		set -eu
		python_bin=$(python3 -c "import sys; print(sys.executable)")
		python_home=$(python3 -c "import sys; print(sys.base_prefix)")
		cp "$python_bin" /work/python
		chmod +x /work/python
		export PYTHONHOME="$python_home"
		exec /work/python /src/test_profiler_python_cpu.py independent
	')

container_executable_is() {
	local expected=$1 actual
	if [[ $(docker inspect --format '{{.State.Running}}' "${python_docker_container_id}" 2> /dev/null || true) != true ]]; then
		fatal "container exited while waiting for ${expected} (see ${PYTHON_RUNTIME_DIR}/container.log)"
	fi
	actual=$(docker exec "${python_docker_container_id}" readlink /proc/1/exe) || return 1
	[[ ${actual} == "${expected}" ]]
}

wait_until 30 1 container_executable_is /work/python || fatal "timed out waiting for Python exec"
docker exec "${python_docker_container_id}" rm /work/python
wait_until 30 1 container_executable_is '/work/python (deleted)' || fatal "timed out waiting for executable unlink"
docker exec "${python_docker_container_id}" sh -ec 'cp "$(command -v python3)" /work/python && chmod +x /work/python'

log_info "profiling Python container after an in-place replacement id=${python_docker_container_id}"
if ! "${PYTHON_TOOL_BIN}" \
	--type cpu \
	--language python \
	--container-id "${python_docker_container_id}" \
	--binary-match-path /work/python \
	--tool-path "${PROFILER_TOOL_DIR}" \
	--duration "${PYTHON_PROFILER_DURATION}" \
	--aggr-interval "${PYTHON_PROFILER_DURATION}" \
	--freq 99 \
	--output-format collapsed \
	--output-path "${PYTHON_RUNTIME_DIR}/container.folded" \
	> "${PYTHON_RUNTIME_DIR}/profiler.out" 2> "${PYTHON_RUNTIME_DIR}/profiler.err"; then
	docker logs "${python_docker_container_id}" > "${PYTHON_RUNTIME_DIR}/container.log" 2>&1 || true
	fatal "container profiler failed for a replaced Python executable (see ${PYTHON_RUNTIME_DIR})"
fi

assert_profiler_output_file "${PYTHON_RUNTIME_DIR}/container.folded" || fatal "Python profile verification failed"
assert_profiler_folded_contains "${PYTHON_RUNTIME_DIR}/container.folded" independent_hot_method || fatal "Python profile verification failed"
log_info "Python container with a replaced executable is discovered and profiled"

docker rm -f "${python_docker_container_id}" > /dev/null 2>&1 \
	|| fatal "failed to remove container ${python_docker_container_id}"
python_docker_container_id=""
