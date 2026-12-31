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

# Check the published Counter values and their growth after completed real-disk IO.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_io.sh"
io_test_isolate_run_directory
source "${ROOT_DIR}/integration/config.sh"

write_config_bamai_blk_iostat() {
	write_config_enabled_modules blk_iostat
	write_config_bamai_auth
}

run_fixture_metrics() {
	local root="${HUATUO_BAMAI_TEST_TMPDIR}/iostat-fixtures"
	local metrics="${HUATUO_BAMAI_TEST_TMPDIR}/iostat-metrics.txt"

	assert_iostat_counters() {
		local expected_reads=$1 expected_weighted_seconds=$2
		huatuo_bamai_metrics > "${metrics}"
		awk -v reads="${expected_reads}" -v weighted="${expected_weighted_seconds}" '
		BEGIN {
			expected["read_requests_total"] = reads
			expected["write_requests_total"] = 200
			expected["read_bytes_total"] = 512000
			expected["written_bytes_total"] = 1024000
			expected["read_time_seconds_total"] = 0.125
			expected["write_time_seconds_total"] = 0.25
			expected["weighted_io_time_seconds_total"] = weighted
		}
		$1 == "#" && $2 == "TYPE" && $3 ~ /^huatuo_bamai_blk_iostat_/ {
			name = $3
			sub(/^huatuo_bamai_blk_iostat_/, "", name)
			if (!(name in expected) || $4 != "counter") bad = 1
			types[name]++
		}
		$1 ~ /^huatuo_bamai_blk_iostat_/ && $1 ~ /[{,]disk="sda"/ {
			name = $1
			sub(/^huatuo_bamai_blk_iostat_/, "", name)
			sub(/\{.*/, "", name)
			if (!(name in expected) || $2 != expected[name] ||
				$1 !~ /[{,]hostname="huatuo-dev"/ || $1 !~ /[{,]region="dev"/) {
				print "unexpected metric: " $0 > "/dev/stderr"
				bad = 1
			}
			series[name]++
		}
		END {
			for (name in expected)
				if (types[name] != 1 || series[name] != 1) bad = 1
			exit bad
		}
		' "${metrics}" || fatal "blk_iostat counter contract mismatch; inspect ${metrics}"
	}

	cp -a "${HUATUO_BAMAI_TEST_FIXTURES}" "${root}"
	printf '%s\n' '8 0 sda 100 0 1000 125 200 0 2000 250 90 100 5125' > "${root}/proc/diskstats"
	io_test_start_bamai write_config_bamai_blk_iostat \
		--region dev --procfs-prefix "${root}" --disable-storage --disable-kubelet
	assert_iostat_counters 100 5.125
	assert_iostat_counters 100 5.125
	printf '%s\n' '8 0 sda 103 0 1000 125 200 0 2000 250 0 120 11250' > "${root}/proc/diskstats"
	assert_iostat_counters 103 11.25
	huatuo_bamai_stop
	log_info "blk_iostat exports cumulative counters across scrapes"
}

run_disk_metrics() {
	set -euo pipefail
	source "${ROOT_DIR}/integration/lib.sh"
	source "${ROOT_DIR}/integration/lib_io.sh"
	CURL_TIMEOUT=(--connect-timeout 2 --max-time 3)
	WAIT_HUATUO_BAMAI_TIMEOUT=20
	require_commands fio jq timeout

	cleanup_iostat_disk_io() {
		local status=$?
		trap - EXIT
		trap '' INT TERM
		set +e
		huatuo_bamai_stop || status=1
		if ! io_test_cleanup_disks; then
			log_error "cannot reclaim IO disks; inspect ${HUATUO_BAMAI_TEST_TMPDIR}/io-disks.resources before reusing the environment"
			status=1
		fi
		exit "${status}"
	}
	trap cleanup_iostat_disk_io EXIT
	trap 'log_error "disk IO test interrupted by INT; entering cleanup"; exit 130' INT
	trap 'log_error "disk IO test interrupted by TERM or execution timeout; entering cleanup"; exit 143' TERM
	io_test_prepare_disks
	trap 'log_error "disk IO test interrupted by INT; entering cleanup"; exit 130' INT
	trap 'log_error "disk IO test interrupted by TERM or execution timeout; entering cleanup"; exit 143' TERM
	iostat_disk=${io_test_disks[0]}

	run_disk_workload() {
		local direction=$1 size=$2 count=$3 flush=0
		local output="${HUATUO_BAMAI_TEST_TMPDIR}/${direction}-${size}.io.json"
		if [[ ${direction} == write ]]; then
			((io_test_disk_writable)) || fatal "writes are not authorized for /dev/${iostat_disk}"
			io_test_disk_identity_matches "${iostat_disk}" \
				|| fatal "configured test disk identity changed: ${iostat_disk}"
			flush=1
		fi
		timeout --kill-after=2 10 fio --name=disk-metrics --filename="/dev/${iostat_disk}" --rw="${direction}" \
			--bs="${size}" --size="$((size * count))" --number_ios="${count}" --offset=0 \
			--ioengine=sync --direct=1 --iodepth=1 --numjobs=1 --thread=1 --allow_file_create=0 \
			--end_fsync="${flush}" --zero_buffers=1 --eta=never --output-format=json --output="${output}" \
			|| fatal "fio ${direction} failed on ${iostat_disk} size=${size}"
		assert_io_fio_workload "${output}" "${direction}" "${size}" "${count}"
	}

	assert_real_disk_metrics() {
		local direction=$1 size=$2 count=$3 before after file read_sectors write_sectors
		file="${HUATUO_BAMAI_TEST_TMPDIR}/${direction}-${size}"
		huatuo_bamai_metrics > "${file}.baseline" || fatal "baseline scrape failed"
		read -ra before < "/sys/block/${iostat_disk}/stat"
		[[ ${direction} == write ]] || run_disk_workload read "${size}" "${count}"
		[[ ${direction} == read ]] || run_disk_workload write "${size}" "${count}"
		read -ra after < "/sys/block/${iostat_disk}/stat"
		printf 'before=%s\nafter=%s\n' "${before[*]}" "${after[*]}" > "${file}.diskstats"
		[[ ${direction} == write ]] || assert_io_disk_activity read "/dev/${iostat_disk}" "${before[0]}" "${after[0]}"
		[[ ${direction} == read ]] || assert_io_disk_activity write "/dev/${iostat_disk}" "${before[4]}" "${after[4]}"
		huatuo_bamai_metrics > "${file}.metrics" || fatal "post-workload scrape failed"
		read_sectors=$((after[2] - before[2]))
		write_sectors=$((after[6] - before[6]))
		# The two metrics scrapes enclose the kernel samples and the workload.
		awk -v disk="${iostat_disk}" -v direction="${direction}" \
			-v read_sectors="${read_sectors}" -v write_sectors="${write_sectors}" '
		$1 ~ /^huatuo_bamai_blk_iostat_(read|write|written)_(requests|bytes)_total\{/ && $1 ~ ("[{,]disk=\"" disk "\"") {
			name = $1
			sub(/\{.*/, "", name)
			if (FILENAME == ARGV[1]) {
				baseline[name] = $2
				next
			}
			if ((direction == "write" && name ~ /_read_/) || (direction == "read" && name ~ /_(write|written)_/))
				next
			if (!(name in baseline)) {
				print "missing baseline counter: " name > "/dev/stderr"
				bad = 1
				next
			}
			minimum = 1
			if (name ~ /_read_bytes_total$/) minimum = read_sectors * 512
			if (name ~ /_written_bytes_total$/) minimum = write_sectors * 512
			delta = $2 - baseline[name]
			if (delta <= 0 || delta < minimum) {
				print name ": expected an increase of at least " minimum ", got " delta > "/dev/stderr"
				bad = 1
			}
			changed++
		}
		END { exit (bad || changed != (direction == "mixed" ? 4 : 2)) }
		' "${file}.baseline" "${file}.metrics" || fatal "${direction}/${size}: request and byte counters did not advance"
		log_info "${iostat_disk} ${direction} input_size=${size}: counters advanced after completed IO"
	}

	io_test_start_bamai write_config_bamai_blk_iostat \
		--region dev --disable-kubelet --disable-storage --log-level debug
	assert_real_disk_metrics read 4096 64
	assert_real_disk_metrics read 1048576 4
	assert_real_disk_metrics write 4096 64
	assert_real_disk_metrics write 1048576 4
	# Both directions complete between scrapes; the kernel may merge or split requests.
	assert_real_disk_metrics mixed 65536 16
	exit 0
}

case ${TEST_BLK_IOSTAT_METRICS_MODE:-all} in
all) io_test_run_cases "$0" TEST_BLK_IOSTAT_METRICS_MODE fixture disk ;;
fixture) run_fixture_metrics ;;
disk) run_disk_metrics ;;
*) fatal "TEST_BLK_IOSTAT_METRICS_MODE must be all, fixture or disk" ;;
esac
