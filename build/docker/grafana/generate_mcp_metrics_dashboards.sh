#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

readonly GRAFANA_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
grafana_output_dir="${GRAFANA_DIR}/dashboards"
grafana_rate_sources_file=""
grafana_scrape_seconds='{"pre-test":15}'
grafana_check=false

while (($#)); do
	case $1 in
	--check)
		grafana_check=true
		shift
		;;
	--rate-sources | --output-dir)
		if (($# < 2)) || [[ -z $2 || $2 == --* ]]; then
			printf 'Missing value for %s.\n' "$1" >&2
			exit 2
		fi
		if [[ $1 == --rate-sources ]]; then
			grafana_rate_sources_file=$2
		else
			grafana_output_dir=$2
		fi
		shift 2
		;;
	*)
		printf 'Usage: bash %s [--check] [--rate-sources FILE] [--output-dir DIR]\n' "$0" >&2
		exit 2
		;;
	esac
done

if [[ -n $grafana_rate_sources_file ]]; then
	grafana_scrape_seconds=$(jq -ces '
	  if length == 1 and (.[0] | type == "object" and all(to_entries[];
	    .key != "" and (.value | type == "object"
	    and (.scrapeIntervalSeconds | type == "number" and . > 0 and floor == .))))
	  then .[0] | map_values(.scrapeIntervalSeconds)
	  else error("expected one region map with positive integer scrapeIntervalSeconds values") end
	' "$grafana_rate_sources_file")
fi

grafana_dashboard_path="${grafana_output_dir}/mcp-metrics.json"
grafana_dashboard_json=$(jq --tab -n --argjson scrapes "$grafana_scrape_seconds" -f "${GRAFANA_DIR}/mcp-metrics-dashboards.jq")
if ${grafana_check}; then
	if ! cmp -s "$grafana_dashboard_path" <(printf '%s\n' "$grafana_dashboard_json"); then
		printf 'Dashboard %s is stale. Run bash %s with the same generation options.\n' "$grafana_dashboard_path" "$0" >&2
		exit 1
	fi
else
	printf '%s\n' "$grafana_dashboard_json" > "$grafana_dashboard_path"
fi
