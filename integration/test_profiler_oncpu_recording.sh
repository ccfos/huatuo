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

# The test owns the Agent and its default Toolstream socket for the entire case.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"
source "${ROOT_DIR}/integration/lib_storage.sh"

require_commands docker go jq curl
docker info > /dev/null 2>&1 || skip "docker daemon is unavailable"

cleanup() {
	local status=$?
	if ((status != 0)); then
		storage_dump_logs || true
	fi
	storage_stop
}
trap cleanup EXIT

# Run at the repository root so the test uses the shipped index mapping.
cd "${ROOT_DIR}"
readonly RECORDING_TEST="${HUATUO_BAMAI_TEST_TMPDIR}/test-recording"
go test -mod=vendor -c -o "${RECORDING_TEST}" ./integration/testdata/oncpu_recording
storage_start
HUATUO_TEST_AGENT="${HUATUO_BAMAI_BIN}" HUATUO_TEST_ES="${STORAGE_ADDR}" \
	"${RECORDING_TEST}" -test.v -test.timeout 5m
