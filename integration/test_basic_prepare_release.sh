#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

# Exercise the release target and its read-only CI check outside the source tree.
set -euo pipefail

source "${ROOT_DIR}/integration/lib.sh"

readonly RELEASE_DASHBOARDS=build/docker/grafana/dashboards
require_commands make jq cmp sha256sum

cd "$HUATUO_BAMAI_TEST_TMPDIR"
mkdir -p bpf cmd "$RELEASE_DASHBOARDS"
cp "$ROOT_DIR/Makefile" .
cp "$ROOT_DIR/build/prepare-release.sh" build/
cp "$ROOT_DIR/$RELEASE_DASHBOARDS"/*.json "$RELEASE_DASHBOARDS/"
export APP_COMMIT=fixture

# An identical panel title must survive a release, regardless of indentation.
jq --indent 4 '.panels[0].title = .title' "$ROOT_DIR/$RELEASE_DASHBOARDS/metrics-host.json" \
	> "$RELEASE_DASHBOARDS/metrics-host.json"
make prepare-release VERSION=0.0.1
bash build/prepare-release.sh --check 0.0.1
jq -e --slurpfile original "$ROOT_DIR/$RELEASE_DASHBOARDS/metrics-host.json" '
	. == ($original[0] | .panels[0].title = .title | .title = "v0.0.1 HuaTuo Host Metrics")
' "$RELEASE_DASHBOARDS/metrics-host.json" > /dev/null || fatal "expected only the top-level host dashboard title to change"
jq --tab '.title = "v0.0.1 HuaTuo Continuous Profiling"' "$ROOT_DIR/$RELEASE_DASHBOARDS/continuous-profiling.json" \
	| cmp - "$RELEASE_DASHBOARDS/continuous-profiling.json" || fatal "expected only the profiling dashboard title to change"

printf '\nAPP_VERSION := "0.0.2"\n' >> Makefile
sha256sum Makefile "$RELEASE_DASHBOARDS"/*.json > before.sha256
if make prepare-release VERSION=0.0.3 > release.log 2>&1; then
	fatal "prepare-release accepted a second APP_VERSION assignment"
fi
sha256sum --check --quiet before.sha256 || fatal "rejected release modified source files"
