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

# Exercise both suite entry points with fixture cases and no external services.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"

readonly RUNNER_FIXTURE="${HUATUO_BAMAI_TEST_TMPDIR}/runner"
require_commands unshare mount findmnt readlink flock ss stat lsns timeout setsid python3
readonly RUNNER_UNSHARE=$(command -v unshare)
runner_parent_uts=$(readlink /proc/self/ns/uts)
runner_parent_mount=$(readlink /proc/self/ns/mnt)
export runner_parent_uts runner_parent_mount

source "${ROOT_DIR}/integration/lib_runner_test_fixture.sh"
source "${ROOT_DIR}/integration/lib_runner_test_suites.sh"
source "${ROOT_DIR}/integration/lib_runner_test_isolation.sh"
source "${ROOT_DIR}/integration/lib_runner_test_reports.sh"
source "${ROOT_DIR}/integration/lib_runner_test_failures.sh"

runner_prepare_fixture
assert_runner_suites
assert_runner_bamai_startup
assert_runner_reports
assert_runner_launch_signal
assert_runner_late_signal
assert_runner_report_read_failure
assert_runner_report_write_failure scheduling
assert_runner_report_write_failure cleanup
assert_runner_prerequisites
assert_runner_parallel_isolation
assert_runner_parallel_failure_summary
assert_runner_storage_lifecycle
assert_runner_inherited_environment
assert_runner_namespaces
assert_runner_pid_cancellation
log_info "runner prerequisites, result counts, fail-fast behavior, storage sharing, and cleanup passed"

assert_runner_execution_results

assert_runner_timeout
