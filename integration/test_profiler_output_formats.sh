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

# Exercise the built profiler from deterministic async-profiler output across
# the SVG, Speedscope, Chrome Trace, and terminal flame graph formatters. JVM sampling and symbolization
# are outside this output-contract test.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"

readonly OUTPUT_FORMATS_TOOL_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/tools"
readonly OUTPUT_FORMATS_CLASSES_DIR="${HUATUO_BAMAI_TEST_TMPDIR}/classes"
readonly OUTPUT_FORMATS_TARGET_LOG="${HUATUO_BAMAI_TEST_TMPDIR}/target.log"
readonly OUTPUT_FORMATS_TUI_REPORT="${HUATUO_BAMAI_TEST_TMPDIR}/profile.gob"
readonly OUTPUT_FORMATS_TUI_REPORT_LINK="${HUATUO_BAMAI_TEST_TMPDIR}/report-link.gob"

require_commands java javac jq python3 timeout script stty mkfifo truncate

target_pid=""
output_formats_stop_pid=""
cleanup() {
	profiler_pty_cleanup
	stop_by_pid "${output_formats_stop_pid}" 2 || true
	[[ -n ${target_pid} ]] && stop_by_pid "${target_pid}" 5 || true
}
trap cleanup EXIT

assert_flamegraph_frame() {
	local rows=$1 name=$2 samples=$3 percent=$4 x=$5 width=$6
	local prefix="${name} (${samples} samples, " actual expected
	actual=$(awk -F '\t' -v prefix="${prefix}" 'index($1, prefix) == 1' "${rows}")
	printf -v expected '%s%s%%)\t%s\t%s' "${prefix}" "${percent}" "${x}" "${width}"
	assert_eq "${actual}" "${expected}" "${rows}: SVG frame" \
		|| fatal "SVG frame is missing, duplicated, or has incorrect geometry: $(cat "${rows}")"
}

assert_flamegraph_geometry() {
	local output=$1 rows=$2
	# XML parsing only extracts observable attributes; Shell owns the assertions.
	if ! python3 - "${output}" > "${rows}" << 'PY'; then
import sys
import xml.etree.ElementTree as ET

root = ET.parse(sys.argv[1]).getroot()
ns = {"svg": "http://www.w3.org/2000/svg"}
for group in root.findall("svg:g", ns):
    title = group.find("svg:title", ns)
    rect = group.find("svg:rect", ns)
    if title is not None and rect is not None:
        print(title.text, rect.get("x"), rect.get("width"), sep="\t")
PY
		fatal "cannot parse profiler SVG: ${output}"
	fi

	# At 100 Hz, the provider converts each input sample to 10,000,000 ns.
	assert_flamegraph_frame "${rows}" shared 70000000 70.00 10.0 826.0
	assert_flamegraph_frame "${rows}" 'shared_[k]' 50000000 50.00 10.0 590.0
	assert_flamegraph_frame "${rows}" 'shared_[k]' 30000000 30.00 836.0 354.0
	log_info "${output}: parent=70%/826px, child=50%/590px, self=20%/236px"
}

assert_speedscope_output() {
	local output=$1
	jq -e '
		.["$schema"] == "https://www.speedscope.app/file-format-schema.json"
		and .exporter == "huatuo-profiler"
		and (.profiles | length) == 1
		and .profiles[0].type == "sampled"
		and .profiles[0].unit == "nanoseconds"
		and .profiles[0].endValue == 100000000
		and ((.profiles[0].weights | add) == 100000000)
		and ((.profiles[0].weights | sort) == [20000000, 30000000, 50000000])
		and ([.shared.frames[].name] | index("shared") != null)
		and ([.shared.frames[].name] | index("shared_[k]") != null)
	' "${output}" > /dev/null \
		|| fatal "unexpected Speedscope output: $(cat "${output}")"
}

assert_chrometrace_output() {
	local output=$1
	jq -e '
		[.traceEvents[] | select(.ph == "M" and .name == "thread_name")] | length == 1
	' "${output}" > /dev/null \
		|| fatal "Chrome Trace metadata is missing: $(cat "${output}")"
	jq -e '
		[.traceEvents[] | select(.ph == "X" and (.name == "shared" or .name == "shared_[k]"))] as $events
		| ($events | length) == 4
			and ([$events[].dur] | sort) == [20000, 30000, 50000, 50000]
			and ([$events[] | .ts + .dur] | max) == 100000
	' "${output}" > /dev/null \
		|| fatal "unexpected Chrome Trace output: $(cat "${output}")"
}

finish_flamegraph_tui() {
	profiler_pty_wait "$@"
	assert_profiler_pty_restored "${profiler_pty_prefix}" \
		|| fatal "profiler TUI did not restore the terminal: $(tail -n 30 "${profiler_pty_prefix}.raw")"
	sed -E $'s/\033\\[[0-?]*[ -/]*[@-~]//g' "${profiler_pty_prefix}.raw" > "${profiler_pty_prefix}.log"
	assert_log_has_no_failure "${profiler_pty_prefix}.log" "profiler TUI"
}

assert_flamegraph_tui_samples() {
	grep -Fq 'shared' "${profiler_pty_prefix}.log" \
		&& grep -Fq 'value: 100000000 ' "${profiler_pty_prefix}.log"
}

mkdir -p "${OUTPUT_FORMATS_TOOL_DIR}/bin" "${OUTPUT_FORMATS_TOOL_DIR}/lib" "${OUTPUT_FORMATS_CLASSES_DIR}"
install -m 755 "${ROOT_DIR}/integration/testdata/test_profiler_pprof_asprof.sh" "${OUTPUT_FORMATS_TOOL_DIR}/bin/asprof"
# The sampler fixture does not load an agent, but the provider requires its file.
printf 'fixture agent\n' > "${OUTPUT_FORMATS_TOOL_DIR}/lib/libasyncProfiler.so"
javac -d "${OUTPUT_FORMATS_CLASSES_DIR}" "${ROOT_DIR}/integration/testdata/TestProfilerJavaMultiPID.java"

java -cp "${OUTPUT_FORMATS_CLASSES_DIR}" TestProfilerJavaMultiPID alpha \
	> "${OUTPUT_FORMATS_TARGET_LOG}" 2>&1 &
target_pid=$!
wait_until 30 1 grep -qx ready "${OUTPUT_FORMATS_TARGET_LOG}" \
	|| fatal "JVM fixture did not become ready: $(cat "${OUTPUT_FORMATS_TARGET_LOG}")"

for flamegraph_format in svg flamegraph; do
	flamegraph_output="${HUATUO_BAMAI_TEST_TMPDIR}/${flamegraph_format}.svg"
	flamegraph_log="${HUATUO_BAMAI_TEST_TMPDIR}/${flamegraph_format}.log"
	if ! timeout 30 "${ROOT_DIR}/_output/bin/profiler" \
		--type cpu --language java --pid "${target_pid}" \
		--tool-path "${OUTPUT_FORMATS_TOOL_DIR}" --duration 1 --freq 100 --aggr-interval 1 \
		--output-format "${flamegraph_format}" --output-path "${flamegraph_output}" \
		> "${flamegraph_log}" 2>&1; then
		fatal "profiler ${flamegraph_format} failed: $(cat "${flamegraph_log}")"
	fi
	assert_flamegraph_geometry "${flamegraph_output}" "${HUATUO_BAMAI_TEST_TMPDIR}/${flamegraph_format}.tsv"
	assert_log_has_no_failure "${flamegraph_log}" "profiler ${flamegraph_format}"
done

for output_format in speedscope chrometrace; do
	extension=json
	output="${HUATUO_BAMAI_TEST_TMPDIR}/${output_format}.${extension}"
	output_log="${HUATUO_BAMAI_TEST_TMPDIR}/${output_format}.log"
	if ! timeout 30 "${ROOT_DIR}/_output/bin/profiler" \
		--type cpu --language java --pid "${target_pid}" \
		--tool-path "${OUTPUT_FORMATS_TOOL_DIR}" --duration 1 --freq 100 --aggr-interval 1 \
		--output-format "${output_format}" --output-path "${output}" \
		> "${output_log}" 2>&1; then
		fatal "profiler ${output_format} failed: $(cat "${output_log}")"
	fi
	"assert_${output_format}_output" "${output}"
	assert_log_has_no_failure "${output_log}" "profiler ${output_format}"
done

rejected_output="${HUATUO_BAMAI_TEST_TMPDIR}/memory-chrometrace.json"
rejected_log="${HUATUO_BAMAI_TEST_TMPDIR}/memory-chrometrace.log"
if "${ROOT_DIR}/_output/bin/profiler" \
	--type memory --language c --pid "$$" --memory-mode physical_alloc \
	--output-format chrometrace --output-path "${rejected_output}" \
	> "${rejected_log}" 2>&1; then
	fatal "profiler accepted --type=memory with --output-format=chrometrace"
fi
grep -Fq -- "--output-format=chrometrace needs a time-based profile" "${rejected_log}" \
	|| fatal "unexpected memory/chrometrace rejection: $(cat "${rejected_log}")"
[[ ! -e ${rejected_output} ]] \
	|| fatal "rejected memory/chrometrace run created ${rejected_output}"

capture_args=(
	--type cpu --language java --pid "${target_pid}"
	--tool-path "${OUTPUT_FORMATS_TOOL_DIR}"
	--freq 100 --aggr-interval 1 --log-level info
)
# Pause the sampler after logger rotation and before the JSON formatter opens its file.
rotation_log="${HUATUO_BAMAI_TEST_TMPDIR}/rotating.log"
rotation_result="${HUATUO_BAMAI_TEST_TMPDIR}/rotating.json"
rotation_gate="${HUATUO_BAMAI_TEST_TMPDIR}/rotate-stop"
rotation_err="${HUATUO_BAMAI_TEST_TMPDIR}/rotate.stderr"
truncate -s 1M "${rotation_log}"
mkfifo "${rotation_gate}"
exec {rotation_fd}<> "${rotation_gate}"
PPROF_FIXTURE_STOP_GATE="${rotation_gate}" timeout 20 "${ROOT_DIR}/_output/bin/profiler" "${capture_args[@]}" \
	--duration 1 --log-file "${rotation_log}" --log-size 1 --output-format json --output-path "${rotation_result}" \
	> /dev/null 2> "${rotation_err}" &
output_formats_stop_pid=$!
wait_until 10 0.1 test -s "${rotation_gate}.ready" || fatal "sampler did not reach the rotation fixture: $(< "${rotation_err}")"
mv "${rotation_log}" "${rotation_result}"
: > "${rotation_log}"
printf 'resume\n' >&"${rotation_fd}"
if wait "${output_formats_stop_pid}"; then
	fatal "profiler wrote JSON to its active diagnostic log"
fi
output_formats_stop_pid=""
exec {rotation_fd}>&-
grep -Fq 'same destination' "${rotation_err}" || fatal "unexpected rotation error: $(< "${rotation_err}")"
grep -Fq 'using profiler:' "${rotation_result}" || fatal "opening JSON output truncated the diagnostic log"

: > "${OUTPUT_FORMATS_TUI_REPORT}"
ln -s profile.gob "${OUTPUT_FORMATS_TUI_REPORT_LINK}"
profiler_pty_start "${HUATUO_BAMAI_TEST_TMPDIR}/tui" "${ROOT_DIR}/_output/bin/profiler" "${capture_args[@]}" --output-format tui --duration 1 --output-path "${OUTPUT_FORMATS_TUI_REPORT_LINK}"
wait_until 10 0.1 grep -q 'HUATUO tui flamegraph' "${profiler_pty_prefix}.raw" \
	|| fatal "profiler did not open the terminal viewer: $(cat "${profiler_pty_prefix}.raw")"
[[ -L ${OUTPUT_FORMATS_TUI_REPORT_LINK} && -s ${OUTPUT_FORMATS_TUI_REPORT} ]] \
	|| fatal "profiler did not preserve the report link and update its target before viewing"
grep -Fq "Saved profiling report to ${OUTPUT_FORMATS_TUI_REPORT}" "${profiler_pty_prefix}.raw" \
	|| fatal "profiler did not print the report path"
printf v >&"${profiler_pty_input_fd}"
wait_until 5 0.1 grep -q 'view: all frames' "${profiler_pty_prefix}.raw" \
	|| fatal "profiler TUI did not expose the all-frames view"
printf '\033' >&"${profiler_pty_input_fd}"
finish_flamegraph_tui
assert_flamegraph_tui_samples || fatal "profiler TUI lost fixture frames or sample weight"
[[ -s ${OUTPUT_FORMATS_TUI_REPORT} ]] || fatal "profiler report missing after Esc"

profiler_pty_start "${HUATUO_BAMAI_TEST_TMPDIR}/tui-replay" "${ROOT_DIR}/_output/bin/profiler" --tui-open "${OUTPUT_FORMATS_TUI_REPORT_LINK}"
wait_until 10 0.1 grep -q 'HUATUO tui flamegraph' "${profiler_pty_prefix}.raw" \
	|| fatal "profiler did not replay the saved TUI report: $(cat "${profiler_pty_prefix}.raw")"
printf q >&"${profiler_pty_input_fd}"
finish_flamegraph_tui
assert_flamegraph_tui_samples || fatal "profiler TUI lost fixture frames or sample weight"

# A sampling stop must preserve final samples and later permit external TUI exit.
for exit_signal in INT TERM HUP QUIT; do
	profiler_pty_start "${HUATUO_BAMAI_TEST_TMPDIR}/tui-exit-${exit_signal}" "${ROOT_DIR}/_output/bin/profiler" "${capture_args[@]}" --output-format tui --duration 60
	wait_until 10 0.1 grep -q 'data reading loop started' "${profiler_pty_prefix}.raw" \
		|| fatal "profiler collection did not become ready: $(cat "${profiler_pty_prefix}.raw")"
	kill -INT "${profiler_pty_pid}"
	wait_until 10 0.1 grep -q 'HUATUO tui flamegraph' "${profiler_pty_prefix}.raw" \
		|| fatal "SIGINT did not publish the final TUI: $(cat "${profiler_pty_prefix}.raw")"
	kill "-${exit_signal}" "${profiler_pty_pid}"
	if [[ ${exit_signal} == TERM ]]; then
		finish_flamegraph_tui
	else
		finish_flamegraph_tui 1
		grep -Fq 'Error: context canceled' "${profiler_pty_prefix}.log" \
			|| fatal "SIG${exit_signal} did not cancel the TUI: $(cat "${profiler_pty_prefix}.log")"
	fi
	assert_flamegraph_tui_samples || fatal "profiler TUI lost fixture frames or sample weight"
done

readonly OUTPUT_FORMATS_EXISTING_REPORT="${HUATUO_BAMAI_TEST_TMPDIR}/existing.gob"
cp "${OUTPUT_FORMATS_TUI_REPORT}" "${OUTPUT_FORMATS_EXISTING_REPORT}"
readonly OUTPUT_FORMATS_EMPTY_REPORT="${HUATUO_BAMAI_TEST_TMPDIR}/empty.gob"
for empty_report in "${OUTPUT_FORMATS_EMPTY_REPORT}" "${OUTPUT_FORMATS_TUI_REPORT_LINK}"; do
	PPROF_FIXTURE_EMPTY=1 profiler_pty_start "${HUATUO_BAMAI_TEST_TMPDIR}/tui-empty-${empty_report##*/}" "${ROOT_DIR}/_output/bin/profiler" "${capture_args[@]}" --output-format tui --duration 1 --output-path "${empty_report}"
	profiler_pty_wait
	grep -Fq 'No displayable profiling samples' "${profiler_pty_prefix}.raw" || fatal "profiler did not report empty TUI capture: $(cat "${profiler_pty_prefix}.raw")"
	if grep -Fq 'HUATUO tui flamegraph' "${profiler_pty_prefix}.raw"; then
		fatal "profiler opened the viewer for an empty capture"
	fi
	cmp -s "${profiler_pty_prefix}.before" "${profiler_pty_prefix}.after" || fatal "empty capture changed terminal settings"
done
[[ ! -e ${OUTPUT_FORMATS_EMPTY_REPORT} ]] || fatal "empty capture created a report"
[[ -L ${OUTPUT_FORMATS_TUI_REPORT_LINK} ]] || fatal "empty capture replaced the report link"
cmp -s "${OUTPUT_FORMATS_TUI_REPORT}" "${OUTPUT_FORMATS_EXISTING_REPORT}" || fatal "empty capture replaced the previous report"

# A second signal must cancel the sampler's blocked finalization and release it.
for output_format in json tui; do
	stop_gate="${HUATUO_BAMAI_TEST_TMPDIR}/${output_format}-asprof-stop"
	abort_output="${HUATUO_BAMAI_TEST_TMPDIR}/${output_format}-abort-output"
	cp "${OUTPUT_FORMATS_EXISTING_REPORT}" "${abort_output}"
	mkfifo "${stop_gate}"
	PPROF_FIXTURE_STOP_GATE="${stop_gate}" profiler_pty_start "${HUATUO_BAMAI_TEST_TMPDIR}/${output_format}-abort-finalization" "${ROOT_DIR}/_output/bin/profiler" "${capture_args[@]}" --output-format "${output_format}" --duration 60 --output-path "${abort_output}"
	wait_until 10 0.1 grep -Fq 'data reading loop started' "${profiler_pty_prefix}.raw" || fatal "profiler collection did not become ready: $(cat "${profiler_pty_prefix}.raw")"
	kill -INT "${profiler_pty_pid}"
	wait_until 10 0.1 test -s "${stop_gate}.ready" || fatal "profiler did not start finalization after SIGINT: $(cat "${profiler_pty_prefix}.raw")"
	read -r output_formats_stop_pid < "${stop_gate}.ready"
	kill -TERM "${profiler_pty_pid}"
	profiler_pty_wait 1
	wait_until 5 0.1 process_exited "${output_formats_stop_pid}" || fatal "profiler did not release the sampler after SIGTERM"
	output_formats_stop_pid=""
	grep -Fq 'profiling capture received SIGTERM' "${profiler_pty_prefix}.raw" || fatal "SIGTERM did not cancel finalization: $(cat "${profiler_pty_prefix}.raw")"
	if grep -Fq 'HUATUO tui flamegraph' "${profiler_pty_prefix}.raw"; then
		fatal "profiler opened the viewer after finalization was canceled"
	fi
	cmp -s "${OUTPUT_FORMATS_EXISTING_REPORT}" "${abort_output}" || fatal "canceled finalization replaced the previous ${output_format} report"
done

# Appendix: regression fixed by https://github.com/ccfos/huatuo/pull/1457
# The reused sampler emits:
#   shared 2
#   shared_[k] 3
#   shared;shared_[k] 5
# Of 10 samples, shared includes 7: 2 self samples and 5 in its child.
# With DefaultStyle, usable width is 1200 - 2*10 = 1180 px.
#
# Frame                   | Before PR 1457    | After PR 1457
# ----------------------- | ----------------- | -----------------
# shared                  | 70.00% / 826.0 px | 70.00% / 826.0 px
# shared -> shared_[k]    | 70.00% / 826.0 px | 50.00% / 590.0 px
# independent shared_[k]  | 30.00% / 354.0 px | 30.00% / 354.0 px
#
# The old per-level normalization hides shared's 236 px of self samples.
# The global denominator preserves that gap and agrees with the sample weights.
# The PR's main;foo;bar 60 / main;foo 5 / main;baz 35 example has the same
# failure: bar changes from 65.00% / 767.0 px to 60.00% / 708.0 px.
