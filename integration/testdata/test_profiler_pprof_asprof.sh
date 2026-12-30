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

# Emit deterministic async-profiler output; assertions belong to the test script.
set -euo pipefail

pprof_action=$1
shift
pprof_output=""
while (($#)); do
	case $1 in
	-f)
		pprof_output=$2
		shift 2
		;;
	*)
		shift
		;;
	esac
done

if [[ ${pprof_action} == stop && -n ${pprof_output} ]]; then
	if [[ -n ${PPROF_FIXTURE_STOP_GATE:-} ]]; then
		printf '%s\n' "$$" > "${PPROF_FIXTURE_STOP_GATE}.ready"
		read -r < "${PPROF_FIXTURE_STOP_GATE}"
	fi
	if [[ ${PPROF_FIXTURE_EMPTY:-0} == 1 ]]; then
		: > "${pprof_output}"
		exit
	fi
	if [[ ${PPROF_FIXTURE_DEEP:-0} == 1 ]]; then
		pprof_stack=root
		{
			for ((pprof_index = 0; pprof_index < 10; pprof_index++)); do
				printf '%s;tail 1\n' "${pprof_stack}"
				pprof_stack+=';hot'
			done
			printf '%s;hot_leaf 1140\n%s;peer 50\n' "${pprof_stack}" "${pprof_stack}"
		} > "${pprof_output}"
		exit
	fi
	cat > "${pprof_output}" << 'SAMPLES'
shared 2
shared_[k] 3
shared;shared_[k] 5
SAMPLES
fi
