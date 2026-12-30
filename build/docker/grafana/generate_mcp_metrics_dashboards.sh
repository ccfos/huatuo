#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

readonly GRAFANA_DIR=$(dirname "$0")
grafana_output_dir="$GRAFANA_DIR/dashboards"
grafana_rate_sources=""
grafana_check=false

while (($#)); do
	case $1 in
	--check)
		grafana_check=true
		shift
		continue
		;;
	--rate-sources) grafana_rate_sources=${2:-} ;;
	--output-dir) grafana_output_dir=${2:-} ;;
	*)
		printf 'Usage: bash %s [--check] [--rate-sources FILE] [--output-dir DIR]\n' "$0" >&2
		exit 2
		;;
	esac
	if [[ -z ${2:-} || $2 == --* ]]; then
		printf 'Missing value for %s.\n' "$1" >&2
		exit 2
	fi
	shift 2
done

grafana_scrape_seconds='{"pre-test":15}'
if [[ -n $grafana_rate_sources ]]; then
	grafana_scrape_seconds=$(jq -ces '
	  if length == 1 and (.[0] | type == "object" and all(to_entries[];
	    .key != "" and (.value | type == "object"
	    and (.scrapeIntervalSeconds | type == "number" and . > 0 and floor == .))))
	  then .[0] | map_values(.scrapeIntervalSeconds)
	  else error("expected one region map with positive integer scrapeIntervalSeconds values") end
	' "$grafana_rate_sources")
fi

grafana_path="$grafana_output_dir/mcp-metrics.json"
grafana_json=$(jq --tab -n --argjson scrapes "$grafana_scrape_seconds" -f "$GRAFANA_DIR/mcp-metrics-dashboards.jq")
if ! $grafana_check; then
	printf '%s\n' "$grafana_json" > "$grafana_path"
elif ! cmp -s "$grafana_path" - <<< "$grafana_json"; then
	printf 'Dashboard %s is stale. Run bash %s with the same generation options.\n' "$grafana_path" "$0" >&2
	exit 1
fi
