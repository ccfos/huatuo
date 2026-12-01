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

# Usage: cri_image_prepare PULL_LOG IMAGE [FALLBACK_IMAGE ...]
# The caller supplies equivalent images in pull order. Print the usable reference.
cri_image_prepare() {
	local pull_log=$1 image
	shift

	# A cached mirror avoids contacting an unavailable primary registry again.
	for image in "$@"; do
		if crictl inspecti "$image" > /dev/null 2>&1; then
			printf '%s\n' "$image"
			return 0
		fi
	done
	for image in "$@"; do
		printf 'pulling CRI image: %s\n' "$image" >&2
		# Keep the pull in the caller's process group so VM prefetch can cancel it.
		if ! timeout --foreground -k 5s 5m crictl pull "$image" > "$pull_log" 2>&1; then
			cat "$pull_log" >&2
			continue
		fi
		if crictl inspecti "$image" > /dev/null; then
			printf '%s\n' "$image"
			return 0
		fi
		printf 'image unavailable through CRI after pull: %s\n' "$image" >&2
	done
	return 1
}
