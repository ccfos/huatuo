#!/usr/bin/env bash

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

# Keep the guest selection and pinned images shared by both matrix entry points.
set -euo pipefail

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
jq -cse -L "$script_dir" --arg event "${1:?event is required}" --arg selected "${2-}" '
  include "test_env";

  def fields($allowed):
    if type != "object" then error("expected a matrix object") else . end
    | (keys - $allowed) as $extra
    | if $extra == [] then . else error("unknown matrix fields: \($extra)") end;

  def positive_integer: type == "number" and . > 0 and . == floor;
  def validate:
    if (.os | type != "string" or (test("^[a-zA-Z0-9][a-zA-Z0-9._-]*\\z") | not)) then
      error("invalid matrix os: \(.os)")
    elif (.arch != "amd64" and .arch != "arm64") then error("\(.os): invalid arch")
    elif (.runner_label | type != "string" or (test("^[a-zA-Z0-9._-]+\\z") | not)) then error("\(.os): invalid runner_label")
    elif (.vm_image_ref | type != "string" or (test("^[a-zA-Z0-9][a-zA-Z0-9._:/@-]+\\z") | not)) then
      error("\(.os): invalid vm_image_ref")
    else . end
    | reduce ["pull_request_matrix", "cache_vm_package"][] as $key
        (.; if (.[$key] | type) == "boolean" then . else error("\(.os): \($key) must be a boolean") end)
    | reduce ["vm_start_timeout_minutes", "vm_image_pull_timeout_minutes",
              "vm_prepare_timeout_minutes", "vm_test_timeout_minutes"][] as $key
        (.; if (.[$key] | positive_integer) then . else error("\(.os): \($key) must be a positive integer") end)
    | .test_env |= validate_test_env;

  def select_distros:
    ($selected | split(",") | map(gsub("^[[:space:]]+|[[:space:]]+$"; ""))) as $names
    | ($names - map(.os)) as $unknown
    | if $names == ["all"] then .
      elif $names == [] or ($names | index("")) then error("os is required for manual runs")
      elif ($unknown | length) > 0 then error("Unknown os: " + ($unknown | join(", ")))
      else map(select(.os as $os | $names | index($os)))
      end;

  ["arch", "runner_label", "pull_request_matrix", "cache_vm_package", "vm_start_timeout_minutes",
   "vm_image_pull_timeout_minutes", "vm_prepare_timeout_minutes", "vm_test_timeout_minutes", "test_env"] as $fields
  | if length != 1 then error("expected one matrix configuration") else .[0] end
  | fields(["defaults", "distros"])
  | (.defaults | fields($fields) | .test_env |= validate_test_env) as $defaults
  | .distros
  | if type != "array" or length == 0 then error("distros must be a non-empty array") else . end
  | map(fields($fields + ["os", "vm_image_ref"]) | $defaults * . | validate)
  | if (unique_by(.os) | length) != length then error("duplicate matrix os") else . end
  | if $event == "single" then
      # Standalone VMs may use an unlisted image and default to one worker.
      (map(select(.os == $selected))[0].test_env // $defaults.test_env) | .TEST_INTEGRATION_WORKERS = "1"
    else
      if $event == "pull_request" then map(select(.pull_request_matrix))
      elif $event == "workflow_dispatch" then select_distros
      else . end
      | if length == 0 then error("no guests selected for \($event)") else {include: .} end
    end
' "$script_dir/matrix.json"
