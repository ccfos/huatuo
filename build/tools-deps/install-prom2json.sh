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

set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
readonly PROM2JSON_VERSION=1.5.0
readonly PROM2JSON_DESTINATION=${1:?prom2json destination is required}
readonly PROM2JSON_CACHE_DIR="$ROOT_DIR/_output/tools-cache"

case "${TEST_TOOLS_ARCH:-$(uname -m)}" in
x86_64 | amd64)
	prom2json_arch=amd64
	prom2json_sha256=5935363cc8c88360e3aa275ddc5a754ad95f6bab6b6052978e686300baa5a4d6
	;;
aarch64 | arm64)
	prom2json_arch=arm64
	prom2json_sha256=9b60ac476ffb838e5eb80489394c0590254ff1303b9a0c83364ded2cfa5a7353
	;;
*)
	printf 'unsupported prom2json architecture: %s\n' "${TEST_TOOLS_ARCH:-$(uname -m)}" >&2
	exit 1
	;;
esac

readonly PROM2JSON_RELEASE="prom2json-$PROM2JSON_VERSION.linux-$prom2json_arch"
readonly PROM2JSON_ARCHIVE="$PROM2JSON_CACHE_DIR/$PROM2JSON_RELEASE.tar.gz"
readonly PROM2JSON_URL="https://github.com/prometheus/prom2json/releases/download/v$PROM2JSON_VERSION/$PROM2JSON_RELEASE.tar.gz"
mkdir -p "$PROM2JSON_CACHE_DIR" "$(dirname "$PROM2JSON_DESTINATION")"
prom2json_work=$(mktemp -d "$PROM2JSON_CACHE_DIR/.prom2json.XXXXXXXX")
prom2json_binary=''
cleanup() {
	rm -rf -- "$prom2json_work"
	if [[ -n "$prom2json_binary" ]]; then rm -f -- "$prom2json_binary"; fi
}
trap cleanup EXIT

exec 9> "$PROM2JSON_ARCHIVE.lock"
flock 9
if ! printf '%s  %s\n' "$prom2json_sha256" "$PROM2JSON_ARCHIVE" | sha256sum --check --strict --status - 2> /dev/null; then
	prom2json_download="$prom2json_work/$PROM2JSON_RELEASE.tar.gz"
	for prom2json_attempt in 1 2 3; do
		prom2json_url=$PROM2JSON_URL
		if ((prom2json_attempt > 1)); then
			# Request a fresh release redirect after a failed download.
			prom2json_url="$PROM2JSON_URL?retry=$(date +%s)-$prom2json_attempt"
		fi
		if curl -fLsS --connect-timeout 10 --max-time 120 "$prom2json_url" -o "$prom2json_download"; then break; fi
		printf 'prom2json download attempt %s/3 failed for %s\n' "$prom2json_attempt" "$PROM2JSON_RELEASE" >&2
		((prom2json_attempt < 3)) || exit 1
		sleep 2
	done
	printf '%s  %s\n' "$prom2json_sha256" "$prom2json_download" | sha256sum --check --strict -
	mv -- "$prom2json_download" "$PROM2JSON_ARCHIVE"
fi

tar --no-same-owner -xzf "$PROM2JSON_ARCHIVE" -C "$prom2json_work" "$PROM2JSON_RELEASE/prom2json"
prom2json_binary=$(mktemp "$PROM2JSON_DESTINATION.XXXXXXXX")
install -m 0755 "$prom2json_work/$PROM2JSON_RELEASE/prom2json" "$prom2json_binary"
mv -- "$prom2json_binary" "$PROM2JSON_DESTINATION"
