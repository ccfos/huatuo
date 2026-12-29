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
	if timeout 5 "${TOOL_BIN}" --duration 3 help > "${TOOL_OUT}" 2> "${TOOL_ERR}"; then
		fatal "${tracing_tool} accepted a positional argument after --duration 3"
	fi
	grep -Eq 'unexpected positional argument .*help' "${TOOL_ERR}" || fatal "${tracing_tool}: $(< "${TOOL_ERR}")"
done
