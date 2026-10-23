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

# Purpose: Prepare the guest environment and run the selected tests in /mnt/host.
# Caller: qemu-2-run-in-vm.sh streams this helper to the guest over SSH.
# Environment:
# - HOME: Used to add the user's Go binary directory to PATH.
# - PATH: Extended with system and user Go binary directories.
# Parameters:
# - Optional --prepare-only, --test-only, or --integration-e2e. The last option
#   runs the integration and E2E targets in an already prepared guest.
# Examples:
# - run-guest-tests.sh  # prepare the guest and run make test

set -euo pipefail

vm_log() {
	printf '[%s] %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$*"
}

vm_log_error() {
	vm_log "$*" >&2
}

print_sys_info() {
	uname -a
	[[ ! -f /etc/os-release ]] || cat /etc/os-release
	lscpu || true
	free -h
	df -h
	ip addr show || true
	docker version || true
	docker image ls --digests || true
	crictl version || true
	crictl images --digests || true
	kubectl get nodes -o wide || true
	kubectl get pods -A || true
}

# Some images (e.g. anolis8.10) neither run cloud-init nor auto-grow their
# root partition, so the extra space requested with --disk-size stays
# invisible to the guest. Grow the root partition and filesystem to fill the
# disk. Best effort: distros that already grew report NOCHANGE.
grow_root_filesystem() {
	local root_device filesystem parent partition output
	filesystem=$(findmnt -n -o FSTYPE /)
	case "$filesystem" in
	ext4 | xfs) ;;
	*)
		vm_log "rootfs grow skipped: unsupported filesystem $filesystem"
		return 0
		;;
	esac
	root_device=$(findmnt -n -o SOURCE /)
	# findmnt reports a btrfs root as "/dev/vda3[/root]"; never let that
	# suffix reach readlink -f, which treats the embedded "/" as a path
	# separator and fails (fatal under set -e).
	root_device=${root_device%%\[*}
	root_device=$(readlink -f "$root_device" 2> /dev/null || printf '%s' "$root_device")
	if [[ ! -f /sys/class/block/${root_device##*/}/partition ]]; then
		vm_log "rootfs grow skipped: $root_device is not a direct partition"
		return 0
	fi
	if ! command -v growpart > /dev/null 2>&1; then
		vm_log_error "rootfs grow skipped: growpart is not installed"
		return 0
	fi
	parent=$(lsblk -n -o PKNAME "$root_device")
	partition=$(< "/sys/class/block/${root_device##*/}/partition")
	[[ -n "$parent" && "$partition" =~ ^[0-9]+$ ]] || {
		vm_log_error "cannot identify root partition for $root_device"
		return 1
	}
	vm_log "growing root partition $root_device on /dev/$parent"
	if output=$(growpart "/dev/$parent" "$partition" 2>&1); then
		vm_log "$output"
	elif [[ "$output" == NOCHANGE:* ]]; then
		vm_log "$output"
	else
		vm_log_error "root partition expansion failed: $output"
		return 1
	fi
	case "$filesystem" in
	ext4) resize2fs "$root_device" ;;
	xfs) xfs_growfs / ;;
	esac
	lsblk -o NAME,SIZE,TYPE,FSTYPE,MOUNTPOINT "/dev/$parent"
	df -h /
}

configure_proxy() {
	local guest_hostname guest_ip proxy_port=11008
	if ! timeout 2 bash -c 'exec 3<>/dev/tcp/127.0.0.1/$1' _ "$proxy_port" 2> /dev/null; then
		return
	fi
	guest_hostname=$(hostname)
	guest_ip=$(ip -4 route get 1.1.1.1 | awk '{for (i = 1; i <= NF; i++) if ($i == "src") {print $(i + 1); exit}}')
	export http_proxy="http://127.0.0.1:${proxy_port}"
	export https_proxy="$http_proxy"
	export HTTP_PROXY="$http_proxy"
	export HTTPS_PROXY="$http_proxy"
	export all_proxy="socks5://127.0.0.1:${proxy_port}"
	export ALL_PROXY="$all_proxy"
	export no_proxy="127.0.0.1,localhost,${guest_ip},${guest_hostname},10.96.0.0/12,10.244.0.0/16,.svc,.cluster.local"
	export NO_PROXY="$no_proxy"
}

quiesce_apt_updates() {
	command -v apt-get > /dev/null 2>&1 || return 0
	local unit state deadline=$((SECONDS + 600))
	# Ubuntu/Debian background APT upgrades can reload/reexec systemd and
	# reset test cgroup settings.
	# Runtime masks cover this VM run without changing the reusable image.
	for unit in apt-daily.timer apt-daily-upgrade.timer apt-daily.service apt-daily-upgrade.service; do
		[[ $(systemctl show --property=LoadState --value "$unit") != not-found ]] || continue
		systemctl mask --runtime "$unit"
		if [[ "$unit" == *.timer ]]; then
			systemctl stop "$unit"
			continue
		fi
		# Let in-flight dpkg transactions finish instead of interrupting them.
		while true; do
			state=$(systemctl show --property=ActiveState --value "$unit")
			case "$state" in
			inactive | failed) break ;;
			esac
			if ((SECONDS >= deadline)); then
				vm_log_error "timed out waiting for $unit to finish; inspect journalctl -u $unit"
				return 1
			fi
			vm_log "waiting for $unit to finish (state=$state)"
			sleep 5
		done
	done
}

install_test_dependencies() {
	local os_id os_like package_manager package toml_repo='' toml_repo_package=''
	# BPF builds use repository headers; tests load prebuilt distribution modules.
	local -a deb_packages=(curl gdb fio mdadm xfsprogs build-essential libelf-dev kmod python3-toml stress-ng sysstat)
	local -a rpm_packages=(
		curl gdb fio mdadm xfsprogs gcc make elfutils-libelf-devel kmod kernel-headers stress-ng sysstat
	)
	local -a missing_packages=()
	local -a missing_toml_packages=()
	local -a package_options=()
	local -a toml_packages=()

	# Add temporary dependencies here until the VM image includes them.
	source /etc/os-release
	os_id=${ID,,}
	os_like=${ID_LIKE:-}
	os_like=${os_like,,}
	case " ${os_id} ${os_like} " in
	*ubuntu* | *debian*)
		for package in "${deb_packages[@]}"; do
			dpkg-query -W -f='${Status}' "$package" 2> /dev/null \
				| grep -q 'ok installed' || missing_packages+=("$package")
		done
		if ((${#missing_packages[@]})); then
			export DEBIAN_FRONTEND=noninteractive
			apt-get -o DPkg::Lock::Timeout=300 update
			apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends \
				"${missing_packages[@]}"
		fi
		;;
	*fedora* | *rhel* | *centos* | *rocky* | *openeuler* | *anolis* | *opencloudos*)
		# Some RPM guests lack python3-toml in their enabled base repositories.
		case "$os_id" in
		fedora) rpm_packages+=(python3-tomli-w) ;;
		anolis)
			rpm_packages+=(python3)
			toml_repo=EPAO
			toml_repo_package=anolis-epao-release
			toml_packages=(python3-tomli python3-tomli-w)
			;;
		rocky)
			if [[ ${VERSION_ID%%.*} == 8 ]]; then
				rpm_packages+=(python3)
				toml_repo=epel
				toml_repo_package=epel-release
				toml_packages=(python3-toml)
			else
				rpm_packages+=(python3-toml)
			fi
			;;
		openeuler)
			if [[ ${VERSION_ID%%.*} == 24 ]]; then
				rpm_packages+=(python3-tomli-w)
			else
				rpm_packages+=(python3-toml)
			fi
			;;
		*) rpm_packages+=(python3-toml) ;;
		esac
		for package in "${rpm_packages[@]}"; do
			rpm -q "$package" > /dev/null 2>&1 || missing_packages+=("$package")
		done
		# Keep optional TOML repositories out of build dependency resolution.
		if [[ "$os_id" == rocky ]]; then
			package_options+=(--disablerepo='epel*')
		fi
		if [[ "$os_id" == anolis && -f /etc/yum.repos.d/AnolisOS-EPAO.repo ]]; then
			package_options+=(--disablerepo=EPAO)
		fi
		if command -v dnf > /dev/null 2>&1; then
			package_manager=dnf
		elif command -v yum > /dev/null 2>&1; then
			package_manager=yum
		else
			vm_log_error "no RPM package manager found for $ID"
			return 1
		fi
		if ((${#missing_packages[@]})); then
			# Keep EPOL available for packaged stress-ng while avoiding slow
			# metadata unless a dependency needs the full repository set.
			if [[ "$os_id" == openeuler ]]; then
				package_options+=(
					--disablerepo=debuginfo --disablerepo=source
					--disablerepo=update-source --disablerepo=update
				)
				# openEuler 22.03 and x86_64 24.03 keep fio outside OS and EPOL.
				if [[ " ${missing_packages[*]} " == *" fio "* &&
					(${VERSION_ID%%.*} == 22 || (${VERSION_ID%%.*} == 24 && $(uname -m) == x86_64)) ]]; then
					package_options+=(--enablerepo=everything)
				else
					package_options+=(--disablerepo=everything)
				fi
			fi
			if ! "$package_manager" "${package_options[@]}" install -y "${missing_packages[@]}"; then
				((${#package_options[@]})) || return 1
				vm_log "install with restricted repositories failed; retrying with all repositories"
				"$package_manager" install -y "${missing_packages[@]}"
			fi
		fi
		if [[ -n $toml_repo_package ]] && ! rpm -q "$toml_repo_package" > /dev/null 2>&1; then
			if ! timeout 90 "$package_manager" "${package_options[@]}" --setopt=timeout=10 --setopt=retries=0 \
				install -y "$toml_repo_package"; then
				vm_log "$ID $toml_repo_package unavailable; checking installed modules"
			fi
		fi
		for package in "${toml_packages[@]}"; do
			rpm -q "$package" > /dev/null 2>&1 || missing_toml_packages+=("$package")
		done
		if ((${#missing_toml_packages[@]})); then
			# Keep optional TOML repositories out of build dependency resolution.
			if ! timeout 90 "$package_manager" --disablerepo='*' --enablerepo="$toml_repo" \
				--setopt=timeout=10 --setopt=retries=0 install -y "${missing_toml_packages[@]}"; then
				vm_log "$ID $toml_repo TOML packages unavailable; checking installed modules"
			fi
		fi
		if [[ -n $toml_repo ]] \
			&& { ! python3 -c 'import toml' > /dev/null 2>&1 \
				&& ! python3 -c 'import tomli_w' > /dev/null 2>&1 \
				|| ! python3 -c 'import importlib.util; __import__(next(name for name in ("tomllib", "tomli", "toml") if importlib.util.find_spec(name)))' > /dev/null 2>&1; }; then
			# Keep pip packages outside the system Python.
			"$package_manager" --disablerepo="$toml_repo" install -y python3-pip
			python3 -m pip install --disable-pip-version-check \
				--target /usr/local/lib/huatuo-test-python toml==0.10.2
		fi
		;;
	*)
		vm_log_error "unsupported guest package family: ID=$ID ID_LIKE=${ID_LIKE:-}"
		return 1
		;;
	esac
	if ! python3 -c 'import toml' > /dev/null 2>&1 \
		&& ! python3 -c 'import tomli_w' > /dev/null 2>&1; then
		vm_log_error "Python TOML writer unavailable after installation on $ID"
		return 1
	fi
	python3 -c 'import importlib.util; __import__(next(name for name in ("tomllib", "tomli", "toml") if importlib.util.find_spec(name)))' || {
		vm_log_error "Python TOML reader unavailable after installation on $ID"
		return 1
	}
}

install_temporary_go_tools() {
	local tool command_name package attempt installed version
	local -a tools=(
		'oapi-codegen|github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen'
	)
	for tool in "${tools[@]}"; do
		command_name=${tool%%|*}
		package=${tool#*|}
		if command -v "$command_name" > /dev/null 2>&1; then
			version=$("$command_name" -version | awk 'NF {value=$0} END {print value}')
			[[ "$version" != v2.7.2 ]] || continue
		fi
		installed=false
		for attempt in 1 2 3; do
			if (cd /mnt/host && timeout 300 env GOTOOLCHAIN=local \
				go build -mod=vendor -o "/usr/local/bin/$command_name" "$package"); then
				installed=true
				break
			fi
			sleep $((attempt * 2))
		done
		[[ "$installed" == true ]] || {
			vm_log_error "failed to install temporary Go tool: $package"
			return 1
		}
		version=$("$command_name" -version | awk 'NF {value=$0} END {print value}')
		[[ "$version" == v2.7.2 ]] || {
			vm_log_error "unexpected $command_name version after installation: $version"
			return 1
		}
	done
}

prefetch_test_images() {
	source integration/lib_storage.sh
	local image
	mkdir -p _output/storage-image-prefetch
	for image in "${STORAGE_ES7_IMAGE}" "${STORAGE_OPENSEARCH_IMAGE}"; do
		vm_log "preloading storage image: ${image}"
		timeout 5m docker pull "${image}" > "_output/storage-image-prefetch/${image##*/}.log" 2>&1 &
		image_prefetch_pids+=("$!")
	done

	if ! APISERVER_MATRIX_NATIVE_IMAGE_LOCK_FILE=$(mktemp /tmp/huatuo-matrix-image.XXXXXX); then
		vm_log_error 'cannot create the profiling image lock file; the matrix will pull its image'
		return 0
	fi
	export APISERVER_MATRIX_NATIVE_IMAGE_LOCK_FILE
	vm_log 'preloading native profiling image'
	timeout -k 5s 2m bash e2e/prepare_apiserver_matrix_native_image.sh _output/apiserver-matrix-image-pull.log \
		> _output/apiserver-matrix-image-prefetch.log 2>&1 &
	image_prefetch_pids+=("$!")
}

stop_test_image_prefetch() {
	local status=$? pid
	trap - EXIT
	for pid in "${image_prefetch_pids[@]}"; do
		# Only signal jobs still owned by this shell; completed PIDs may be reused.
		if jobs -pr | grep -qx "${pid}"; then kill "${pid}" 2> /dev/null || true; fi
		wait "${pid}" 2> /dev/null || vm_log "image prefetch did not finish successfully; see prefetch logs in _output"
	done
	if [[ -n ${APISERVER_MATRIX_NATIVE_IMAGE_LOCK_FILE:-} ]]; then
		rm -f -- "${APISERVER_MATRIX_NATIVE_IMAGE_LOCK_FILE}" || vm_log_error 'cannot remove the profiling image lock file'
	fi
	exit "${status}"
}

prepare_kubelet_serving_certificate() {
	local config=/var/lib/kubelet/config.yaml node csr
	[[ ! -s /var/lib/kubelet/pki/kubelet-server-current.pem ]] || return 0

	# kubeadm's default serving certificate is self-signed. Use the cluster CA
	# so the test can verify kubelet with the CA projected into the agent Pod.
	if grep -q '^serverTLSBootstrap:' "$config"; then
		sed -i 's/^serverTLSBootstrap:.*/serverTLSBootstrap: true/' "$config"
	else
		printf 'serverTLSBootstrap: true\n' >> "$config"
	fi
	systemctl restart kubelet

	node=$(hostname --short)
	csr=$(timeout 60s bash -o pipefail -c '
		until name=$(kubectl --request-timeout=5s get csr -o json | jq -er --arg user "system:node:$1" \
			"first(.items[] | select(.spec.signerName == \"kubernetes.io/kubelet-serving\"
				and .spec.username == \$user and (.status.conditions | length) == 0) | .metadata.name)"); do
			sleep 1
		done
		printf "%s\n" "$name"
	' _ "$node") || {
		vm_log_error "kubelet did not request a serving certificate for $node"
		return 1
	}
	kubectl --request-timeout=10s certificate approve "$csr"
	timeout 60s bash -c 'until [[ -s /var/lib/kubelet/pki/kubelet-server-current.pem ]]; do sleep 1; done' || {
		vm_log_error "kubelet did not install the serving certificate from CSR $csr"
		return 1
	}
}

run_guest_tests() {
	configure_proxy
	export PATH="/usr/local/go/bin:${HOME}/go/bin:${PATH}"
	# Preparation and testing use separate SSH sessions.
	export PYTHONPATH="/usr/local/lib/huatuo-test-python${PYTHONPATH:+:$PYTHONPATH}"
	export GOCACHE=/root/.cache/go-build
	quiesce_apt_updates
	if [[ ${1:-} != --test-only && ${1:-} != --integration-e2e ]]; then
		grow_root_filesystem
		print_sys_info
		install_test_dependencies
	fi
	# CI restores the Go cache after growing the filesystem, before any Go builds.
	if [[ ${1:-} == --prepare-only ]]; then exit 0; fi
	cd /mnt/host
	if [[ ! -f _output/portable-generated.commit ]]; then
		install_temporary_go_tools
	fi
	export JAVA_PROFILER_DOCKER_IMAGE=eclipse-temurin:17-jdk
	export JAVA_PROFILER_CONTAINERD_IMAGE=docker.io/library/eclipse-temurin:17-jdk
	export NATIVE_PROFILER_DOCKER_IMAGE=busybox:1.36.1
	export NATIVE_PROFILER_CONTAINERD_IMAGE=docker.io/library/busybox:1.36.1
	local ID VERSION_ID
	source /etc/os-release
	# One PR matrix guest covers ServiceAccount sync against the existing cluster.
	if [[ ${ID,,} == ubuntu && ${VERSION_ID} == 20.04 ]]; then
		prepare_kubelet_serving_certificate
		export HUATUO_KUBELET_SYNC_TEST_RBAC_MODE=Legacy
	fi
	# These pinned PR images must keep exercising the split-v1 memory CSS path.
	case "${ID,,}:${VERSION_ID}" in
	ubuntu:20.04 | openeuler:22.03*)
		export NATIVE_PROFILER_REQUIRE_SPLIT_CGROUP_V1=1
		;;
	esac

	pwd
	ls -alh .
	git config --global --add safe.directory /mnt/host

	# This is the single entry point for all guest test targets.
	vm_log '⬅️⬅️⬅️ Running tests...'

	# Hide image downloads behind compilation and unit tests.
	image_prefetch_pids=()
	APISERVER_MATRIX_NATIVE_IMAGE_LOCK_FILE=
	trap stop_test_image_prefetch EXIT
	prefetch_test_images
	# Pods use imagePullPolicy=Never; Docker's image store is not the CRI store.
	# Fail preparation rather than silently skipping the Python memory API case.
	export PYTHON_MEMORY_CONTAINER_IMAGE=docker.io/library/python:3.12-slim
	vm_log "preloading Python memory API image: ${PYTHON_MEMORY_CONTAINER_IMAGE}"
	timeout 5m crictl pull "${PYTHON_MEMORY_CONTAINER_IMAGE}"
	crictl inspecti "${PYTHON_MEMORY_CONTAINER_IMAGE}" > /dev/null
	make install-tools
	local -a make_args=(test)
	if [[ ${1:-} == --integration-e2e ]]; then
		# Give E2E its own result even when integration stops at its first failure.
		make_args=(-k -j1 integration e2e PORTABLE_WORKTREE_CHECK=0)
	fi
	if [[ -f _output/portable-generated.commit ]]; then
		make_args+=(PORTABLE_GENERATION=0)
	fi
	make "${make_args[@]}"

	vm_log '✅✅✅ Tests passed.'
}

# Also support sourcing the entry function in local regression fixtures.
if [[ ${BASH_SOURCE[0]:-$0} == "$0" ]]; then
	export TEST_IO_DISK=${TEST_IO_DISK-/dev/disk/by-id/virtio-huatuo-ci-io}
	[[ -b ${TEST_IO_DISK} ]] || {
		vm_log_error "test disk is missing: TEST_IO_DISK=${TEST_IO_DISK}"
		exit 1
	}
	run_guest_tests "$@"
fi
