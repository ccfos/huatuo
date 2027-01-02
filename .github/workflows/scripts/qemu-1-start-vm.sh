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

# Purpose: Extract a verified VM package, start the VM, and sync the source tree.
# Caller: os-distro-qemu-test-reusable.yml, as the qemu-1 step; qemu-local-test.sh locally.
# Environment:
# - VM_IMAGE_REF: Image reference; defaults from DISTRO and ARCH.
# - VM_IMAGE_PULL_POLICY: Image pull policy, always (default) or never.
# - VM_TEST_ENV_JSON: Matrix test inputs. Standalone VMs resolve defaults by distro.
# - TEST_INTEGRATION_WORKERS, TEST_IO_DISK: Optional local overrides at startup.
# - VM_PACKAGE_CACHE_DIR: Optional package cache on the same filesystem as RUNNER_TEMP.
# - RUNNER_TEMP: Preferred parent directory for per-run storage.
# - TMPDIR: Storage fallback when RUNNER_TEMP is unset; defaults to /tmp.
# - VM_CONTEXT_FILE: File that receives state for subsequent caller steps.
# - GITHUB_ENV: Workflow state output fallback when VM_CONTEXT_FILE is unset.
# Exit statuses:
# - 0: VM started and sources synced.
# - QEMU_EXIT_IMAGE_PULL_RATE_LIMITED: Pull quota exhausted; VM tests unverified.
# - Other nonzero statuses: Failure; reserved-code collisions normalize to 1.
# Parameters:
# - ARCH: Optional architecture; defaults to amd64.
# - DISTRO: Optional distribution; defaults to ubuntu24.04.
# - NAME: Optional VM name.
# - MAC: Optional VM MAC address.
# - IP: Optional VM IP address.
# Examples:
# - qemu-1-start-vm.sh  # start the default Ubuntu amd64 VM
# - qemu-1-start-vm.sh arm64 ubuntu24.04 huatuo-vm 4A:6F:6C:69:6E:20  # set VM identity

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd -P)
source "$ROOT_DIR/.github/workflows/scripts/vm-test/lib_logging.sh"
source "$ROOT_DIR/.github/workflows/scripts/vm-test/lib_exit_codes.sh"
qemu_start_exit() {
	local status=$?
	trap - EXIT
	# A runner or source-sync failure must not impersonate a pull quota result.
	if ((status == QEMU_EXIT_IMAGE_PULL_RATE_LIMITED)); then status=1; fi
	vm_phase_result qemu-1 "$status"
	exit "$status"
}
trap qemu_start_exit EXIT
ARCH=${1:-amd64}
VM_DISTRO=${2:-ubuntu24.04}
VM_NAME=${3:-}
VM_MAC=${4:-}
VM_IP=${5:-}
VM_IMAGE_REF=${VM_IMAGE_REF:-huatuo/os-distro-test:${VM_DISTRO}.${ARCH}}
VM_IMAGE_PULL_POLICY=${VM_IMAGE_PULL_POLICY:-always}

qemu_test_dir="$ROOT_DIR/.github/workflows/scripts/vm-test"
if [[ ! -v VM_TEST_ENV_JSON ]]; then
	VM_TEST_ENV_JSON=$("$qemu_test_dir/matrix.sh" single "$VM_DISTRO")
fi
VM_TEST_ENV_JSON=$(jq -cse -L "$qemu_test_dir" '
	include "test_env";
	vm_test_env | apply_local_overrides
' <<< "$VM_TEST_ENV_JSON")
qemu_test_settings=$(jq -r '
	"workers=\(.TEST_INTEGRATION_WORKERS) kubelet_rbac=\(.TEST_KUBELET_SYNC_RBAC_MODE) " +
	"split_cgroup_v1=\(.TEST_PROFILER_NATIVE_REQUIRE_SPLIT_CGROUP_V1)"
' <<< "$VM_TEST_ENV_JSON")
vm_log "$VM_DISTRO/$ARCH: $qemu_test_settings"

run_root=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/huatuo-vm-${VM_DISTRO}-${ARCH}.XXXXXXXX")
SSH_KEY="$run_root/id_ed25519_vm"
package_dir="$run_root/package"
state_dir="$run_root/state"
env_file="$run_root/vm.env"
runner="$package_dir/bin/vm-runner"
context_output=${VM_CONTEXT_FILE:-${GITHUB_ENV:-}}
printf '%s\n' "$package_dir" > "$run_root/package.owner"

write_context() {
	[[ -n "$context_output" ]] || return
	printf 'VM_STATE_DIR=%s\nVM_RUNNER=%s\nVM_PACKAGE_DIR=%s\nVM_ENV_FILE=%s\n' \
		"$state_dir" "$runner" "$package_dir" "$env_file" >> "$context_output"
}
write_context

package_command=(
	"$qemu_test_dir/qemu-prepare-vm-package.sh"
	--image "$VM_IMAGE_REF" --package-dir "$package_dir"
	--distro "$VM_DISTRO" --arch "$ARCH"
)
package_cache_dir=${VM_PACKAGE_CACHE_DIR:-}
# Both paths are on the runner filesystem. Keep one copy of the archive.
if [[ -n "$package_cache_dir" && ! -L "$package_cache_dir" && -f "$package_cache_dir/release.json" ]] \
	&& cp -al -- "$package_cache_dir" "$package_dir" && "${package_command[@]}" --verify-only; then
	vm_log "using cached package for $VM_IMAGE_REF"
else
	if [[ -e "$package_dir" ]]; then
		vm_log "cached package is incomplete or invalid; pulling $VM_IMAGE_REF"
		rm -rf -- "$package_dir"
	fi
	"${package_command[@]}" --pull "$VM_IMAGE_PULL_POLICY" || {
		package_status=$?
		if ((package_status == QEMU_EXIT_IMAGE_PULL_RATE_LIMITED)); then
			trap - EXIT
			vm_log "SKIP: qemu-1 image pull rate limited; ${VM_DISTRO}/${ARCH} is unverified"
		fi
		exit "$package_status"
	}
	if [[ -n "$package_cache_dir" && ! -f "$package_cache_dir/release.json" ]]; then
		mkdir -p -- "$package_cache_dir"
		cp -al -- "$package_dir/." "$package_cache_dir/"
	fi
fi

start_args=(
	start
	--package "$package_dir"
	--state-dir "$state_dir"
	--env-output "$env_file"
	--ssh-key "$SSH_KEY"
	--vcpus 4
	--memory 8192
	--disk-size 40G
	--init-kubernetes
)
[[ -z "$VM_NAME" ]] || start_args+=(--name "$VM_NAME")
[[ -z "$VM_MAC" ]] || start_args+=(--mac "$VM_MAC")
[[ -z "$VM_IP" ]] || start_args+=(--ip "$VM_IP")
# The package checksum verification above makes this runner the trusted VM lifecycle boundary.
"$runner" "${start_args[@]}"

printf 'VM_PACKAGE_DIR=%q\nVM_ENV_FILE=%q\nVM_DISTRO=%q\nVM_ARCH=%q\n' \
	"$package_dir" "$env_file" "$VM_DISTRO" "$ARCH" >> "$env_file"
# Both SSH sessions must use the configuration selected before this VM started.
printf 'VM_TEST_ENV_JSON=%q\n' "$VM_TEST_ENV_JSON" >> "$env_file"
# shellcheck disable=SC1090
source "$env_file"
disk_list=$(sudo virsh --connect "${LIBVIRT_URI:-qemu:///system}" domblklist "$VM_NAME" --details)
disk_targets=$(awk 'NR > 2 {print $3}' <<< "$disk_list")
test_disk_target=""
for candidate in vd{a..z}; do
	if ! grep -Fxq "$candidate" <<< "$disk_targets"; then
		test_disk_target=$candidate
		break
	fi
done
[[ -n "$test_disk_target" ]] || {
	vm_log_error "no free virtio disk target (vda-vdz) in $VM_NAME"
	exit 1
}
disk_source=$(awk '$1 == "file" && $2 == "disk" {print $4; exit}' <<< "$disk_list")
[[ -n "$disk_source" ]] || {
	vm_log_error "no file-backed VM disk provides a test disk storage directory: $VM_NAME"
	exit 1
}
disk_parent=$(sudo realpath -e -- "$(dirname "$disk_source")")
test_disk_dir="$disk_parent/${run_root##*/}.io"
VM_IO_DISK_FILE="$test_disk_dir/disk.qcow2"
if sudo test -e "$test_disk_dir" || sudo test -L "$test_disk_dir"; then
	vm_log_error "refusing to overwrite an existing test disk directory: $test_disk_dir"
	exit 1
fi
# Reuse the running VM's accessible storage without exposing its private run files.
printf '%s\n%s\n%s\n%s\n' "$VM_IO_DISK_FILE" "$(realpath -- "$run_root")" \
	"$(stat -c '%d:%i' -- "$run_root")" "$(sudo stat -c '%d:%i' -- "$disk_parent")" > "$run_root/test-disk.owner"
printf 'VM_IO_DISK_FILE=%q\n' "$VM_IO_DISK_FILE" >> "$env_file"
sudo mkdir -m 0711 -- "$test_disk_dir"
sudo stat -c '%d:%i' -- "$test_disk_dir" >> "$run_root/test-disk.owner"
sudo qemu-img create -f qcow2 "$VM_IO_DISK_FILE" 1G
sudo stat -c '%d:%i' -- "$VM_IO_DISK_FILE" >> "$run_root/test-disk.owner"
vm_log "attaching test disk to $VM_NAME as $test_disk_target"
sudo virsh --connect "${LIBVIRT_URI:-qemu:///system}" attach-disk "$VM_NAME" "$VM_IO_DISK_FILE" "$test_disk_target" \
	--targetbus virtio --driver qemu --subdriver qcow2 --serial huatuo-ci-io --live

if [[ -n "$context_output" ]]; then
	printf 'VM_IP=%s\nVM_NAME=%s\nVM_MAC=%s\nVM_SSH_KEY=%s\n' \
		"$VM_IP" "$VM_NAME" "$VM_MAC" "$VM_SSH_KEY" >> "$context_output"
fi
"$qemu_test_dir/qemu-sync-source.sh" "$env_file"
vm_log "VM environment: $env_file"
