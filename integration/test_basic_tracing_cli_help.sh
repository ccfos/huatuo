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

set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"

require_commands timeout

for tracing_tool in dropwatch tcpshark iotracing sched-blame; do
	bpf_tool_setup "${tracing_tool}"
	for tracing_arg in help h --help -h; do
		timeout 5 "${TOOL_BIN}" "${tracing_arg}" > "${TOOL_OUT}" 2> "${TOOL_ERR}" || fatal "${tracing_tool} ${tracing_arg}: $(< "${TOOL_ERR}")"
		grep -q '^USAGE:' "${TOOL_OUT}" && grep -Fq "${tracing_tool}" "${TOOL_OUT}" || fatal "${tracing_tool} ${tracing_arg} omitted usage"
	done
	for flag in output-format output-path output-sync-mode; do
		grep -Fq -- "--${flag}" "${TOOL_OUT}" || fatal "${tracing_tool} omitted --${flag}"
	done
	if timeout 5 "${TOOL_BIN}" --duration 3 help > "${TOOL_OUT}" 2> "${TOOL_ERR}"; then
		fatal "${tracing_tool} accepted a positional argument after --duration 3"
	fi
	grep -Eq 'unexpected positional argument .*help' "${TOOL_ERR}" || fatal "${tracing_tool}: $(< "${TOOL_ERR}")"
	for format in json stream; do
		if timeout 5 "${TOOL_BIN}" --output-format "${format}" --output-path stderr > "${TOOL_OUT}" 2> "${TOOL_ERR}"; then
			fatal "${tracing_tool} accepted stderr for ${format} output"
		fi
		[[ ! -s ${TOOL_OUT} ]] && grep -Fq 'reserved for diagnostics' "${TOOL_ERR}" || fatal "${tracing_tool}: $(< "${TOOL_ERR}")"
	done
	if [[ ${tracing_tool} == iotracing ]]; then
		for format in text json; do
			if timeout 5 "${TOOL_BIN}" --output-format "${format}" --tracer-task-id d0000000000000000010 > "${TOOL_OUT}" 2> "${TOOL_ERR}"; then
				fatal "iotracing accepted --tracer-task-id for ${format} output"
			fi
			grep -Fq -- '--tracer-task-id requires --output-format stream' "${TOOL_ERR}" || fatal "iotracing: $(< "${TOOL_ERR}")"
		done
	fi
done

error_log="${HUATUO_BAMAI_TEST_TMPDIR}/task-id.err"
for tool in dropwatch tcpshark iotracing sched-blame profiler irqtracing; do
	for id in '*' all All '$__all' ' ' 'nightly#12' 00000000000000000000 d0000000000000000011; do
		if timeout 5 "${ROOT_DIR}/_output/bin/$tool" --output-format stream --output-path unused.sock --tracer-task-id "$id" > "$error_log" 2>&1; then
			fatal "$tool accepted invalid --tracer-task-id"
		fi
		grep -Fq -- '--tracer-task-id: must be a non-zero 20-character XID' "$error_log" \
			|| fatal "$tool: $(< "$error_log")"
	done
done
