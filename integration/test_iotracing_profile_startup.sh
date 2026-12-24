#!/usr/bin/env bash
# Copyright 2026 The HuaTuo Authors.
# SPDX-License-Identifier: Apache-2.0

# Diagnostics and profiling must fail together when the BPF object is incompatible.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
require_commands clang timeout
require_readable /sys/kernel/btf/vmlinux
bpf_tool_setup iotracing iotracing iotracing-startup

object="${TOOL_WORK_DIR}/iotracing.o"
compile_bpf_fixture "${ROOT_DIR}/integration/testdata/test_iotracing_profile_incompatible.bpf.c" "${object}"
cd "${TOOL_WORK_DIR}"
status=0
timeout --kill-after=2 20 "${TOOL_BIN}" --bpf-path "${object}" --duration 1 --output-format json \
	> "${TOOL_OUT}" 2> "${TOOL_ERR}" || status=$?
assert_eq "${status}" 1 "iotracing startup exit" || fatal "unexpected startup status: $(< "${TOOL_ERR}")"
grep -Fq 'rewrite constant "io_profile_every": bpf: variable not found' "${TOOL_ERR}" \
	|| fatal "expected the missing io_profile_every constant: $(< "${TOOL_ERR}")"
if grep -Fq 'iotracing: capture ready' "${TOOL_ERR}" || [[ -s ${TOOL_OUT} ]] || compgen -G '*.svg' > /dev/null; then
	fatal "incompatible BPF object started a partial capture: ${TOOL_WORK_DIR}"
fi
