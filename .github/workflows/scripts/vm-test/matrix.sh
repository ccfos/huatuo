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

qemu_matrix_event=${1:?event is required}
qemu_matrix_selection=${2-}
if [[ "$qemu_matrix_event" == "pull_request" ]]; then
	qemu_matrix_selection=rocky8,openeuler22.03,openeuler24.03,ubuntu26.04,ubuntu20.04
elif [[ "$qemu_matrix_event" != "workflow_dispatch" ]]; then
	qemu_matrix_selection=all
fi

readonly QEMU_MATRIX_DISTROS='[
  {"arch": "amd64", "os": "ubuntu26.04", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:ubuntu26.04.amd64-20260915032000-8d05de220887-fae8fc715bea6500-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "ubuntu24.04", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:ubuntu24.04.amd64-20260915032000-8d05de220887-fcedeb44fa774175-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "ubuntu22.04", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:ubuntu22.04.amd64-20260915032000-8d05de220887-9548f93344760678-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "ubuntu20.04", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:ubuntu20.04.amd64-20260915032000-8d05de220887-763a29a10e27ccf1-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "debian12", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:debian12.amd64-20260915032000-8d05de220887-1c1844affc9ec324-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "debian13", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:debian13.amd64-20260915032000-8d05de220887-8fc205ebdce62ea0-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "rocky8", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:rocky8.amd64-20260915032000-8d05de220887-a80018bc4ab22aa3-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "rocky9", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:rocky9.amd64-20260915032000-8d05de220887-b7a56faa7fc2bf5c-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "fedora44", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:fedora44.amd64-20260915032000-8d05de220887-6f8e78db95104a60-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "openeuler22.03", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:openeuler22.03.amd64-20260915032000-8d05de220887-3c601405ed9199bb-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "openeuler24.03", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:openeuler24.03.amd64-20260915032000-8d05de220887-64101e9d1a712c78-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "anolis8.10", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:anolis8.10.amd64-20260915032000-f449e1ab76e5-a5153e73d65abc41-efbbd69167ddaa34"},
  {"arch": "amd64", "os": "opencloudos9", "runner": "ubuntu-24.04", "image": "huatuo/os-distro-test:opencloudos9.amd64-20260915032000-f449e1ab76e5-cf94cf60daa13e63-efbbd69167ddaa34"}
]'
readonly QEMU_MATRIX_PACKAGE_CACHE_DISTROS='["fedora44"]'
jq -cn \
	--arg selected "$qemu_matrix_selection" \
	--argjson package_cache_distros "$QEMU_MATRIX_PACKAGE_CACHE_DISTROS" \
	--argjson distros "$QEMU_MATRIX_DISTROS" '
  def chunks: split(",") | map(gsub("^[[:space:]]+|[[:space:]]+$"; ""))
    | map(select(length > 0));
  ($selected | chunks) as $selected_distros
  | ($selected_distros - ($distros | map(.os))) as $unknown
  | if ($selected_distros | length) == 0 then error("os is required for manual runs")
    elif ($selected_distros | any(. == "all")) then $distros
    elif ($unknown | length) > 0 then error("Unknown os: " + ($unknown | join(", ")))
    else [$distros[] | .os as $os | select($selected_distros | any(. == $os))]
    end
  | map(.os as $os | .package_cache_dir = (if $package_cache_distros | any(. == $os)
      then "huatuo-\($os)-package" else "" end))
  | {include: .}
'
