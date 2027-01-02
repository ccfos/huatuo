#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

cpu_stat_reference() {
	local targets=$1 output=$2 source=${3:-cadvisor} target i=0 path
	"${SYSBENCH_BIN}" --cpu-wait sample --targets "${targets}" > "${output}.wait"
	while read -r target; do
		path=$(jq -r '.CPUPath' <<< "${target}")
		if [[ ${source} == cadvisor ]]; then
			cpu_reference_stats "${path}" "${output}.${i}.cadvisor"
		fi
		if [[ ${source} == native ]]; then
			# cAdvisor can timestamp a pre-scrape read after the scrape ends.
			# Read the closing counters directly and normalize v2 usec to ns.
			jq -en --rawfile native "${path}/cpu.stat" '
			 $native | split("\n") |
			 map(capture("^(?<key>nr_throttled|throttled_time|throttled_usec|nr_bursts|burst_time|burst_usec)\\s+(?<value>[0-9]+)$") |
				 .value |= tonumber |
				 if .key | endswith("_usec") then .key |= sub("_usec$"; "_time") | .value *= 1000 else . end) |
			 from_entries
			' > "${output}.${i}.fields"
		elif [[ -f ${path}/cpu.max ]]; then
			# cAdvisor reports zero even when the kernel does not export a counter.
			jq -e --rawfile native "${path}/cpu.stat" '
			 ($native | split("\n") | map(split(" ")[0])) as $keys | .[-1].cpu.cfs |
			 {nr_throttled:.throttled_periods,throttled_usec:.throttled_time,
			  nr_bursts:.bursts_periods,burst_usec:.burst_time} |
			 with_entries(select(.key as $key | $keys | index($key))) |
			 with_entries(.key = ({throttled_usec:"throttled_time",burst_usec:"burst_time"}[.key] // .key))
			' "${output}.${i}.cadvisor" > "${output}.${i}.fields"
		else
			# cAdvisor's v1 reader omits burst counters. Supplement only these
			# fields from one cpu.stat read; throttle counters still use cAdvisor.
			jq -e --rawfile native "${path}/cpu.stat" '
			 .[-1].cpu.cfs | {nr_throttled:.throttled_periods,throttled_time:.throttled_time} +
			 ($native | split("\n") |
			  map(capture("^(?<key>nr_bursts|burst_time)\\s+(?<value>[0-9]+)$") |
			      .value |= tonumber) | from_entries)
			' "${output}.${i}.cadvisor" > "${output}.${i}.fields"
		fi
		jq --argjson i "${i}" --slurpfile wait "${output}.wait" \
			'. as $fields | $wait[0][$i] | .Fields += $fields' "${output}.${i}.fields" > "${output}.${i}.json"
		i=$((i + 1))
	done < <(jq -c '.[]' "${targets}")
	jq -s '.' "${output}".*.json > "${output}"
}

cpu_stat_snapshot() {
	local targets=$1 output=$2 closing=cadvisor
	mkdir -p "${output}"
	cpu_stat_reference "${targets}" "${output}/before.json"
	cpu_metrics_read "${output}/metrics.json"
	if [[ ${3:-} == concurrent ]]; then
		closing=native
	fi
	cpu_stat_reference "${targets}" "${output}/after.json" "${closing}"
	jq -n --slurpfile targets "${targets}" --slurpfile f "${output}/metrics.json" \
		--slurpfile before "${output}/before.json" --slurpfile after "${output}/after.json" \
		--argjson at "$(date +%s.%N)" '
	 {At:$at,Before:$before[0],Raw:$after[0],Families:$f[0],
	 Metrics:[$targets[0][] | . as $t |
	 ["nr_throttled","throttled_time","nr_bursts","burst_time","wait_sum_percent"] |
	 map(. as $name | {key:$name,value:([$f[0]["huatuo_bamai_cpu_stat_container_"+$name].samples[]? |
	  select(.labels.container_hostname==$t.Pod and .labels.container_name==$t.Container and .labels.container_namespace==$t.Namespace)][0].value)}) |
	 map(select(.value!=null)) | from_entries]}' > "${output}/sample.json"
}

cpu_stat_collect() {
	local targets=$1 output=$2 mode=unthrottled counter_only=false worker=0 i count=6 warmups=2 options
	shift 2
	while (($#)); do
		case $1 in
		--counter-mode)
			mode=$2
			shift 2
			;;
		--counter-only)
			counter_only=true
			shift
			;;
		--worker-pid)
			worker=$2
			shift 2
			;;
		*) fatal "unsupported cpu_stat sampling option: $1" ;;
		esac
	done
	options=$(jq -n --argjson wait "${cpu_stat_wait}" --arg mode "${mode}" \
		--argjson only "${counter_only}" --argjson worker "${worker}" \
		'{Wait:$wait,CounterMode:$mode,CounterOnly:$only,WorkerPID:$worker}')
	mkdir -p "${output}"
	[[ ${mode} != settled ]] || {
		count=2
		warmups=1
	}
	for ((i = 0; i < warmups; i++)); do
		cpu_metrics_read "${output}/warmup-${i}.json"
		sleep 2
	done
	local pidstat_pid=
	cpu_stat_snapshot "${targets}" "${output}/00"
	if ((worker > 0)); then
		cpu_reference_prepare_pidstat
		cpu_reference_pidstat "${worker}" 10 "${output}/pidstat.txt" &
		pidstat_pid=$!
	fi
	for ((i = 1; i < count; i++)); do
		sleep 2
		cpu_stat_snapshot "${targets}" "${output}/0${i}"
	done
	[[ -z ${pidstat_pid} ]] || wait "${pidstat_pid}"
	jq -n --slurpfile targets "${targets}" --slurpfile samples <(jq -s '.' "${output}"/0*/sample.json) \
		--argjson options "${options}" \
		'{Targets:$targets[0],Samples:$samples[0],Options:($options//{})}' > "${output}/samples.json"
	local start end target index=0
	start=$(jq '.Samples[0].At' "${output}/samples.json")
	end=$(jq '.Samples[-1].At' "${output}/samples.json")
	while read -r target; do
		cpu_reference_stats "$(jq -r '.UsagePath' <<< "${target}")" "${output}/reference-${index}.json" "${end}"
		jq --argjson start "${start}" --argjson window_end "${end}" \
			"${CPU_REFERENCE_JQ}"'average($start;$window_end;1).Total' "${output}/reference-${index}.json" > "${output}/cpu-${index}.json"
		index=$((index + 1))
	done < <(jq -c '.[]' "${targets}")
	"${SYSBENCH_BIN}" --cpu-wait percent --before "${output}/00/after.json" --after "${output}/0$((count - 1))/after.json" > "${output}/wait.json"
	[[ -f ${output}/pidstat.txt.json ]] || echo '{"Total":0}' > "${output}/pidstat.txt.json"
	jq --slurpfile cpu <(jq -s '.' "${output}"/cpu-*.json) --slurpfile waits "${output}/wait.json" \
		--slurpfile worker "${output}/pidstat.txt.json" '
	 . as $r | .Samples as $s | ($s[-1].At-$s[0].At) as $seconds |
	 {Options:.Options,WorkerCPU:$worker[0].Total,Windows:[range(0;.Targets|length) as $i |
	  {Target:$r.Targets[$i],Seconds:$seconds,CPU:$cpu[0][$i],WaitReference:$waits[0][$i],
	   WaitMetric:(reduce range(1;$s|length) as $j (0;
	    .+($s[$j].Metrics[$i].wait_sum_percent//0)*($s[$j].At-$s[$j-1].At)/$seconds)),
	   MetricDeltas:($s[0].Metrics[$i] | del(.wait_sum_percent) | with_entries(.value=($s[-1].Metrics[$i][.key]-.value))),
	   Deltas:($s[0].Raw[$i].Fields | del(.wait_sum) | with_entries(.value=($s[-1].Raw[$i].Fields[.key]-.value))) }]}' \
		"${output}/samples.json" > "${output}/result.json"
}

assert_cpu_stat_samples() {
	local file=$1 concurrent=${2:-false} host
	host=$(hostname) || return 1
	jq -se --arg host "${host}" --argjson concurrent "${concurrent}" "${CPU_METRICS_JQ}"'
  def reject($reason): "cpu_stat: \($reason)\n" | halt_error(1);
  if length != 1 then reject("expected one sample document") else .[0] end |
  .Options as $o | .Targets as $targets | .Samples as $all |
  if $concurrent and ($all | length) != $o.ExpectedSamples then
    reject("expected \($o.ExpectedSamples) responses, got \($all | length)")
  else . end |
  ($targets | length) > 0 and ($all | length) >= 2
  and all(range(0; $all | length); . as $j | $all[$j] as $s |
   collector_ok($s.Families; "cpu_stat") and all(range(0; $targets | length); . as $i |
    $targets[$i] as $t | container_labels($t; $host) as $labels |
    $s.Before[$i].Fields as $before | $s.Raw[$i].Fields as $after |
    (($before | has("wait_sum")) == $o.Wait) and (($after | has("wait_sum")) == $o.Wait)
    and all(["nr_throttled","throttled_time","nr_bursts","burst_time","wait_sum_percent"][]; . as $name |
     $s.Families["huatuo_bamai_cpu_stat_container_" + $name] as $family |
     [$family.samples[]? | select(.labels | contains($labels))] as $rows |
     (if $name == "wait_sum_percent" then $o.Wait else $before | has($name) end) as $required |
     if $required | not then ($rows | length) == 0
     elif ($rows | length) == 0 then reject("missing metric \($name) in response \($j)")
     else cpu_metric($family; $labels) as $n |
      if $name == "wait_sum_percent" then $n <= 100
      elif ($after | has($name) | not) then reject("missing closing \($name) in response \($j)")
      elif $n > $after[$name] + 1 then reject("\($name) exceeds closing bound in response \($j)")
      else $after[$name] >= $before[$name]
       and ($concurrent or $n >= $before[$name] - 1)
       and (if $concurrent or $j == 0 then true else
	$after[$name] >= $all[$j - 1].Raw[$i].Fields[$name] and $n >= $all[$j - 1].Metrics[$i][$name] end)
       and (if $o.CounterMode == "settled" and ($concurrent | not) then
	$before[$name] == $after[$name] and $n == $after[$name]
	and (if $j == 0 then true else $after[$name] == $all[$j - 1].Raw[$i].Fields[$name] end)
	else true end)
      end
     end)))
 ' "${file}" > /dev/null || return 1
}
