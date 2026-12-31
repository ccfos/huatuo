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

# Check real-container BlkIOTrace ownership and same-window histogram sums.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_io.sh"
io_test_isolate_run_directory

run_container_latency() {
	set -euo pipefail
	source "${ROOT_DIR}/integration/lib.sh"
	source "${ROOT_DIR}/integration/config.sh"
	source "${ROOT_DIR}/integration/lib_io.sh"
	source "${ROOT_DIR}/integration/lib_io_container.sh"
	source "${ROOT_DIR}/integration/lib_blk_iotrace.sh"
	CURL_TIMEOUT=(--connect-timeout 2 --max-time 3)
	WAIT_HUATUO_BAMAI_TIMEOUT=30
	container_latency_disk_lock=""

	cleanup_container_metrics() {
		local status=$? containers_gone=1
		trap - EXIT
		trap '' INT TERM
		set +e
		if ((status != 0 && status != 77 && status != 130 && status != 143)); then
			io_container_report_failure || log_error "could not collect all container IO failure context"
		fi
		huatuo_bamai_stop || status=1
		io_container_cleanup || {
			containers_gone=0
			status=1
		}
		if ((containers_gone)); then
			[[ -z ${container_latency_disk_lock} ]] || exec {container_latency_disk_lock}<&-
			if ! io_test_cleanup_disks; then
				log_error "cannot reclaim IO disks ${io_test_disks[*]}; verify scsi_debug owner ${io_test_scsi_owner}"
				status=1
			fi
		else
			log_error "retaining disk resources until IO Pods exit: ${CONTAINER_WORK}/resources.txt"
		fi
		exit "${status}"
	}
	trap cleanup_container_metrics EXIT
	trap 'log_error "container IO test interrupted by INT; entering cleanup"; exit 130' INT
	trap 'log_error "container IO test interrupted by TERM or timeout; entering cleanup"; exit 143' TERM

	io_container_prepare
	io_test_prepare_disks
	trap 'log_error "container IO test interrupted by INT; entering cleanup"; exit 130' INT
	trap 'log_error "container IO test interrupted by TERM or timeout; entering cleanup"; exit 143' TERM
	container_device="/dev/${io_test_disks[0]}"
	container_latency_disk=${container_device##*/}
	printf 'device=%s\nowned=%s\nscsi_debug_owner=%s\n' \
		"${container_device}" "${io_test_disk_exclusive}" "${io_test_scsi_owner}" >> "${CONTAINER_WORK}/resources.txt"
	write_config_bamai_blk_iotrace_container() {
		write_config_enabled_modules blk_iotrace
		write_config_bamai_auth
		write_config_storage_local "${HUATUO_BAMAI_TEST_TMPDIR}/events"
		write_config_bamai_kubelet 10250 "${KUBELET_CERT}" "${KUBELET_KEY}"
	}

	container_read() {
		local index=$1 before after
		read -ra before < "/sys/block/${container_latency_disk}/stat"
		timeout --kill-after=2 20 kubectl --request-timeout=10s -n "${POD_NAMESPACE}" \
			exec "${container_pods[index]}" -- /bin/dd if=/io-device of=/dev/null bs=4096 count=64 iflag=direct \
			> "${CONTAINER_WORK}/read-${index}.log" 2>&1 \
			|| fatal "direct read failed in container ${container_ids[index]}"
		read -ra after < "/sys/block/${container_latency_disk}/stat"
		assert_io_disk_activity read "${container_device}" "${before[0]}" "${after[0]}"
	}

	lock_container_disk() {
		if ((io_test_disk_exclusive)) && command -v flock > /dev/null 2>&1; then
			exec {container_latency_disk_lock}< "${container_device}"
			if ! flock --exclusive --timeout 5 "${container_latency_disk_lock}"; then
				exec {container_latency_disk_lock}<&-
				container_latency_disk_lock=""
				log_info "NOT_RUN L08 strict conservation: exclusive disk lock is unavailable"
			fi
		fi
	}

	scrape_container_blk_iotrace() {
		local output=$1
		container_latency_scrape_started=$(date +%s.%N)
		huatuo_bamai_metrics > "${output}" || fatal "container interval scrape failed: ${output}"
		container_latency_scrape_ended=$(date +%s.%N)
	}

	assert_container_metrics() {
		local active=$1 output=$2 strict=${3:-0} mode=${4:-active} status=0 container_status=0
		assert_blk_iotrace_metrics "${container_latency_disk}" read "${mode}" "${output}" \
			"${container_latency_scrape_started}" "${container_latency_scrape_ended}" \
			"${CONTAINER_WORK}/last-interval" || status=$?
		((status == 0 || status == 3)) || return "${status}"
		awk -v active="${active}" -v disk="${container_latency_disk}" -v pod_namespace="${POD_NAMESPACE}" \
			-v strict="${strict}" -v mode="${mode}" -v id0="${container_ids[0]}" -v id1="${container_ids[1]:-}" \
			-v label0="${container_labels[0]}" -v label1="${container_labels[1]:-}" '
		function label(row, key, parts) {
			if (split(row, parts, key "=\"") != 2) return ""
			sub(/".*/, "", parts[2]); return parts[2]
		}
		function fail(message) { print message > "/dev/stderr"; bad = 1 }
		BEGIN {
			n = split(active, owners, ","); for (i = 1; i <= n; i++) wanted[owners[i]] = 1
			n = split("q2g_seconds_bucket q2d_seconds_bucket d2c_seconds_bucket queued_io_size_bytes_bucket issued_io_size_bytes_bucket", names)
			for (i = 1; i <= n; i++) known[names[i]] = 1
			required["d2c_seconds_bucket"] = required["queued_io_size_bytes_bucket"] = required["issued_io_size_bytes_bucket"] = 1
		}
		/^huatuo_bamai_blk_iotrace_/ {
			if (label($1, "disk") != disk || label($1, "operation") != "read") next
			is_container = ($1 ~ /^huatuo_bamai_blk_iotrace_container_/)
			if (is_container && label($1, "container_namespace") != pod_namespace) next
			name = $1; sub(/^huatuo_bamai_blk_iotrace_(container_)?/, "", name); sub(/\{.*/, "", name)
			if (!(name in known)) next
			bound = label($1, "le")
			if (bound == "" || $2 !~ /^[0-9]+([.][0-9]+)?([eE][+-]?[0-9]+)?$/ || $2 + 0 != int($2 + 0)) fail("invalid bucket: " $0)
			key = name SUBSEP bound
			if (!is_container) {
				if (++host_seen[key] != 1) fail("duplicate host bucket: " $0)
				host[key] = $2 + 0
				if (bound == "+Inf" && $2 + 0 > 0) has_positive = 1
				next
			}
			id = label($1, "container_id")
			if (id == id0) owner = 0
			else if (id1 != "" && id == id1) owner = 1
			else { fail("unknown container ID: " $0); next }
			metadata_owner = (owner == 0 ? label0 : label1)
			if (label($1, "container_name") != "reader-" metadata_owner ||
				label($1, "container_hostname") != "huatuo-io-" metadata_owner ||
				label($1, "container_qos") != "besteffort" || label($1, "container_type") != "normal") fail("incorrect container labels: " $0)
			if (++seen[owner, key] != 1) fail("duplicate container bucket: " $0)
			if (!(owner in wanted) && $2 + 0 != 0) fail("inactive container received IO: " $0)
			if (bound == "+Inf" && $2 + 0 > 0) positive[owner, name] = has_positive = 1
			container_sum[key] += $2 + 0
		}
		END {
			for (owner in wanted) for (name in required) if (!positive[owner, name]) {
				if (mode == "warmup") missing = 1
				else fail("completed IO lacks " name " for active container: " owner)
			}
			if (strict) {
				for (key in host) if (!(key in container_sum) || host[key] != container_sum[key]) fail("host/container bucket sum differs: " key)
				for (key in container_sum) if (!(key in host)) fail("container bucket lacks host counterpart: " key)
			}
			exit (bad ? 1 : (has_positive && !missing ? 0 : 3))
		}
	' "${output}" || container_status=$?
		((container_status == 0 || container_status == 3)) || return "${container_status}"
		((status == 0 && container_status == 0)) || return 3
	}

	assert_container_window() {
		local active=$1 output=$2 index strict=0 expected_sectors before after status=0
		io_container_phase="blk_iotrace/${output##*/}"
		local -a readers=() stats_before=() stats_after=()
		read -ra stats_before < "/sys/block/${container_latency_disk}/stat"
		scrape_container_blk_iotrace "${output}.baseline"
		assert_blk_iotrace_metrics "${container_latency_disk}" read drain "${output}.baseline" \
			"${container_latency_scrape_started}" "${container_latency_scrape_ended}" \
			"${CONTAINER_WORK}/last-interval" || status=$?
		((status == 0 || status == 3)) || fatal "container interval boundary violates the public BlkIOTrace contract"
		IFS=, read -ra readers <<< "${active}"
		for index in "${readers[@]}"; do container_read "${index}"; done
		scrape_container_blk_iotrace "${output}"
		read -ra stats_after < "/sys/block/${container_latency_disk}/stat"
		expected_sectors=$((${#readers[@]} * 64 * 4096 / 512))
		before=${stats_before[2]}
		after=${stats_after[2]}
		printf 'before=%s\nafter=%s\nexpected_read_sectors=%s\n' \
			"${stats_before[*]}" "${stats_after[*]}" "${expected_sectors}" > "${output}.diskstats"
		# Completed raw direct reads have known bytes, not a known request count.
		# A locked owned disk and matching sector delta exclude unrelated reads.
		if ((io_test_disk_exclusive)) && [[ -n ${container_latency_disk_lock} ]] && ((after - before == expected_sectors)); then
			strict=1
		else
			log_info "NOT_RUN L08 strict conservation for ${output##*/}: disk ownership, lock or read-byte isolation was not established"
		fi
		status=0
		assert_container_metrics "${active}" "${output}" "${strict}" || status=$?
		((status == 0)) || fatal "container labels, mandatory distributions or same-window bucket conservation failed for ${active}"
		if ((strict)); then
			log_info "L08: same-window host/container bucket sums verified for ${output##*/}"
		fi
	}

	blk_iotrace_container_warmup_ready() {
		local prefix=$1 status=0
		blk_iotrace_container_warmup_attempt=$((blk_iotrace_container_warmup_attempt + 1))
		container_read 0
		scrape_container_blk_iotrace "${CONTAINER_WORK}/${prefix}-${blk_iotrace_container_warmup_attempt}.metrics"
		assert_container_metrics 0 "${CONTAINER_WORK}/${prefix}-${blk_iotrace_container_warmup_attempt}.metrics" 0 warmup || status=$?
		((status != 0)) || return 0
		((status == 3)) || fatal "container BlkIOTrace schema or ownership contract failed during warmup"
		return 1
	}

	assert_container_distribution_ready() {
		local prefix=$1 blk_iotrace_container_warmup_attempt=0
		io_container_phase="blk_iotrace/${prefix}"
		wait_until 30 0.2 blk_iotrace_container_warmup_ready "${prefix}" \
			|| fatal "completed container reads did not produce mandatory host/owner BlkIOTrace distributions; inspect ${CONTAINER_WORK}/${prefix}-*.metrics"
	}

	start_io_container 0
	io_test_start_bamai write_config_bamai_blk_iotrace_container --region dev --disable-storage --log-level debug
	assert_container_io_ready blk_iotrace/single 0
	lock_container_disk
	assert_container_distribution_ready single

	start_io_container 1
	assert_container_io_ready blk_iotrace/distinct 0 1
	for active in 0 1 0,1; do
		assert_container_window "${active}" "${CONTAINER_WORK}/active-${active}.metrics"
	done
	log_info "L08: ordinary single/dual container IO labels, nonempty distributions and owner isolation verified"

	[[ -z ${container_latency_disk_lock} ]] || exec {container_latency_disk_lock}<&-
	container_latency_disk_lock=""
	huatuo_bamai_stop
	io_container_set_labels shared
	io_test_start_bamai write_config_bamai_blk_iotrace_container --region dev --disable-storage --log-level debug
	assert_container_io_ready blk_iotrace/shared 0 1
	lock_container_disk
	assert_container_distribution_ready shared
	# Shared metadata must not merge distinct container IDs into one series.
	for active in 1 0,1; do
		assert_container_window "${active}" "${CONTAINER_WORK}/shared-active-${active}.metrics"
	done
	log_info "L08: shared container metadata preserves distinct histogram series by container ID"
	exit 0
}

case ${TEST_BLK_IOTRACE_SCOPE:-all} in
all) io_test_run_cases "$0" TEST_BLK_IOTRACE_SCOPE container ;;
container) run_container_latency ;;
*) fatal "TEST_BLK_IOTRACE_SCOPE must be all or container" ;;
esac
