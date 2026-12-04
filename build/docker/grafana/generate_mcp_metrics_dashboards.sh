#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

readonly GRAFANA_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
grafana_output_dir="${GRAFANA_DIR}/dashboards"
grafana_rate_sources='{"pre-test":{"uid":"huatuo-bamai-prom","scrapeIntervalSeconds":15}}'
grafana_rate_sources_file=""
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

if [[ -n ${grafana_rate_sources_file} ]]; then
	grafana_rate_sources=$(jq -ces '
	  if length == 1 and (.[0] | type == "object" and all(to_entries[];
	    .key != "" and (.value | type == "object"
	    and (.uid | type == "string" and length > 0)
	    and (.scrapeIntervalSeconds | type == "number" and . > 0 and floor == .))))
	  then .[0]
	  else error("expected one region map with a Prometheus uid and positive integer scrapeIntervalSeconds")
	  end
	' "${grafana_rate_sources_file}")
fi

for grafana_mode in time_series summary changes comparison; do
	grafana_slug=${grafana_mode//_/-}
	grafana_dashboard_path="${grafana_output_dir}/mcp-metrics-${grafana_slug}.json"
	grafana_dashboard_json=$(jq -n --arg mode "${grafana_mode}" --arg uid "huatuo-mcp-metrics-${grafana_slug}" \
		--arg title "MCP Metrics · ${grafana_mode//_/ }" --arg rate_sources "${grafana_rate_sources}" \
		--rawfile panel "${GRAFANA_DIR}/mcp-metrics-panel.js" --rawfile query "${GRAFANA_DIR}/mcp-metrics-query.js" '
	{
	  uid: $uid, title: $title, schemaVersion: 41, version: 1,
	  editable: false, tags: ["huatuo", "mcp"],
	  time: {from: "now-1h", to: "now"}, timezone: "browser", refresh: "",
	  templating: {list: [
	    {name: "request", type: "textbox", hide: 2, query: "", current: {text: "", value: ""}},
	    {name: "rate_sources", type: "constant", hide: 2, skipUrlSync: true,
	      query: $rate_sources, current: {text: $rate_sources, value: $rate_sources}}
	  ]},
	  panels: [({
	    id: 1, title: "", type: "volkovlabs-echarts-panel", pluginVersion: "7.2.2",
	    gridPos: {x: 0, y: 0, w: 24, h: (if $mode == "comparison" then 31 else 23 end)},
	    options: {editorMode: "code", getOption: ($query + "\n" + ($panel | sub("__HUATUO_METRICS_MODE__"; $mode)))}
	  } + (
	    {type: "yesoreyeram-infinity-datasource", uid: "huatuo-mcp-metrics"} as $datasource
	    | {datasource: $datasource, targets: [{
	      refId: "A", datasource: $datasource, type: "json", parser: "backend", source: "inline",
	      format: "table", data: "[{\"ready\":true}]"
	    }]}
	  ))]
	}')
	if ${grafana_check}; then
		if ! cmp -s "${grafana_dashboard_path}" <(printf '%s\n' "${grafana_dashboard_json}"); then
			printf 'Dashboard %s is stale. Run bash %s with the same generation options.\n' "${grafana_dashboard_path}" "$0" >&2
			exit 1
		fi
	else
		printf '%s\n' "${grafana_dashboard_json}" > "${grafana_dashboard_path}"
	fi
done
