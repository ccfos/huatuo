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

# Verify output flags fail before either command starts collection.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"

require_commands timeout

test_flag_rejection() {
	local expected=$1
	shift
	local stdout="${HUATUO_BAMAI_TEST_TMPDIR}/output-flags.stdout" stderr="${HUATUO_BAMAI_TEST_TMPDIR}/output-flags.stderr" status=0
	timeout 5 "${output_flags_command[@]}" "$@" > "${stdout}" 2> "${stderr}" || status=$?
	[[ ${status} == 1 ]] || fatal "expected rejection for ${output_flags_command[*]} $*, exit=${status}: $(< "${stderr}")"
	grep -Fq -- "${expected}" "${stderr}" || fatal "expected '${expected}' on stderr: $(< "${stderr}")"
	if [[ ${expected} == 'flag provided but not defined' ]]; then
		grep -Fq 'Incorrect Usage:' "${stdout}" || fatal "missing CLI usage: $(< "${stdout}")"
	else
		[[ ! -s ${stdout} ]] || fatal "validation wrote to stdout: $(< "${stdout}")"
	fi
}

for output_flags_tool in profiler irqtracing; do
	output_flags_command=("${ROOT_DIR}/_output/bin/${output_flags_tool}")
	if [[ "${output_flags_tool}" == profiler ]]; then
		output_flags_command+=(--type cpu --language c --pid "$$")
		mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}/real/child"
		ln -s real/child "${HUATUO_BAMAI_TEST_TMPDIR}/alias"
		test_flag_rejection 'same destination' --output-format json \
			--output-path "${HUATUO_BAMAI_TEST_TMPDIR}/alias/../capture" \
			--log-file "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		ln -s real/capture "${HUATUO_BAMAI_TEST_TMPDIR}/capture-link"
		test_flag_rejection 'broken symlink' --output-format json \
			--output-path "${HUATUO_BAMAI_TEST_TMPDIR}/missing/../capture-link" \
			--log-file "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		[[ ! -e ${HUATUO_BAMAI_TEST_TMPDIR}/real/capture ]] || fatal "validation created the log file"
		echo 'existing diagnostic' > "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		test_flag_rejection 'same destination' --output-format json \
			--output-path "${HUATUO_BAMAI_TEST_TMPDIR}/missing/../capture-link" \
			--log-file "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		[[ $(< "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture") == 'existing diagnostic' ]] || fatal "validation overwrote the log"
	else
		output_flags_command+=(--bpf-path unused.o)
		for format in speedscope chrometrace; do
			test_flag_rejection 'unsupported output format' --output-format "${format}"
		done
	fi
	test_flag_rejection 'requires --output-path' --output-format stream
	for path in stdout - /dev/stdout /dev/fd/1 /proc/self/fd/1; do
		test_flag_rejection 'requires --output-path' --output-format stream --output-path "${path}"
	done
	for path in stderr /dev/stderr /dev/fd/2 /proc/self/fd/2; do
		test_flag_rejection 'reserved for diagnostics' --output-format json --output-path "${path}"
		test_flag_rejection 'reserved for diagnostics' --output-format stream --output-path "${path}"
		if [[ ${output_flags_tool} == profiler ]]; then
			test_flag_rejection '--log-size applies only' --log-file "${path}" --log-size 0
		fi
	done
	test_flag_rejection 'requires --output-format stream' --output-sync-mode async
	test_flag_rejection 'profiling stream requires --output-sync-mode sync' \
		--output-format stream --output-path unused.sock --output-sync-mode async
	test_flag_rejection 'must not be empty' --output-format collapsed --output-path ''
	test_flag_rejection 'must not be empty' --output-format tui --output-path ''
	test_flag_rejection 'tui output requires terminal' --output-format tui
	for tui_path in stdout - "${HUATUO_BAMAI_TEST_TMPDIR}/profile.gob"; do
		test_flag_rejection 'tui output requires terminal' --output-format tui --output-path "${tui_path}"
	done
	test_flag_rejection 'flag provided but not defined' --output-storage unused.sock
	test_flag_rejection 'flag provided but not defined' --output collapsed
	test_flag_rejection 'unsupported output format' --output-format pprof --output-path profile
	test_flag_rejection 'unsupported output format' --output-format remote --output-path unused.sock --tracer-task-id d0000000000000000010
done
