#!/usr/bin/env bash
#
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
#

# Purpose: Stream the repository-owned guest test script into the running VM.
# Caller: os-distro-qemu-test-reusable.yml, as the qemu-2 step; qemu-local-test.sh locally.
# Environment:
# - VM_ENV_FILE: Required qemu-1 environment file containing VM connection state.
# - INTEGRATION_JOBS: Integration workers (1..8); defaults to 1.
# - TEST_IO_DISK: Guest scratch disk; defaults to the CI virtio disk.
# - APISERVER_TEST_NATIVE_IMAGE: Optional GCC image override for guest tests.
# - VM_PROXY_HOST: Optional host proxy address; requires VM_PROXY_PORT.
# - VM_PROXY_PORT: Optional host proxy port; requires VM_PROXY_HOST.
# Parameters:
# - Optional --prepare-only, --test-only, or --integration-e2e. The last option
#   runs the integration and E2E targets in an already prepared guest.
# Examples:
# - VM_ENV_FILE=/tmp/run/vm.env qemu-2-run-in-vm.sh

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd -P)
source "$ROOT_DIR/.github/workflows/scripts/vm-test/lib_logging.sh"
trap 'vm_phase_result qemu-2 "$?"' EXIT
(($# == 0)) || [[ $# == 1 && ($1 == --prepare-only || $1 == --test-only || $1 == --integration-e2e) ]] || {
	vm_log_error 'usage: qemu-2-run-in-vm.sh [--prepare-only|--test-only|--integration-e2e]'
	exit 2
}
: "${VM_ENV_FILE:?VM_ENV_FILE is required; run qemu-1-start-vm.sh first}"
[[ -f "$VM_ENV_FILE" && ! -L "$VM_ENV_FILE" ]] || {
	vm_log_error "qemu-2: vm.env is missing or unsafe: $VM_ENV_FILE"
	exit 1
}
# vm.env is emitted by the checksum-verified packaged runner.
source "$VM_ENV_FILE"

proxy_host=${VM_PROXY_HOST:-}
proxy_port=${VM_PROXY_PORT:-}
proxy_guest_port=11008
if [[ -n "$proxy_host" || -n "$proxy_port" ]]; then
	[[ -n "$proxy_host" && -n "$proxy_port" ]] || {
		vm_log_error 'qemu-2: VM_PROXY_HOST and VM_PROXY_PORT must be set together'
		exit 2
	}
	[[ "$proxy_host" =~ ^[A-Za-z0-9.-]+$ ]] || {
		vm_log_error "qemu-2: invalid VM_PROXY_HOST: $proxy_host"
		exit 2
	}
	[[ "$proxy_port" =~ ^[0-9]{1,5}$ ]] || {
		vm_log_error "qemu-2: invalid VM_PROXY_PORT: $proxy_port"
		exit 2
	}
	proxy_port=$((10#$proxy_port))
	((proxy_port >= 1 && proxy_port <= 65535)) || {
		vm_log_error "qemu-2: invalid VM_PROXY_PORT: $proxy_port"
		exit 2
	}
	if ! timeout 2 bash -c 'exec 3<>"/dev/tcp/$1/$2"' \
		_ "$proxy_host" "$proxy_port" 2> /dev/null; then
		vm_log_error "qemu-2: configured proxy is not reachable: ${proxy_host}:${proxy_port}"
		exit 1
	fi
fi
integration_jobs=${INTEGRATION_JOBS:-1}
[[ "${integration_jobs}" =~ ^[1-8]$ ]] || {
	vm_log_error 'INTEGRATION_JOBS must be between 1 and 8'
	exit 2
}

ssh_opts=(
	-i "$VM_SSH_KEY"
	-o BatchMode=yes
	-o ExitOnForwardFailure=yes
	-o StrictHostKeyChecking=no
	-o UserKnownHostsFile=/dev/null
)
if [[ -n "$proxy_port" ]]; then
	ssh_opts+=(-R "${proxy_guest_port}:${proxy_host}:${proxy_port}")
fi

# Keep guest setup and test commands in the same script for both callers.
vm_log "running guest tests on $VM_IP"
printf -v test_disk '%q' "${TEST_IO_DISK-/dev/disk/by-id/virtio-huatuo-ci-io}"
guest_env=("INTEGRATION_JOBS=${integration_jobs}" "TEST_IO_DISK=${test_disk}")
if [[ -n ${APISERVER_TEST_NATIVE_IMAGE:-} ]]; then
	printf -v native_image '%q' "${APISERVER_TEST_NATIVE_IMAGE}"
	guest_env+=("APISERVER_TEST_NATIVE_IMAGE=${native_image}")
fi
ssh "${ssh_opts[@]}" "root@$VM_IP" env "${guest_env[@]}" bash -s -- "$@" \
	< "$ROOT_DIR/.github/workflows/scripts/vm-test/run-guest-tests.sh"
