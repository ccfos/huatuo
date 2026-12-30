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

# Exercise result and diagnostic routing with a deterministic Java sampler.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"

readonly OUTPUT_PATHS_TOOLS="${HUATUO_BAMAI_TEST_TMPDIR}/tools"
require_commands java javac jq timeout mkfifo truncate

profiler_java_pid=""
output_paths_capture_pid=""
cleanup() {
	stop_by_pid "${output_paths_capture_pid}" 2 || true
	stop_by_pid "${profiler_java_pid}" 5 || true
}
trap cleanup EXIT

test_stderr_conflict() {
	local result=$1
	shift
	printf 'original diagnostic\n' > diagnostic.log
	if "${output_paths_command[@]}" --output-path "${result}" "$@" > capture.stdout 2>> diagnostic.log; then
		fatal "profiler accepted the same file for stderr and ${result}"
	fi
	[[ ! -s capture.stdout ]] || fatal "unexpected observations on stdout for ${result}"
	grep -Fxq 'original diagnostic' diagnostic.log || fatal "profiler truncated stderr for ${result}"
	grep -Fq 'same destination' diagnostic.log || fatal "unexpected rejection: $(< diagnostic.log)"
	if grep -Fq 'using profiler:' diagnostic.log; then
		fatal "capture started before checking ${result} against stderr"
	fi
	if grep -Fq '"started_unix_nano"' diagnostic.log; then
		fatal "profiler wrote a JSON window to stderr for ${result}"
	fi
}

assert_json_lines() {
	jq -Rne '[inputs | fromjson] | length > 0 and all(.[]; (.profile | type) == "object" and (.started_unix_nano | type) == "number" and .started_unix_nano > 0)' "$1" > /dev/null
}

test_late_file_conflict() {
	local mode=$1 log="${1}.log" result="${1}.json" gate="${1}.gate" err="${1}.err"
	local log_args=() gate_fd
	case ${mode} in
	rotation)
		truncate -s 1M "${log}"
		log_args=(--log-file "${log}" --log-size 1)
		;;
	stderr)
		err=${log}
		;;
	esac
	mkfifo "${gate}"
	exec {gate_fd}<> "${gate}"
	PPROF_FIXTURE_STOP_GATE="${PWD}/${gate}" "${output_paths_command[@]}" --output-path "${result}" "${log_args[@]}" > /dev/null 2>> "${err}" &
	output_paths_capture_pid=$!
	wait_until 10 0.1 test -s "${gate}.ready" || fatal "sampler did not reach ${gate}: $(< "${err}")"
	if [[ ${mode} == rotation ]]; then
		mv "${log}" "${result}"
		: > "${log}"
	else
		ln "${log}" "${result}"
	fi
	printf 'resume\n' >&"${gate_fd}"
	if wait "${output_paths_capture_pid}"; then
		fatal "profiler wrote JSON to its active ${mode} log"
	fi
	output_paths_capture_pid=""
	exec {gate_fd}>&-
	grep -Fq 'same destination' "${err}" || fatal "unexpected ${mode} error: $(< "${err}")"
	grep -Fq 'using profiler:' "${result}" || fatal "opening JSON output truncated the active ${mode} log"
}

cd "${HUATUO_BAMAI_TEST_TMPDIR}"
profiler_start_java_sampler_fixture "${OUTPUT_PATHS_TOOLS}"
output_paths_command=(timeout 30 "${ROOT_DIR}/_output/bin/profiler" --type cpu --language java --pid "${profiler_java_pid}"
	--tool-path "${OUTPUT_PATHS_TOOLS}" --duration 1 --freq 100 --aggr-interval 1 --log-level info --output-format json)

test_stderr_conflict diagnostic.log
ln diagnostic.log linked.json
test_stderr_conflict linked.json --log-file /dev/fd/2

if "${output_paths_command[@]}" --output-path - >> merged.log 2>&1; then
	fatal "profiler accepted stdout and stderr redirected to one result file"
fi
grep -Fq 'same destination' merged.log || fatal "unexpected stdout rejection: $(< merged.log)"

"${output_paths_command[@]}" --output-path /proc/self/fd/1 --log-file /dev/fd/2 > capture.stdout 2> capture.log
assert_json_lines capture.stdout || fatal "invalid profiling JSON lines on stdout: $(< capture.stdout)"
grep -Fq '[profiler]' capture.log || fatal "profiler diagnostics missing for stdout output"

"${output_paths_command[@]}" --output-path ./stderr --log-file /dev/fd/2 > capture.stdout 2> capture.log
[[ ! -s capture.stdout ]] || fatal "profiler wrote to stdout with --output-path ./stderr"
assert_json_lines ./stderr || fatal "invalid profiling JSON lines in ./stderr: $(< ./stderr)"
grep -Fq '[profiler]' capture.log || fatal "profiler diagnostics missing for ./stderr"

test_late_file_conflict stderr
test_late_file_conflict rotation
