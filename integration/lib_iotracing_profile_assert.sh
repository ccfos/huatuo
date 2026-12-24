#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# Read the exact weights in frame titles. Rectangle widths round small IO to pixels.
io_svg_processes() {
	local path
	path=$(io_profile_svg "$1" "$2") || return 1
	python3 - "${path}" "${3:-}" << 'PY'
import json, re, sys
import xml.etree.ElementTree as ET

rows = []
scenario = sys.argv[2]
direction = None
ns = "{http://www.w3.org/2000/svg}"
for group in ET.parse(sys.argv[1]).iterfind(ns + "g"):
    title = group.findtext(ns + "title")
    name, value = title.rsplit(" (", 1)
    weight = int(value.split()[0])
    if name.startswith(('READ="', 'WRITE="')):
        direction = name.split("=")[0].lower()
        phases = {}
    elif name.startswith('process="'):
        match = re.fullmatch(r'process="(.*) \(PID (\d+)\)"', name)
        row = dict(direction=direction, comm=match[1], pid=match[2], value=weight, frames=[])
        rows.append(row)
        if scenario == "time" and direction == "write":
            if weight in phases:
                raise ValueError("time phases must have distinct write sizes")
            phases[weight] = row
    elif scenario == "time" and direction == "write":
        phases[weight]["frames"].append(name)
    elif scenario == "count" or scenario.startswith("thread-"):
        rows[-1]["frames"].append([name, weight])
json.dump(rows, sys.stdout)
PY
}

assert_io_diagnostics() {
	jq -se 'length == 1 and (.[0] |
		has("process_file_io_stats") and has("io_schedule_timeout_stacks")
		and (has("io_profile") or has("io_measurements") or has("io_profile_error") | not))' "$1" > /dev/null
}

assert_io_sampled_writes() {
	local directory=$1 mode=$2
	io_svg_processes "${directory}" bytes "${directory##*/}" > "${directory}/svg-rows.json" || return 1
	jq -e \
		--arg pid "$(< "${directory}/target.pid")" --arg mode "${mode}" \
		--argjson every "${IO_EVERY}" --slurpfile workload "${directory}/workload.json" '
		map(select(.pid == $pid)) as $rows |
		all(["read","write"][]; . as $dir |
			([$rows[] | select(.direction == $dir) | .value] | add) ==
			([$workload[].results[$dir][] | .bytes] | add))
		and ([$rows[] | select(.direction == "write")] as $writes |
			if $workload[0].writes then
				$workload[0].writes == [1024, 2048, 4096] and ($writes | length) == 1
				and $writes[0].comm == "io-worker"
				and all($writes[0].frames[]; .[0] != "[unknown user stack]")
				# A shared parent can weigh 5120 even when its children split into 1024 and 4096.
				and ([$writes[0].frames[][1]] | unique - [$writes[0].value]) == [2048, 5120]
			elif $mode == "io_time" then
				[$workload[] | .comm as $comm | .results.write.success.bytes as $bytes |
					[$writes[] | select(.comm == $comm and .value == $bytes) | .frames]] as $stacks |
				($writes | length) == 4 and all($stacks[]; length == 1 and (.[0] | length > 0))
				and $stacks[0] == $stacks[1] and $stacks[0] == $stacks[2] and $stacks[0] != $stacks[3]
			elif ($workload | length) == 2 then
				any($writes[].frames[]; .[1] == $every * 4096)
				and $workload[0].results.read.eof.count == 1
				and any($rows[] | select(.direction == "read") | .frames[];
					.[1] == ($every - 1) * $workload[0].read_size)
			else true end)
	' "${directory}/svg-rows.json" > /dev/null
}

io_profile_svg() {
	local directory=$1 unit=$2 path
	path=$(grep -Fl -e "READ=&#34;${unit}&#34;" -e "WRITE=&#34;${unit}&#34;" "${directory}"/flamegraph_*.svg) || return 1
	[[ -f ${path} ]] || return 1
	printf '%s\n' "${path}"
}

assert_io_crossed_cutoff() {
	local directory=$1
	if [[ -s ${directory}/crossed-read.json ]]; then
		jq -e '.bytes == 3072' "${directory}/crossed-read.json" > /dev/null || return 1
		local warning
		warning=$(sed -n 's/^iotracing: IO profile error: //p' "${directory}/profiler.err") || return 1
		[[ -z ${warning} || ${warning} =~ ^${IOTRACING_STACK_MAP_WARNING}$ ]] || return 1
	fi
}

assert_io_svg_directions() {
	local directory=$1 unit=$2 path
	path=$(io_profile_svg "${directory}" "${unit}") || {
		log_error "expected one ${unit} graph in ${directory}"
		return 1
	}
	if ! grep -Fq "READ=&#34;${unit}&#34;" "${path}" || ! grep -Fq "WRITE=&#34;${unit}&#34;" "${path}"; then
		log_error "expected both read and write branches in ${path}"
		return 1
	fi
}

assert_io_legacy_report() {
	local report=$1 pid=$2 name=$3
	jq -se --argjson pid "${pid}" --arg hostname "$(hostname)" '
		length == 1 and (.[0] |
			has("process_file_io_stats") and has("io_schedule_timeout_stacks")
			and any(.process_file_io_stats[]; .pid == $pid and .container_hostname == $hostname
				and .total_fs_read_bps > 0 and .total_fs_write_bps > 0)
			and (has("io_profile") | not))
	' "${report}" > /dev/null || {
		log_error "${name} lost PID ${pid} diagnostics or returned an invalid IO profile: ${report}"
		return 1
	}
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
	jq -e '(.process_file_io_stats | length == 0)' "${report}" > /dev/null || {
		log_error "unselected device IO appeared in the report: ${report}"
		return 1
	}
}

# A bad first event must fail even if the next trigger succeeds.
iotracing_profile_event_id() {
	local event=$1 previous_id=${2:-}
	jq -er --arg previous "${previous_id}" --arg storage "${STORAGE_ADDR}" --arg warning "${IOTRACING_PROFILE_WARNING}" '
		if .tracer_name != "iotracing" or .tracer_type != "autotracing"
			or (.tracer_id | type != "string" or length == 0 or . == $previous)
			then error("missing, unexpected or duplicate IO event: " + (.tracer_id | tostring)) else . end |
		if (.tracer_data | has("process_file_io_stats") and has("io_schedule_timeout_stacks")
			and .reason_snapshot.device != null
			and (if $storage == "" then
				.io_profile == null and .profile_status == null and (.io_profile_error | contains("publish IO profile:"))
			else
				.profile_status == "ready" and (has("io_profile") | not) and
				(.io_profile_error | if type == "string" then test("\\A" + $warning + "\\z") else . == null end)
			end)) then .tracer_id
		else error("invalid IO diagnostics or publication status for " + .tracer_id) end
	' "${event}"
}

assert_iotracing_profile_writers() {
	local output=$1 scope=$2 pid=$3
	shift 3
	jq -e --arg pid "${pid}" --arg scope "${scope}" '
		.flamegraph | (.total | tonumber) > 0 and
		(.names | index("[direction=write]") != null) and
		($scope != "host" or (.names | index("[direction=read]") != null)) and
		([.names[] | capture("(^|,|\\[)pid=(?<pid>[0-9]+)(,|\\])").pid] as $actual |
			$ARGS.positional as $writers |
			($actual | index($pid)) != null and
			all(range(1; ($writers | length); 2); $writers[.] as $writer |
				$writer == $pid or ($actual | index($writer)) == null))
	' "${output}" --args "$@" > /dev/null || return 1
}
