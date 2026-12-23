#!/usr/bin/env bash
#
# Copyright 2026 The HuaTuo Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#

# Both QEMU test entry points package generated sources for the guest build.
# ARCHIVE is absolute or relative to the repository root.
set -euo pipefail

if (($# != 1)) || [[ -z $1 ]]; then
	printf 'Usage: %s ARCHIVE\n' "${0##*/}" >&2
	exit 2
fi
archive=$1
cd "$(dirname "${BASH_SOURCE[0]}")/../../../.."
mkdir -p -- _output "$(dirname -- "$archive")"

# Concurrent local runs share the generated files in the checkout.
exec 9> _output/portable-generated.lock
flock -x 9
make gen-build PORTABLE_GENERATION=1
if [[ ${PORTABLE_WORKTREE_CHECK:-1} == 1 ]]; then
	git diff HEAD --exit-code
fi

generated_files=$(make --no-print-directory list-portable-generated-files)
git rev-parse HEAD > _output/portable-generated.commit
archive_tmp=$(mktemp -- "${archive}.XXXXXXXX")
trap 'rm -f -- "$archive_tmp"' EXIT
tar -cf "$archive_tmp" --verbatim-files-from -T - _output/portable-generated.commit <<< "$generated_files"
mv -T -- "$archive_tmp" "$archive"
