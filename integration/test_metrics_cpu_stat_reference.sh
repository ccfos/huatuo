#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# Exercise the E2E sampler and assertions with a cAdvisor read that spans a scrape.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_cpu_metrics.sh"
source "${ROOT_DIR}/integration/lib_cpu_reference.sh"
source "${ROOT_DIR}/integration/lib_cpu_stat.sh"

require_commands jq
readonly CPU_REFERENCE_URL=http://fixture
readonly CPU_STAT_FIXTURE="${HUATUO_BAMAI_TEST_TMPDIR}/cpu-stat"
mkdir -p "${CPU_STAT_FIXTURE}"

# cAdvisor reads 8000 ns before the scrape but timestamps it afterwards.
# Only the response changes on completion, never the captured counter.
cpu_reference_name() { echo /fixture; }
date() {
	if [[ ${1:-} == +%s.%N ]]; then
		echo 10
	else
		command date "$@"
	fi
}
curl() { cp "${CPU_STAT_FIXTURE}/${response}.json" "${@: -1}"; }
cpu_metrics_read() {
	cp "${work}/metrics.json" "$1"
	# Publish the new kernel counters atomically across the four workers.
	cp "${work}/closing.stat" "$1.stat"
	mv "$1.stat" "${work}/cpu.stat"
	response=late
}

assert_cpu_stat_sample_rejected() {
	local scenario=$1 filter=$2 reason=$3
	local file="${work}/${scenario}.json" log="${work}/${scenario}.log"
	jq "${filter}" "${work}/samples.json" > "${file}" || return 1
	if assert_cpu_stat_samples "${file}" true 2> "${log}"; then
		log_error "concurrent cpu_stat accepted ${scenario}: ${file}"
		return 1
	fi
	# A jq runtime error must not count as the expected rejection.
	assert_eq "$(< "${log}")" "cpu_stat: ${reason}" "${scenario} rejection" || return 1
}

exercise_cpu_stat_counters() (
	local version=$1 cpu_stat_wait=true response=opening name stale
	local work="${CPU_STAT_FIXTURE}/${version}"
	mkdir -p "${work}"
	case ${version} in
	v1)
		echo 100 > "${work}/cpuacct.usage"
		printf 'nr_throttled 3\nthrottled_time 11000\nnr_bursts 1\nburst_time 2000\nwait_sum 50\n'
		;;
	v2)
		touch "${work}/cpu.max"
		printf 'nr_throttled 3\nthrottled_usec 11\nnr_bursts 1\nburst_usec 2\nwait_sum 50\nusage_usec 100\n'
		;;
	limited)
		cpu_stat_wait=false
		touch "${work}/cpu.max"
		printf 'nr_throttled 3\nthrottled_usec 11\nusage_usec 100\n'
		;;
	esac > "${work}/closing.stat"
	sed 's/throttled_time 11000/throttled_time 8000/;s/throttled_usec 11/throttled_usec 8/' \
		"${work}/closing.stat" > "${work}/cpu.stat"

	jq -n --arg path "${work}" '[{ID:"fixture",Pod:"pod",Container:"worker",Namespace:"ns",CPUPath:$path,UsagePath:$path}]' \
		> "${work}/targets.json"
	jq -n --arg host "$(hostname)" --argjson wait "${cpu_stat_wait}" --slurpfile targets "${work}/targets.json" "${CPU_METRICS_JQ}"'
	 container_labels($targets[0][0]; $host) as $labels |
	 {nr_throttled:3, throttled_time:10000} +
	 (if $wait then {nr_bursts:1, burst_time:2000, wait_sum_percent:15} else {} end) |
	 with_entries(.key = "huatuo_bamai_cpu_stat_container_" + .key |
	   .value = {type:"GAUGE",help:"fixture",samples:[{labels:$labels,value:.value}]}) +
	 {huatuo_bamai_scrape_collector_success:{type:"GAUGE",samples:[{labels:{collector:"cpu_stat"},value:1}]}}
	' > "${work}/metrics.json"

	cpu_reference_concurrent stat "${work}/targets.json" "${work}/responses" 1 > "${work}/samples.json"
	assert_cpu_stat_samples "${work}/samples.json" true || fatal "${version}: invalid samples in ${work}/samples.json"
	jq -e --argjson full "${cpu_stat_wait}" '
	 (.Samples | length) == 4 and all(.Samples[];
	   .Before[0].Fields.throttled_time == 8000 and .Raw[0].Fields.throttled_time == 11000 and
	   (.Raw[0].Fields | if $full then .burst_time == 2000 and .nr_bursts == 1
	    else (has("nr_bursts") or has("burst_time") or has("wait_sum")) | not end))
	' "${work}/samples.json" > /dev/null || fatal "${version}: unexpected cpu.stat counters"

	# The old timestamp gate accepts this stale upper bound for a scrape at 10s.
	response=late
	cpu_reference_stats /fixture "${work}/late-cadvisor.json" "$(jq -r '.Samples[0].At' "${work}/samples.json")"
	stale=$(jq -er '.[-1].cpu.cfs.throttled_time' "${work}/late-cadvisor.json")
	assert_cpu_stat_sample_rejected stale ".Samples[0].Raw[0].Fields.throttled_time = ${stale}" \
		"throttled_time exceeds closing bound in response 0"
	assert_cpu_stat_sample_rejected missing-counter 'del(.Samples[0].Raw[0].Fields.throttled_time)' \
		"missing closing throttled_time in response 0"
	assert_cpu_stat_sample_rejected above-bound '.Samples[0].Families.huatuo_bamai_cpu_stat_container_throttled_time.samples[0].value = 11002' \
		"throttled_time exceeds closing bound in response 0"
	assert_cpu_stat_sample_rejected missing-response 'del(.Samples[1])' "expected 4 responses, got 3"
	assert_cpu_stat_sample_rejected empty empty "expected one sample document"
	jq '.Samples[0].Families.huatuo_bamai_cpu_stat_container_throttled_time.samples[0].value = 11001 |
	    .Samples[1].Families.huatuo_bamai_cpu_stat_container_throttled_time.samples[0].value = 7000' \
		"${work}/samples.json" > "${work}/cached.json"
	assert_cpu_stat_samples "${work}/cached.json" true || fatal "${version}: invalid cached samples in ${work}/cached.json"
	if [[ ${cpu_stat_wait} == true ]]; then
		for name in nr_throttled throttled_time nr_bursts burst_time wait_sum_percent; do
			assert_cpu_stat_sample_rejected "missing-${name}" "del(.Samples[1].Families.huatuo_bamai_cpu_stat_container_${name})" \
				"missing metric ${name} in response 1"
		done
	fi
)

jq -n '{"/fixture":[{timestamp:"1970-01-01T00:00:08Z"},
 {timestamp:"1970-01-01T00:00:09Z",cpu:{cfs:{throttled_periods:3,throttled_time:8000,bursts_periods:1,burst_time:2000}}}]}' \
	> "${CPU_STAT_FIXTURE}/opening.json"
jq '."/fixture"[-1].timestamp = "1970-01-01T00:00:10.125Z"' "${CPU_STAT_FIXTURE}/opening.json" > "${CPU_STAT_FIXTURE}/late.json"
exercise_cpu_stat_counters v1
exercise_cpu_stat_counters v2
exercise_cpu_stat_counters limited
