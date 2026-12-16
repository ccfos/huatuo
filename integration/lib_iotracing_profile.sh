#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors.
#
# Authors:
# Tonghao Zhang <tonghao@bamaicloud.com>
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

readonly IOTRACING_STACK_MAP_WARNING='IO profile stack map rejected [1-9][0-9]* samples due to hash collisions or unavailable entries, leaving affected IO under unknown user stacks'
readonly IOTRACING_UNMATCHED_IO_WARNING='IO profile has [1-9][0-9]* threads with file IO lacking an observed return within the capture window; IO may extend past the cutoff or return probes may have been missed'
readonly IOTRACING_MISSED_RETURN_WARNING='IO profile missed file IO returns before the next operation on the same thread [(]count=[1-9][0-9]*[)]'
readonly IOTRACING_OVERFLOW_WARNING='IO profile aggregation overflow: [1-9][0-9]* operations counted in host totals without process, container, or stack attribution'
readonly IOTRACING_COLLECTION_DROP_WARNING='IO profile could not account for [1-9][0-9]* operations during collection'
readonly IOTRACING_PROFILE_WARNING_ITEM="(${IOTRACING_STACK_MAP_WARNING}|${IOTRACING_COLLECTION_DROP_WARNING}|${IOTRACING_MISSED_RETURN_WARNING}|${IOTRACING_OVERFLOW_WARNING}|${IOTRACING_UNMATCHED_IO_WARNING})"
readonly IOTRACING_PROFILE_WARNING="${IOTRACING_PROFILE_WARNING_ITEM}([.] ${IOTRACING_PROFILE_WARNING_ITEM})*"

iotracing_profile_data=""
iotracing_profile_uses_test_disk=false

# The runner directory can be tmpfs even when the built tools reside on disk.
prepare_iotracing_profile_data() {
	local base filesystem
	# PID_NS_INIT_INO identifies the namespace used by BPF TGIDs, even outside containers.
	[[ $(stat -Lc %i /proc/self/ns/pid) == $((0xEFFFFFFC)) ]] \
		|| skip "IO writer PID checks require the host PID namespace"
	require_commands findmnt
	for base in "${HUATUO_BAMAI_TEST_TMPDIR}" "${ROOT_DIR}/_output"; do
		filesystem=$(findmnt -n -o FSTYPE --target "${base}")
		case ${filesystem} in
		ext4 | xfs)
			iotracing_profile_data=$(mktemp -d "${base}/iotracing-data.XXXXXX")
			log_info "IO profile workload filesystem: ${filesystem} (${iotracing_profile_data})"
			return
			;;
		esac
	done
	source "${ROOT_DIR}/integration/lib_io.sh"
	iotracing_profile_uses_test_disk=true
	io_test_prepare_storage ext4
	iotracing_profile_data=$(mktemp -d "${io_test_storage_dir}/iotracing-data.XXXXXX")
}

cleanup_iotracing_profile_data() {
	local status=0
	if [[ -n ${iotracing_profile_data:-} ]]; then
		rm -rf -- "${iotracing_profile_data}" || status=1
	fi
	if [[ ${iotracing_profile_uses_test_disk} == true ]]; then
		io_test_cleanup_disks || status=1
	fi
	return "${status}"
}

# Only a valid workload outside the capture window may skip the count checks.
qualify_iotracing_overflow_workload() {
	local directory=$1 duration=$2 timing
	timing=$(jq -ser --argjson duration "${duration}" --slurpfile workload "${directory}/workload.json" '
		select(length == 1 and ($workload | length) == 1)
		| .[0].profile as $p | $workload[0] as $w
		| select(
			all([$p.time_nanos, $p.duration_nanos, $w.started_ns, $w.finished_ns][];
				type == "number" and . > 0 and . == floor)
			and $w.started_ns <= $w.finished_ns
		)
		| if $p.duration_nanos != $duration * 1000000000 then
			error("IO profile duration_nanos \($p.duration_nanos) does not match configured \($duration)s")
		else . end
		| ($p.time_nanos + $p.duration_nanos) as $deadline
		| if $p.time_nanos <= $w.started_ns and $w.finished_ns < $deadline then
			""
		else
			{
				capture_start_ns: $p.time_nanos,
				capture_deadline_ns: $deadline,
				workload_start_ns: $w.started_ns,
				workload_finish_ns: $w.finished_ns
			} | tojson
		end
	' "${directory}/profile.json") || fatal "invalid IO overflow capture or workload timestamps: ${directory}"
	[[ -z ${timing} ]] && return 0
	log_info "IO overflow workload did not fit the capture window: ${timing}"
	return 1
}

assert_iotracing_profile_overflow() {
	local directory=$1 capacity=$2 exact=$3
	# The host-wide capture has a lower bound. The PID-scoped BPF fixture
	# admits only the known writer, so its normal and overflow rows must add up.
	jq -e --arg pid "$(< "${directory}/target.pid")" --argjson capacity "${capacity}" \
		--argjson exact "${exact}" --slurpfile workload "${directory}/workload.json" '
	(.profile as $p |
		[$p.sample[]? | . as $sample |
			([$sample.label[]? | {key:$p.string_table[.key],value:$p.string_table[.str]}] | from_entries) as $labels |
			{labels:$labels, bytes:.value[0], count:.value[1], duration:.value[2], stack:.location_id}]) as $rows |
	($rows | map(select(.labels | has("pid")))) as $normal |
	[$normal[] | select(.labels.pid == $pid)] as $target |
	[$rows[] | select((.labels | has("pid") | not)
		and .labels.direction == "write" and .labels.result == "success")] as $overflow |
	[$overflow[] | select(.bytes > 0)] as $positive |
	[$overflow[] | select(.bytes == 0)] as $zero |
	($target | map(.count) | add // 0) as $count |
	($target | map(.bytes) | add // 0) as $bytes |
	((.dropped_samples // {}) | length == 0)
	and ($normal | length == $capacity)
	and all($target[]; .count == 1 and .duration > 0)
	and all($overflow[]; .labels.attribution == "other" and (.stack | length == 0))
	and ($positive | length == 1)
	and ($positive[0].count >= $workload[0].count - $count and $positive[0].duration > 0)
	and $positive[0].bytes >= $workload[0].bytes - $bytes
	and ($workload[0].zero_bytes == 0)
	and ($zero | length == 1 and .[0].count >= 1 and .[0].duration > 0)
	and (if $exact then
		all($rows[]; .labels.direction == "write" and .labels.result == "success")
		and ($workload[0].bytes == 19 * $workload[0].count)
		and ($target | length == $capacity and all(.[]; .bytes == 19))
		and ($overflow | length == 2)
		and ($positive[0].count == $workload[0].count - $count)
		and ($positive[0].bytes == $workload[0].bytes - $bytes)
		and ($zero[0].count == 1)
	else true end)
	' "${directory}/profile.json" > /dev/null || {
		log_error "overflow lost measurements or gained an incorrect stack: ${directory}"
		return 1
	}
}

# iotracing attaches probes for any loaded XFS module, even on an ext4 workload.
qualify_iotracing_profile_bpf() {
	local binary=$1 object=$2 device=$3 evidence=$4 status=0
	grep -qw xfs /proc/filesystems || return 0
	(
		# The IO library initializes test-disk ownership state when sourced.
		if ! declare -F io_test_xfs_available > /dev/null; then
			source "${ROOT_DIR}/integration/lib_io.sh"
		fi
		io_test_xfs_available "${binary}" "${object}" "${device}" "${evidence}"
	) || status=$?
	if ((status == 77)); then
		skip "XFS module-symbol probe attachment is unavailable: $(< "${evidence}/xfs-cli.err")"
	fi
	((status == 0)) || fatal "IO profile probe qualification failed: $(< "${evidence}/xfs-cli.err")"
}

iotracing_capture_ready_or_exited() {
	local pid=$1 start=$2 stderr=$3
	[[ -f ${stderr} ]] && grep -Fq 'iotracing: capture ready' "${stderr}" && return 0
	process_exited "${pid}" ${start:+"${start}"}
}

wait_for_iotracing_capture_ready() {
	local pid=$1 start=$2 stderr=$3 timeout=${4:-20} status=0
	wait_until "${timeout}" 0.1 iotracing_capture_ready_or_exited "${pid}" "${start}" "${stderr}" \
		|| fatal "IO capture did not become ready: $(< "${stderr}")"
	if ! grep -Fq 'iotracing: capture ready' "${stderr}"; then
		wait "${pid}" || status=$?
		fatal "IO capture exited before ready (status ${status}): $(< "${stderr}")"
	fi
}

stop_iotracing_profile_fixture() {
	local pid=$1 status=0
	stop_and_wait_by_pid "${pid}" 5 || status=$?
	if ((status != 0 && status != 143)); then
		log_error "IO fixture PID ${pid} stopped with status ${status}"
		return 1
	fi
}

prepare_iotracing_profile_trigger() {
	local root=$1 major minor device rest
	while read -r major minor device rest; do
		case ${device} in loop* | ram* | zram* | fd* | md*) continue ;; esac
		[[ -e /sys/dev/block/${major}:${minor} && ! -e /sys/dev/block/${major}:${minor}/partition ]] || continue
		io_trigger_device=("${major}" "${minor}" "${device}")
		break
	done < /proc/diskstats
	(("${#io_trigger_device[@]}")) || skip "no whole block device for the diskstats trigger fixture"

	mkdir -p "${root}/proc" "${root}/sys"
	ln -s /sys/dev "${root}/sys/dev"
	printf '%s %s %s 0 0 0 0 0 0 0 0 0 0 0\n' "${io_trigger_device[@]}" > "${root}/proc/diskstats"
}

start_iotracing_profile_trigger() {
	local root=$1
	python3 "${ROOT_DIR}/integration/testdata/test_iotracing_diskstats.py" "${root}/proc/diskstats" \
		"${io_trigger_device[@]}" &
	io_trigger_writer=$!
}

write_config_bamai_iotracing_profile_storage() {
	write_config_bamai_iotracing_profile
	write_config_iotracing_profile_storage
}

write_config_iotracing_profile_storage() {
	if [[ -n ${STORAGE_ADDR} ]]; then
		write_config_bamai_elasticsearch "${STORAGE_ADDR}" "${STORAGE_USERNAME:-integration}" "${STORAGE_PASSWORD:-integration}" "$(storage_test_index iotracing)"
	fi
}

write_config_apiserver_iotracing_profile() {
	local API_TOKEN=${IO_PROFILE_API_TOKEN}
	write_config_apiserver_base
	write_config_apiserver_elasticsearch "${STORAGE_ADDR}" "${STORAGE_USERNAME:-integration}" "${STORAGE_PASSWORD:-integration}" "$(storage_test_index iotracing)"
}

start_iotracing_profile_storage() {
	if command -v docker > /dev/null && timeout 5 docker info > /dev/null 2>&1; then
		storage_start
	fi
}

start_iotracing_profile_api() {
	if [[ -n ${STORAGE_ADDR} ]]; then
		APISERVER_PORT=$(allocate_available_port) || fatal "failed to allocate an apiserver port"
		APISERVER_ADDR="http://127.0.0.1:${APISERVER_PORT}"
		integration_huatuo_apiserver_start write_config_apiserver_iotracing_profile
	fi
}

iotracing_profile_view_visible() {
	local id=$1 views=$2
	fetch_autotracing_views "${APISERVER_ADDR}" "${IO_PROFILE_API_TOKEN}" iotracing integration "${views}" || return 1
	jq -e --arg id "${id}" 'any(.rows[]; ._id == $id)' "${views}" > /dev/null
}

# Each expected pair identifies a host or container and its fixture writer.
iotracing_profile_event_matches() {
	local event=$1 id url request views="${HUATUO_BAMAI_TEST_TMPDIR}/io-profile-views.json" output="${HUATUO_BAMAI_TEST_TMPDIR}/published-io-profile.json"
	shift
	[[ -s ${event} ]] || return 1
	jq -se 'last | .tracer_name == "iotracing" and .tracer_type == "autotracing"
		and (.tracer_data | has("process_file_io_stats") and has("io_schedule_timeout_stacks"))
		and .tracer_data.reason_snapshot.device != null' "${event}" > /dev/null || return 1

	if [[ -z ${STORAGE_ADDR} ]]; then
		jq -se 'last.tracer_data | .io_profile == null and .profile_status == null and (.io_profile_error | contains("publish IO profile:"))' \
			"${event}" > /dev/null
		return
	fi
	jq -se --arg warning "${IOTRACING_PROFILE_WARNING}" 'last.tracer_data |
		(.io_profile_error | if type == "string" then test("\\A" + $warning + "\\z") else . == null end)
		and .profile_status == "ready" and (has("io_profile") | not)' \
		"${event}" > /dev/null || return 1
	id=$(jq -ser 'last.tracer_id' "${event}") || return 1
	wait_until 15 0.2 iotracing_profile_view_visible "${id}" "${views}" || return 1
	url=$(jq -er --arg id "${id}" '.rows[] | select(._id == $id) | .view_url' "${views}") || return 1
	[[ ${url} =~ ^d/autotracing-io-flamegraph[?]from=([0-9]+)\&to=([0-9]+)\&var-id=${id}$ ]] || return 1
	request=$(jq -nc --arg id "${id}" --arg start "${BASH_REMATCH[1]}" --arg end_ms "${BASH_REMATCH[2]}" '
		{profileTypeID:"filesystem_io:bytes:bytes:operations:count", start:$start, end:$end_ms,
		labelSelector:("{scope=\"host\",tracer_id=" + ($id | @json) + "}")}') || return 1
	curl --silent --show-error --fail --max-time 5 -H "Authorization: Bearer ${IO_PROFILE_API_TOKEN}" \
		-H 'Content-Type: application/json' --data "${request}" -o "${output}" \
		"${APISERVER_ADDR}/v1/profiling/flamegraph/querier.v1.QuerierService/SelectMergeProfile" || return 1
	jq -e '
		select(.durationNanos == "1000000000") | .stringTable as $s
		| [(.sample // [])[] | {labels: ([.label[]? | {key:$s[(.key | tonumber)], value:$s[(.str | tonumber)]}] | from_entries),
			bytes: (.value[0] | tonumber), calls: (.value[1] | tonumber), ns: (.value[2] | tonumber), stack: .locationId}]
		| map(select(.labels.direction == "write" and .bytes > 0 and .calls > 0 and .ns > 0)) as $writes
		| $ARGS.positional as $pairs
		| all(range(0; ($pairs | length); 2); . as $i |
			$pairs[$i] as $scope | $pairs[$i + 1] as $pid |
			any($writes[]; .labels.pid == $pid and (.stack | length > 0) and
				($scope == "host" or .labels.sample_container_id == $scope))
			and ($scope == "host" or all($writes[] | select(.labels.pid != $pid);
				.labels.sample_container_id != $scope or (.labels.pid as $other |
					all(range(1; ($pairs | length); 2); $pairs[.] != $other)))))
	' "${output}" --args "$@" > /dev/null
}

assert_iotracing_profile_logs() {
	local log_file=$1 component=$2
	local filtered="${HUATUO_BAMAI_TEST_TMPDIR}/iotracing-log-without-profile-warning"
	# Ignore only known profile warnings after validating the capture.
	awk -v warning="${IOTRACING_PROFILE_WARNING}" -v local_only="${STORAGE_ADDR:+false}" '

		!($0 ~ /(^| )msg="iotracing IO profile is incomplete"( |$)/ &&
			($0 ~ "(^| )reason=\"" warning "\"( |$)" ||
				(local_only == "" && /reason=".*publish IO profile:/)))
	' "${log_file}" > "${filtered}" || {
		log_error "cannot read iotracing logs: ${log_file}"
		return 1
	}
	assert_log_has_no_failure "${filtered}" "${component}"
}
