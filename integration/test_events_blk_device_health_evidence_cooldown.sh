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

# Verify that repeated MD member events share one evidence command while active and during cooldown.
set -euo pipefail
source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_io.sh"
io_test_isolate_run_directory
source "${ROOT_DIR}/integration/config.sh"
source "${ROOT_DIR}/integration/lib_blk_device_health.sh"
source "${ROOT_DIR}/integration/lib_blk_device_health_evidence.sh"

blk_device_health_evidence_init scsi
trap cleanup_evidence EXIT
trap 'log_error "IO evidence interrupted by INT"; exit 130' INT
trap 'log_error "IO evidence interrupted by TERM or execution timeout"; exit 143' TERM
blk_device_health_evidence_prepare

require_evidence_cooldown() {
	local ended=$1 reason=$2 now
	now=$("${EVIDENCE_PYTHON}" -c 'import time; print(time.monotonic())')
	awk -v now="${now}" -v ended="${ended}" 'BEGIN { exit !(now < ended + 60) }' || skip "${reason}"
}

start_case gate
fault_member
wait_until 3 0.1 blk_device_health_evidence_command_started || fatal "gated evidence command did not start"
blk_device_health_md_command mdadm "${md_device}" --remove "/dev/${evidence_member}" || fatal "cannot remove gated faulty member"
wait_until 3 0.1 test ! -d "${md_sysfs}/md/dev-${evidence_member}" || fatal "member removal was not observed"
# The removal must reach Huatuo while the first command is active to exercise the in-progress guard.
wait_until 10 0.2 blk_device_health_member_event_increased removed 0 || fatal "H08 suppressed the original member-removal event"
assert_evidence_command_count 1 "H08 duplicated evidence while the first command was active"
evidence_tool_pid=$(jq -ser --arg target "/dev/${evidence_member}" \
	'first(.[] | select(.phase == "start" and .args[-1] == $target)).pid' "${evidence_case_dir}/commands.jsonl") \
	|| fatal "H08 gated command has no recorded PID for /dev/${evidence_member}"
kill -0 "${evidence_tool_pid}" 2> /dev/null || skip "H08 member removal exceeded the evidence command active window"

touch "${evidence_case_dir}/release"
wait_until 20 0.2 blk_device_health_evidence_saved ok || fatal "gated evidence did not finish and persist"
evidence_ended=$(jq -s '[.[] | select(.phase == "end")][-1].monotonic' "${evidence_case_dir}/commands.jsonl")
assert_evidence_command_completed "${evidence_ended}" "H08 gated command has no completion record"

restore_member
require_evidence_cooldown "${evidence_ended}" "H08 member recovery exceeded the 60-second evidence cooldown"
evidence_faults_before=$(member_event_count faulty)
fault_member
wait_until 10 0.2 blk_device_health_member_event_increased faulty "${evidence_faults_before}" || fatal "H08 suppressed an original event during cooldown"
require_evidence_cooldown "${evidence_ended}" "H08 repeat event was observed after the 60-second evidence cooldown"
assert_evidence_command_count 1 "H08 repeated evidence inside the post-completion cooldown"
