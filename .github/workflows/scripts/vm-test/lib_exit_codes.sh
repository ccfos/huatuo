#!/usr/bin/env bash
#
# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#

# QEMU package/start exit contract:
#   0: the requested operation completed.
#   1: operation failed; other nonzero command statuses remain failures.
#   75: Docker Hub pull quota exhausted after retries, before VM creation.
# Only package extraction originates 75. Startup propagates it only from that
# operation and maps unrelated command exits of 75 to 1. Local callers retain
# the nonzero exit; CI converts this status to an explicit unverified result.
readonly QEMU_EXIT_IMAGE_PULL_RATE_LIMITED=75
