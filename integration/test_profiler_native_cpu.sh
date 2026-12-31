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

# Check folded symbols, C code with and without DWARF, and stripped Go code.
# JSON stores each sampled stack as leaf-first location IDs.

set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_profiler.sh"

require_native_pid_profiling

require_readable /sys/kernel/btf/vmlinux

# --- preconditions -----------------------------------------------------------

bpf_tool_setup profiler native_oncpu_profiler profiler-callchain
readonly CALLCHAIN_SOURCE="${ROOT_DIR}/integration/testdata/test_profiler_callchain.user.c"
readonly CALLCHAIN_GO_SOURCE="${ROOT_DIR}/integration/testdata/test_profiling_workload.go"

require_readable /proc/sys/kernel/perf_event_paranoid
CALLCHAIN_PARANOID=$(< /proc/sys/kernel/perf_event_paranoid)
readonly CALLCHAIN_PARANOID
if ((CALLCHAIN_PARANOID > 2)); then
	# Privileged profilers can still sample when unprivileged perf is disabled.
	require_commands awk
	callchain_caps=$(awk '$1 == "CapEff:" { print $2 }' "/proc/$$/status")
	[[ ${callchain_caps} =~ ^[0-9a-fA-F]+$ ]] || fatal "cannot read effective capabilities"
	readonly CALLCHAIN_SYS_ADMIN=$((1 << 21))
	readonly CALLCHAIN_PERFMON_BPF=$(((1 << 38) | (1 << 39)))
	((16#${callchain_caps} & CALLCHAIN_SYS_ADMIN)) \
		|| (((16#${callchain_caps} & CALLCHAIN_PERFMON_BPF) == CALLCHAIN_PERFMON_BPF)) \
		|| skip "kernel.perf_event_paranoid=${CALLCHAIN_PARANOID} requires CAP_SYS_ADMIN or both CAP_PERFMON and CAP_BPF"
fi

readonly CALLCHAIN_DIR="${TOOL_WORK_DIR}"
readonly CALLCHAIN_FOLDED="${CALLCHAIN_DIR}/callchain"
readonly CALLCHAIN_INLINE="${CALLCHAIN_DIR}/inline"
readonly CALLCHAIN_STRIPPED="${CALLCHAIN_DIR}/no-debug"
readonly CALLCHAIN_GO="${CALLCHAIN_DIR}/go-stripped"

callchain_pid=""
cleanup() {
	if [[ -n ${callchain_pid} ]]; then
		stop_by_pid "${callchain_pid}" 5
		wait "${callchain_pid}" || true
		callchain_pid=""
	fi
}
trap cleanup EXIT

profile_callchain() {
	local language=$1 binary=$2 format=$3 path=$4
	shift 4
	"${binary}" > "${binary}.out" 2> "${binary}.err" &
	callchain_pid=$!
	kill -0 "${callchain_pid}" 2> /dev/null || fatal "fixture exited: $(< "${binary}.err")"

	log_info "profiling ${binary} pid=${callchain_pid} for 10s at 99 Hz"
	if ! "${TOOL_BIN}" --type cpu --language "${language}" --pid "${callchain_pid}" \
		--duration 10 --freq 99 --aggr-interval 5 \
		--output-format "${format}" --output-path "${path}" "$@" \
		> "${binary}.profiler.out" 2> "${binary}.profiler.err"; then
		fatal "profiler failed for ${binary}: $(< "${binary}.profiler.err")"
	fi
}

assert_callchain_locations() {
	local profile=$1 expected=$2
	# IDs are local to one window. A loss-only window has no sample dictionaries.
	jq -sce --arg pid "${callchain_pid}" --argjson expected "${expected}" '
		def nonnegative_integer: type == "number" and . >= 0 and . == floor;
		def id_key:
			if nonnegative_integer and . > 0 then tostring
			else error("invalid profile ID \(.)") end;
		def optional_array($key):
			if type != "object" then error("expected object containing \($key)")
			elif has($key) | not then []
			elif .[$key] | type == "array" then .[$key]
			else error("expected array for \($key)") end;
		($expected[0][1] == "") as $fallback
		| .[]
		| select((.profile.sample | length) > 0 or (any(.dropped_samples[]?; . > 0) | not))
		| .profile as $p
		| def string_at($id):
			if ($id | nonnegative_integer) and ($p.string_table[$id] | type == "string")
			then $p.string_table[$id] else error("invalid string ID \($id)") end;
		($p | optional_array("function") | map({key:(.id | id_key), value:.}) | from_entries) as $functions
		| ($p | optional_array("location") | map({key:(.id | id_key), value:.line}) | from_entries) as $locations
		| $p.sample[] | optional_array("location_id") as $ids
		| select(($ids | length) > 0 and any(.value[]; type == "number" and . > 0))
		| select(any(.label[]; string_at(.key) == "pid" and string_at(.str) == $pid))
		| [$ids[] | ($locations[id_key] // error("unknown location ID \(.)"))[]
			| ($functions[.function_id | id_key] // error("unknown function ID \(.function_id)")) as $f
			| string_at(if $f | has("filename") then $f.filename else 0 end) as $file
			| (if has("line") then .line else 0 end) as $line
			| if ($line | nonnegative_integer) then
				[string_at($f.name), (if $fallback then $file else $file | split("/") | last end), $line]
			  else error("invalid source line \($line)") end]
		| if $fallback and any(.[]; .[0] == "hot_loop" or
			((.[0] == "f3" or .[0] == "f2" or .[0] == "f1" or .[0] == "main") and .[1:] != ["",0]))
			then error("unexpected source information in symbol-only stack \(.)") else . end
		| select(.[:($expected | length)] == $expected)
	' "${profile}" > "${profile}.matches" || return 1
	log_info "matched stack: $(head -1 "${profile}.matches")"
}

compile_user_fixture "${CALLCHAIN_SOURCE}" "${CALLCHAIN_FOLDED}"
profile_callchain c "${CALLCHAIN_FOLDED}" collapsed "${CALLCHAIN_DIR}"
assert_folded_stack present ';f1;f2;f3 [0-9]+$' "${CALLCHAIN_DIR}"/perf_*.folded \
	|| fatal "expected f1->f2->f3 chain in ${CALLCHAIN_DIR}/perf_*.folded"
cleanup

require_commands jq objcopy uname
compile_user_fixture "${CALLCHAIN_SOURCE}" "${CALLCHAIN_INLINE}" -DPROFILE_INLINE -gdwarf-4
# A local Build ID match would restore the debug information we want to omit.
objcopy --strip-debug --remove-section=.note.gnu.build-id "${CALLCHAIN_INLINE}" "${CALLCHAIN_STRIPPED}"
readonly CALLCHAIN_FALLBACK='[["f3","",0],["f2","",0],["f1","",0]]'

# Derive call sites from the fixture itself so edits above the loop do not
# invalidate the expected lines. A return address on the next line must fail.
callchain_expected=$(jq -Rn --arg file "${CALLCHAIN_SOURCE##*/}" '
	[inputs | sub("^[[:space:]]+"; "")] as $source
	| def frame($name; $statement):
		[$name, $file, (($source | index([$statement]) // error($statement)) + 1)];
	[frame("hot_loop"; "acc += i * 2654435761UL;"),
	 frame("f3"; "hot_loop(iters);"),
	 frame("f2"; "f3(iters);"),
	 frame("f1"; "f2(iters);")]
' < "${CALLCHAIN_SOURCE}")
if [[ $(uname -m) != x86_64 ]]; then
	log_info "native DWARF requires x86_64; checking symbol fallback for both binaries"
	callchain_expected=${CALLCHAIN_FALLBACK}
fi
profile_callchain c "${CALLCHAIN_INLINE}" json "${CALLCHAIN_INLINE}.json"
assert_callchain_locations "${CALLCHAIN_INLINE}.json" "${callchain_expected}" \
	|| fatal "expected leaf-first [function,file,line] ${callchain_expected} for PID ${callchain_pid} in ${CALLCHAIN_INLINE}.json"
cleanup

profile_callchain c "${CALLCHAIN_STRIPPED}" json "${CALLCHAIN_STRIPPED}.json"
assert_callchain_locations "${CALLCHAIN_STRIPPED}.json" "${CALLCHAIN_FALLBACK}" \
	|| fatal "expected leaf-first [function,file,line] ${CALLCHAIN_FALLBACK} for PID ${callchain_pid} in ${CALLCHAIN_STRIPPED}.json"
cleanup

# Strip the ELF symbols and keep a frame pointer in the leaf so BPF can
# also capture its caller. Use the same Go toolchain as the project build.
require_commands go
CGO_ENABLED=0 go build -mod=vendor -gcflags=-N -ldflags='-s -w' \
	-o "${CALLCHAIN_GO}" "${CALLCHAIN_GO_SOURCE}"
callchain_go_expected=$(jq -Rn --arg file "${CALLCHAIN_GO_SOURCE##*/}" '
	[inputs | sub("^[[:space:]]+"; "")] as $source
	| ($source | index(["sink += i * 2654435761"]) // error("missing hot loop")) as $leaf
	| ($source | index(["if !*cpuWorker {", "hotLoop()"]) // error("missing main call")) as $caller
	| [["main.hotLoop", $file, $leaf + 1], ["main.main", $file, $caller + 2]]
' < "${CALLCHAIN_GO_SOURCE}")
# The Go runtime can move main.main between OS threads.
profile_callchain go "${CALLCHAIN_GO}" json "${CALLCHAIN_GO}.json" --thread-group
assert_callchain_locations "${CALLCHAIN_GO}.json" "${callchain_go_expected}" \
	|| fatal "expected leaf-first [function,file,line] ${callchain_go_expected} for PID ${callchain_pid} in ${CALLCHAIN_GO}.json"
