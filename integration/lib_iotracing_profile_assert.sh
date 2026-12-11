#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

assert_io_json() {
	local directory=$1 mode=$2 duration=$3
	local alternate_count=0
	[[ ${directory##*/} != count ]] || alternate_count=${IO_EVERY}
	jq -se --arg pid "$(< "${directory}/target.pid")" --arg mode "${mode}" --arg hostname "$(hostname)" \
		--argjson duration "${duration}" --argjson alternate_count "${alternate_count}" \
		--slurpfile workload "${directory}/workload.json" '
	def counters:
		group_by(.direction, .outcome) | map({
			direction: .[0].direction, outcome: .[0].outcome,
			bytes: (map(.bytes) | add), count: (map(.count) | add)
		});
	length == 1 and .[0].profile_type == "filesystem_io:bytes:bytes:operations:count"
	and ((.[0].dropped_samples // {}) | length == 0)
	and (.[0].profile as $p |
		($p.sample_type | map($p.string_table[.type])) == ["bytes","operations","duration"]
		and $p.string_table[$p.default_sample_type] == "bytes"
		and ($p.string_table | index("cgroup_css") == null and index("cgroup_id") == null)
		and $p.time_nanos > 0 and $p.duration_nanos == $duration * 1000000000
		and ([ $p.sample[]? | . as $s |
			([$s.label[]? | {key:$p.string_table[.key], value:$p.string_table[.str]}] | from_entries) as $labels |
			{labels:$labels, direction:$labels.direction, outcome:$labels.result,
				bytes:.value[0], count:.value[1], duration:.value[2], stack:.location_id} |
			select($labels.pid == $pid)] as $rows |
		([$workload[].results | to_entries[] | .key as $direction | .value | to_entries[] |
			.value + {direction:$direction, outcome:(if .key == "error" then "error" else "success" end)}]
			| counters) as $expected |
		($rows | counters) == $expected
		and all($rows[];
			.labels.pid == $pid and .labels.io_stack_mode == $mode and .labels.attribution == "other"
			and .labels.container_hostname == $hostname and (.labels | has("container_id") | not)
			and .duration > 0)
		and all(["read","write"][]; . as $direction |
			any($rows[]; .direction == $direction and .outcome == "success" and (.stack | length > 0)))
		and ([$rows[] | select(.direction == "write" and .outcome == "success"
			and (.stack | length > 0))] as $writes |
			if $mode == "io_time" then
				[$workload[] | .comm as $comm |
					[$writes[] | select(.labels.comm == $comm and .count == 1) | .stack]] as $stacks |
				($writes | length) == 4 and all($stacks[]; length == 1)
				and $stacks[0] == $stacks[1] and $stacks[0] == $stacks[2] and $stacks[0] != $stacks[3]
			else $alternate_count == 0 or any($writes[]; .count == $alternate_count)
			end)))
	' "${directory}/profile.json" > /dev/null || {
		log_error "profile did not match measured file returns or sampled stacks: ${directory}"
		return 1
	}
}

assert_io_crossed_cutoff() {
	local directory=$1 report=$2 entered
	local warning="(${IOTRACING_STACK_MAP_WARNING}[.] )?${IOTRACING_UNMATCHED_IO_WARNING}"
	if [[ -s ${directory}/crossed-read.json ]]; then
		entered=$(awk '/^io-cutoff-blocked / {print $2}' "${directory}/workload.log")
		jq -e --argjson entered "${entered}" --arg warning "${warning}" \
			--slurpfile crossed "${directory}/crossed-read.json" '
			.io_profile.profile as $p | ($p.time_nanos + $p.duration_nanos) as $deadline |
			$p.time_nanos <= $entered and $entered < $deadline
			and $crossed[0].finished_ns >= $deadline and $crossed[0].bytes == 3072
			and (.io_profile_error | type == "string" and test("\\A" + $warning + "\\z"))
		' "${report}" > /dev/null || {
			log_error "fixture read did not span the IO deadline or the unmatched IO warning was missing: ${report}"
			return 1
		}
		if ! grep -Fq 'file IO lacking an observed return within the capture window' "${directory}/io-profile-read.svg" \
			|| ! grep -Fq 'operations with observed returns only' "${directory}/io-profile-read.svg"; then
			log_error "cross-deadline warning missing from read SVG: ${directory}"
			return 1
		fi
	fi
}

assert_io_svg_direction() {
	local path=$1 expected=$2 unexpected=$3
	grep -Fq "${expected} / host" "${path}" || {
		log_error "SVG missing ${expected} / host: ${path}"
		return 1
	}
	if grep -Fq "${unexpected} / host" "${path}"; then
		log_error "SVG unexpectedly contains ${unexpected} / host: ${path}"
		return 1
	fi
}

assert_io_legacy_report() {
	local report=$1 pid=$2 name=$3
	jq -e --argjson pid "${pid}" --arg hostname "$(hostname)" '
		has("process_file_io_stats") and has("io_schedule_timeout_stacks")
		and any(.process_file_io_stats[]; .pid == $pid and .container_hostname == $hostname
			and .total_fs_read_bps > 0 and .total_fs_write_bps > 0)
	' "${report}" > /dev/null || {
		log_error "legacy process statistics or UTS hostname changed: ${report}"
		return 1
	}
	case ${name} in
	count | svg-error)
		jq -e --arg warning "${IOTRACING_PROFILE_WARNING}" '
			.io_profile != null and (.io_profile_error |
				if type == "string" then test("\\A" + $warning + "\\z") else . == null end)
		' "${report}" > /dev/null || {
			log_error "combined capture lost optional profile: ${report}"
			return 1
		}
		;;
	cancel)
		jq -e '.io_profile == null and .io_profile_error == "IO profile capture stopped before its deadline"' \
			"${report}" > /dev/null || {
			log_error "cancelled capture published a partial profile: ${report}"
			return 1
		}
		;;
	esac
}

assert_io_text_report() {
	local report=$1 pid=$2
	grep -Eq "^PID:[[:space:]]+${pid}[[:space:]]" "${report}" \
		|| {
			log_error "default text report lost the workload's original diagnostics: ${report}"
			return 1
		}
	if grep -Eq '^IO PROFILE|^IO profile error:' "${report}"; then
		log_error "unexpected IO Profile output in the default text report: ${report}"
		return 1
	fi
}

assert_io_filtered_report() {
	local report=$1
	jq -e '
		(.process_file_io_stats | length == 0)
		and (.io_profile_error == null and .io_profile.profile != null)
		and (.io_profile.profile.sample | length == 0)
	' "${report}" > /dev/null || {
		log_error "unselected device IO appeared in the report: ${report}"
		return 1
	}
}

assert_io_exited_process_stack() {
	local path=$1 pid=$2 exited=$3
	jq -e --arg pid "${pid}" --argjson exited "${exited}" '
		.io_profile.profile as $p
		| $exited < ($p.time_nanos + $p.duration_nanos)
		and any($p.sample[]; . as $row
			| ($row.label | map({key: $p.string_table[.key], value: $p.string_table[.str]}) | from_entries) as $labels
			| $labels.pid == $pid and $labels.comm == "io-symbol-probe" and $labels.direction == "write"
			and $row.value[0] == 19 and $row.value[1] == 1
			and any($p.location[]; . as $location | any($row.location_id[]; . == $location.id)
				and any($location.line[]; .function_id as $id
					| any($p.function[]; .id == $id and $p.string_table[.name] == "io_symbol_fixture_write"))))
	' "${path}" > /dev/null || {
		log_error "missing named write stack for exited PID ${pid}: ${path}"
		return 1
	}
}

assert_io_standalone_container_writers() {
	local report=$1 first_pid=$2 second_pid=$3 first_hostname=$4 second_hostname=$5
	jq -e --arg first "${first_pid}" --arg second "${second_pid}" \
		--arg first_hostname "${first_hostname}" --arg second_hostname "${second_hostname}" \
		--arg warning "${IOTRACING_PROFILE_WARNING}" '
		(.io_profile_error | if type == "string" then test("\\A" + $warning + "\\z") else . == null end)
		and (.io_profile.profile as $p |
			[ $p.sample[]? | . as $sample |
				([$sample.label[]? | {key:$p.string_table[.key],value:$p.string_table[.str]}] | from_entries)
				+ {bytes:.value[0]} ] as $samples |
			all([[$first, $first_hostname], [$second, $second_hostname]][]; . as $writer |
				[$samples[] | select(.pid == $writer[0] and .direction == "write" and .bytes > 0)] |
				length > 0 and all(.[]; .attribution == "other" and .container_hostname == $writer[1])))
	' "${report}" > /dev/null || {
		log_error "standalone IO capture lost a container writer or its hostname"
		return 1
	}
}
