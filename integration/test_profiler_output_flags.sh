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

assert_output_flags_rejected() {
	local expected=$1
	shift
	local result="${HUATUO_BAMAI_TEST_TMPDIR}/output-flags.log"
	if "${output_flags_command[@]}" "$@" > "${result}" 2>&1; then
		fatal "expected output validation failure for ${output_flags_command[*]} $*"
	fi
	grep -qF -- "${expected}" "${result}" \
		|| fatal "expected '${expected}' for ${output_flags_command[*]} $*: $(cat "${result}")"
}

for output_flags_tool in profiler irqtracing; do
	output_flags_command=("${ROOT_DIR}/_output/bin/${output_flags_tool}")
	if [[ "${output_flags_tool}" == profiler ]]; then
		output_flags_command+=(--type cpu --language c --pid "$$")
		mkdir -p "${HUATUO_BAMAI_TEST_TMPDIR}/real/child"
		ln -s real/child "${HUATUO_BAMAI_TEST_TMPDIR}/alias"
		assert_output_flags_rejected 'same destination' --output-format json \
			--output-path "${HUATUO_BAMAI_TEST_TMPDIR}/alias/../capture" \
			--log-file "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		ln -s real/capture "${HUATUO_BAMAI_TEST_TMPDIR}/capture-link"
		assert_output_flags_rejected 'broken symlink' --output-format json \
			--output-path "${HUATUO_BAMAI_TEST_TMPDIR}/missing/../capture-link" \
			--log-file "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		[[ ! -e ${HUATUO_BAMAI_TEST_TMPDIR}/real/capture ]] || fatal "validation created the log file"
		echo 'existing diagnostic' > "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		assert_output_flags_rejected 'same destination' --output-format json \
			--output-path "${HUATUO_BAMAI_TEST_TMPDIR}/missing/../capture-link" \
			--log-file "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture"
		[[ $(< "${HUATUO_BAMAI_TEST_TMPDIR}/real/capture") == 'existing diagnostic' ]] || fatal "validation overwrote the log"
	else
		output_flags_command+=(--bpf-path unused.o)
		for format in speedscope chrometrace; do
			assert_output_flags_rejected 'unsupported output format' --output-format "${format}"
		done
	fi
	assert_output_flags_rejected 'requires --output-path' --output-format stream
	assert_output_flags_rejected 'requires --output-format stream' --output-sync-mode async
	assert_output_flags_rejected 'profiling stream requires --output-sync-mode sync' \
		--output-format stream --output-path unused.sock --output-sync-mode async
	assert_output_flags_rejected 'must not be empty' --output-format collapsed --output-path ''
	assert_output_flags_rejected 'must not be empty' --output-format tui --output-path ''
	assert_output_flags_rejected 'tui output requires terminal' --output-format tui
	for tui_path in stdout - "${HUATUO_BAMAI_TEST_TMPDIR}/profile.gob"; do
		assert_output_flags_rejected 'tui output requires terminal' --output-format tui --output-path "${tui_path}"
	done
	assert_output_flags_rejected 'flag provided but not defined' --output-storage unused.sock
	assert_output_flags_rejected 'flag provided but not defined' --output collapsed
	assert_output_flags_rejected 'unsupported output format' --output-format pprof --output-path profile
	assert_output_flags_rejected 'unsupported output format' --output-format remote --output-path unused.sock --tracer-task-id d0000000000000000010
done
