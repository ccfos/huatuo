#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

release_check=false
if [[ ${1:-} == --check ]]; then
	release_check=true
	shift
fi
readonly RELEASE_VERSION_RE='[0-9]+\.[0-9]+\.[0-9]+'
if [[ $# != 1 || ! $1 =~ ^$RELEASE_VERSION_RE$ ]]; then
	printf 'Expected version X.Y.Z. Run make prepare-release VERSION=X.Y.Z.\n' >&2
	exit 2
fi
readonly RELEASE_VERSION=$1

cd "$(dirname "$0")/.."
readonly RELEASE_KEY='^[[:blank:]]*((override|export|private)[[:blank:]]+)*APP_VERSION\>'
readonly RELEASE_ASSIGNMENT="^[[:blank:]]*APP_VERSION[[:blank:]]*:?=[[:blank:]]*\"($RELEASE_VERSION_RE)\"[[:blank:]]*$"
release_line=$(sed -nE "/$RELEASE_KEY/p" Makefile)
if [[ ! $release_line =~ $RELEASE_ASSIGNMENT ]]; then
	printf 'Expected one APP_VERSION = "X.Y.Z" in Makefile.\n' >&2
	exit 1
fi
release_current=${BASH_REMATCH[1]}
if $release_check && [[ $RELEASE_VERSION != "$release_current" ]]; then
	printf 'Release version %s does not match Makefile APP_VERSION %s.\n' "$RELEASE_VERSION" "$release_current" >&2
	exit 1
fi

# Validate every dashboard before replacing any source file.
readonly RELEASE_DASHBOARDS=build/docker/grafana/dashboards
release_tmp=$(mktemp -d)
trap 'rm -rf "$release_tmp"' EXIT

stage_dashboard() {
	local file=$1 uid=$2
	shift 2
	jq -s "$@" --arg uid "$uid" --arg prefix "^v$RELEASE_VERSION_RE " --arg target "v$RELEASE_VERSION " '
		if length != 1 or .[0].uid != $uid or (.[0].title | test($prefix + "HuaTuo .+") | not)
		then error("expected UID \($uid) and title vX.Y.Z HuaTuo ...")
		else .[0] end
		| select(.title | startswith($target) | not)
		| .title |= sub($prefix; $target)
	' "$RELEASE_DASHBOARDS/$file" > "$release_tmp/$file"
	if $release_check && [[ -s $release_tmp/$file ]]; then
		printf 'Stale title in %s. Run make prepare-release VERSION=%s.\n' "$file" "$RELEASE_VERSION" >&2
		exit 1
	fi
}

stage_dashboard autotracing-event.json huatuo-autotracing-and-events
stage_dashboard metrics-host.json huatuo-metrics-for-hosts
stage_dashboard metrics-container.json huatuo-metrics-for-containers
stage_dashboard continuous-profiling.json huatuo-continuous-profiling --tab

for release_file in "$release_tmp"/*.json; do
	[[ -s $release_file ]] || continue
	mv "$release_file" "$RELEASE_DASHBOARDS/"
done
if [[ $RELEASE_VERSION != "$release_current" ]]; then
	sed -i -E "/$RELEASE_KEY/s/$RELEASE_VERSION_RE/$RELEASE_VERSION/" Makefile
fi
