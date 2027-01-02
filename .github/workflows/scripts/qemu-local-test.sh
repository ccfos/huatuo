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

# Purpose: Run the QEMU VM test lifecycle locally from one command.
# Caller: Local developers only; GitHub Actions does not invoke this script.
# Environment:
# - VM_IMAGE_REF: Image reference override for the positional single-VM mode.
# - VM_IMAGE_PULL_POLICY: Image pull policy passed to qemu-1.
# - VM_PROXY_HOST: Optional host proxy address passed to qemu-2.
# - VM_PROXY_PORT: Optional host proxy port passed to qemu-2.
# - RUNNER_TEMP: Preferred parent directory for local context and run storage.
# - TMPDIR: Storage fallback when RUNNER_TEMP is unset; defaults to /tmp.
# Parameters: [ARCH] [DISTRO] or --os DISTROS [--jobs N].
# Examples:
# - .github/workflows/scripts/qemu-local-test.sh  # run the default local VM test
# - .github/workflows/scripts/qemu-local-test.sh amd64 ubuntu24.04
# - .github/workflows/scripts/qemu-local-test.sh --os all --jobs 3

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd -P)
source "$ROOT_DIR/.github/workflows/scripts/vm-test/lib_logging.sh"

usage() {
	cat << 'USAGE'
Usage:
  qemu-local-test.sh [ARCH [DISTRO]]
  qemu-local-test.sh --os DISTROS [--jobs N]
  qemu-local-test.sh --jobs N
  qemu-local-test.sh -h | --help

Single VM:
  ARCH and DISTRO default to amd64 and ubuntu24.04. Runs make test in the VM.

Matrix:
  --os DISTROS  Comma-separated CI distro names, or all for the full CI matrix.
  --jobs N      Maximum simultaneous VMs (default: 2). On its own, selects all.
  Matrix mode runs integration and E2E, even if the integration suite fails.
  VM failures leave other jobs running. The summary reports failed phases and
  log paths. The command exits nonzero if any VM fails or cleanup fails.

Requirements:
  A KVM/libvirt host with Docker, jq and passwordless sudo. Matrix mode also
  needs the code generation tools listed in the QEMU CI workflow.

Environment:
  RUNNER_TEMP, TMPDIR           Parent of the matrix log directory (default: /tmp).
  VM_IMAGE_PULL_POLICY=never    Use VM images already present in local Docker.
  VM_IMAGE_PULL_TIMEOUT         Timeout per image pull (default: 25m in matrix mode).
  VM_IMAGE_REF                  Override the image in single-VM mode.
  VM_PROXY_HOST, VM_PROXY_PORT  Forward a host proxy to the guest. Set both.
  TEST_INTEGRATION_WORKERS      Workers per VM (1-8, default: 1 single, 3 matrix).
  TEST_IO_DISK                  Guest path to the dedicated scratch block device.

Examples:
  qemu-local-test.sh amd64 ubuntu24.04
  qemu-local-test.sh --os ubuntu20.04,rocky8 --jobs 2
  qemu-local-test.sh --os all --jobs 3
USAGE
}

qemu_local_cleanup_vm() (
	local context_file=$1
	[[ -s "$context_file" ]] || return 0
	set -a
	source "$context_file" || return
	set +a
	.github/workflows/scripts/qemu-3-cleanup.sh
)

qemu_local_single_vm() {
	if (($# > 2)); then
		usage >&2
		return 2
	fi
	local arch=${1:-amd64} distro=${2:-ubuntu24.04}
	qemu_local_context=$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/huatuo-vm-context.XXXXXXXX")
	trap 'code=$?; qemu_local_cleanup_vm "$qemu_local_context" || true; rm -- "$qemu_local_context"; exit "$code"' EXIT
	vm_log "starting local VM test for ${distro}/${arch}"
	.github/workflows/scripts/qemu-0-host-init.sh "$arch"
	VM_CONTEXT_FILE="$qemu_local_context" .github/workflows/scripts/qemu-1-start-vm.sh "$arch" "$distro"
	set -a
	source "$qemu_local_context"
	set +a
	.github/workflows/scripts/qemu-2-run-in-vm.sh
}

qemu_local_matrix_vm() (
	set -euo pipefail
	local row distro arch image prepare_minutes test_minutes test_env
	row=$(jq -er '[.os, .arch, .vm_image_ref, .vm_prepare_timeout_minutes,
		.vm_test_timeout_minutes, (.test_env | tojson)] | join("\t")' <<< "$1")
	IFS=$'\t' read -r distro arch image prepare_minutes test_minutes test_env <<< "$row"
	local log_dir="$QEMU_LOCAL_LOG_DIR/$distro" phase=start
	local context_file="$log_dir/context"
	mkdir "$log_dir"
	cleanup() {
		local code=$? cleanup_code=0
		qemu_local_cleanup_vm "$context_file" > "$log_dir/cleanup.log" 2>&1 || cleanup_code=$?
		if ((cleanup_code == 0)) && [[ -e "$context_file" ]]; then rm -- "$context_file"; fi
		printf '%s\t%s\t%s\n' "$phase" "$code" "$cleanup_code" > "$log_dir/result"
		if ((code != 0 || cleanup_code != 0)); then exit 1; fi
	}
	trap cleanup EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	printf '[%s] Starting %s (pull=%s prepare=%sm test=%sm)\n' \
		"$distro" "$image" "$VM_IMAGE_PULL_TIMEOUT" "$prepare_minutes" "$test_minutes"
	VM_CONTEXT_FILE="$context_file" VM_IMAGE_REF="$image" VM_TEST_ENV_JSON="$test_env" \
		.github/workflows/scripts/qemu-1-start-vm.sh "$arch" "$distro" > "$log_dir/$phase.log" 2>&1
	set -a
	source "$context_file"
	set +a
	phase=sync
	timeout --foreground -k 15s 10m .github/workflows/scripts/vm-test/qemu-sync-generated.sh \
		"$QEMU_LOCAL_LOG_DIR/portable-generated.tar" > "$log_dir/$phase.log" 2>&1
	phase=prepare
	timeout --foreground -k 15s "${prepare_minutes}m" .github/workflows/scripts/qemu-2-run-in-vm.sh --prepare-only > "$log_dir/$phase.log" 2>&1
	phase=test
	timeout --foreground -k 15s "${test_minutes}m" .github/workflows/scripts/qemu-2-run-in-vm.sh --integration-e2e > "$log_dir/$phase.log" 2>&1
)

qemu_local_stop_matrix() {
	local status=$1
	trap - INT TERM
	kill -TERM -- "-$qemu_local_matrix_pid" 2> /dev/null || true
	wait "$qemu_local_matrix_pid" || true
	exit "$status"
}

qemu_local_matrix() {
	local selection=all jobs=2 matrix arch distro log_dir phase status cleanup_status matrix_status=0
	while (($#)); do
		case $1 in
		--os | --jobs)
			if (($# < 2)) || [[ $2 == -* ]]; then
				vm_log_error "missing value for $1"
				return 2
			fi
			if [[ $1 == --os ]]; then selection=$2; else jobs=$2; fi
			shift 2
			;;
		-h | --help)
			usage
			return 0
			;;
		*)
			vm_log_error "unknown argument: $1"
			usage >&2
			return 2
			;;
		esac
	done
	if [[ ! $jobs =~ ^[1-9][0-9]*$ ]]; then
		vm_log_error 'jobs must be a positive integer'
		return 2
	fi
	command -v jq > /dev/null || {
		vm_log_error 'jq is required to select CI images'
		return 1
	}
	matrix=$(.github/workflows/scripts/vm-test/matrix.sh workflow_dispatch "$selection")
	QEMU_LOCAL_LOG_DIR=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/huatuo-qemu-matrix.XXXXXXXX")
	printf 'VM logs are in %s\n' "$QEMU_LOCAL_LOG_DIR"
	while IFS= read -r arch; do
		log_dir="$QEMU_LOCAL_LOG_DIR/host-$arch.log"
		.github/workflows/scripts/qemu-0-host-init.sh "$arch" > "$log_dir" 2>&1 || {
			cat "$log_dir" >&2
			return 1
		}
	done < <(jq -r '[.include[].arch] | unique[]' <<< "$matrix")
	log_dir="$QEMU_LOCAL_LOG_DIR/generated.log"
	PORTABLE_WORKTREE_CHECK=0 .github/workflows/scripts/vm-test/qemu-package-generated.sh \
		"$QEMU_LOCAL_LOG_DIR/portable-generated.tar" > "$log_dir" 2>&1 || {
		tail -n 30 "$log_dir" >&2
		return 1
	}

	VM_IMAGE_PULL_TIMEOUT=${VM_IMAGE_PULL_TIMEOUT:-25m}
	export QEMU_LOCAL_LOG_DIR VM_IMAGE_PULL_TIMEOUT
	export -f qemu_local_matrix_vm qemu_local_cleanup_vm
	jq -cj '.include[] | ., "\u0000"' <<< "$matrix" > "$QEMU_LOCAL_LOG_DIR/jobs"
	setsid --wait xargs -0 -r -n1 -P "$jobs" bash -c 'qemu_local_matrix_vm "$@"' qemu-local-vm < "$QEMU_LOCAL_LOG_DIR/jobs" &
	qemu_local_matrix_pid=$!
	trap 'qemu_local_stop_matrix 130' INT
	trap 'qemu_local_stop_matrix 143' TERM
	wait "$qemu_local_matrix_pid" || matrix_status=1
	trap - INT TERM
	while IFS= read -r distro; do
		log_dir="$QEMU_LOCAL_LOG_DIR/$distro"
		if [[ ! -f "$log_dir/result" ]]; then
			vm_log_error "[$distro] no result was recorded ($log_dir)"
			matrix_status=1
			continue
		fi
		IFS=$'\t' read -r phase status cleanup_status < "$log_dir/result"
		if ((status == 0 && cleanup_status == 0)); then
			printf '[%s] PASS (%s/test.log)\n' "$distro" "$log_dir"
			continue
		fi
		if ((status != 0)); then
			vm_log_error "[$distro] $phase failed with status $status ($log_dir/$phase.log)"
			if [[ $phase == test ]]; then
				grep -E '\[(INTEGRATION|E2E)\] FAIL:|^make: \*\*\*' "$log_dir/$phase.log" >&2 || true
			fi
			tail -n 30 "$log_dir/$phase.log" >&2
		fi
		if ((cleanup_status != 0)); then
			vm_log_error "[$distro] cleanup failed with status $cleanup_status ($log_dir/cleanup.log)"
			tail -n 30 "$log_dir/cleanup.log" >&2
		fi
	done < <(jq -r '.include[].os' <<< "$matrix")
	return "$matrix_status"
}

cd "$ROOT_DIR"
if [[ ${1:-} == -* ]]; then
	qemu_local_matrix "$@"
else
	qemu_local_single_vm "$@"
fi
