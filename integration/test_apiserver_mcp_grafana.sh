#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

# Follow query_metrics links through provisioned Grafana and replay the original request.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

readonly MCP_GRAFANA_IMAGE=grafana/grafana-oss:12.0.3
readonly MCP_GRAFANA_PROVISIONING="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-provisioning"
readonly MCP_GRAFANA_SOURCES="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-rate-sources.json"
require_commands curl jq node python3 ss
require_mcp_docker

mcp_grafana_chrome=${HUATUO_GRAFANA_CHROMIUM:-$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)}
[[ -x "${mcp_grafana_chrome}" ]] || skip "set HUATUO_GRAFANA_CHROMIUM to a Chromium or Chrome executable"
if ! docker image inspect "${MCP_GRAFANA_IMAGE}" > /dev/null 2>&1; then
	timeout 5m docker pull "${MCP_GRAFANA_IMAGE}" || skip "cannot pull ${MCP_GRAFANA_IMAGE}"
fi

mcp_prepare
mcp_grafana_port=$(allocate_available_port) || fatal "cannot allocate a Grafana port"
mcp_grafana_url="http://127.0.0.1:${mcp_grafana_port}/grafana"
mcp_dashboard_base_url="${mcp_grafana_url}/d"
mcp_grafana_container="" mcp_grafana_metadata_pid=""
trap cleanup EXIT

cleanup() {
	local status=$?
	if [[ -n ${mcp_grafana_container} ]]; then
		docker logs "${mcp_grafana_container}" > "${HUATUO_BAMAI_TEST_TMPDIR}/grafana.log" 2>&1 || true
		docker rm -f "${mcp_grafana_container}" > /dev/null || status=1
	fi
	if [[ -n ${mcp_grafana_metadata_pid} ]]; then
		local metadata_status=0
		stop_and_wait_by_pid "${mcp_grafana_metadata_pid}" 5 || metadata_status=$?
		((metadata_status == 0 || metadata_status == 143)) || status=1
	fi
	mcp_cleanup "${status}"
}

write_config_grafana_prometheus() {
	cat << EOF
apiVersion: 1
datasources:
  - name: MCP fixture Prometheus
    uid: mcp-fixture-prometheus
    type: prometheus
    access: proxy
    url: ${mcp_prometheus_address}
EOF
}

mcp_start_prometheus
python3 "${ROOT_DIR}/integration/testdata/test_mcp_grafana_prometheus.py" \
	"${mcp_prometheus_address}" "${HUATUO_BAMAI_TEST_TMPDIR}/metadata-port" \
	> "${HUATUO_BAMAI_TEST_TMPDIR}/metadata.log" 2>&1 &
mcp_grafana_metadata_pid=$!
wait_until 10 1 test -s "${HUATUO_BAMAI_TEST_TMPDIR}/metadata-port" || fatal "metadata fixture did not bind a port"

mkdir -p "${MCP_GRAFANA_PROVISIONING}"/{dashboards,datasources}
cp "${ROOT_DIR}/build/docker/grafana/dashboards/dashboad.yaml" "${MCP_GRAFANA_PROVISIONING}/dashboards/"
cp "${ROOT_DIR}/build/docker/grafana/datasources/mcp-metrics.yaml" "${MCP_GRAFANA_PROVISIONING}/datasources/"
write_config_grafana_prometheus > "${MCP_GRAFANA_PROVISIONING}/datasources/prometheus.yaml"
printf '%s\n' '{"test":{"uid":"mcp-fixture-prometheus","scrapeIntervalSeconds":60}}' > "${MCP_GRAFANA_SOURCES}"
bash "${ROOT_DIR}/build/docker/grafana/generate_mcp_metrics_dashboards.sh" \
	--rate-sources "${MCP_GRAFANA_SOURCES}" --output-dir "${MCP_GRAFANA_PROVISIONING}/dashboards"

mcp_prometheus_address="http://127.0.0.1:$(< "${HUATUO_BAMAI_TEST_TMPDIR}/metadata-port")"
integration_huatuo_apiserver_start write_config_apiserver_mcp

mcp_grafana_plugins=(--env "GF_INSTALL_PLUGINS=yesoreyeram-infinity-datasource 3.4.1,volkovlabs-echarts-panel 7.2.2")
if [[ -n ${HUATUO_GRAFANA_PLUGIN_VOLUME:-} ]]; then
	docker volume inspect "${HUATUO_GRAFANA_PLUGIN_VOLUME}" > /dev/null || fatal "Grafana plugin volume is missing"
	mcp_grafana_plugins=(--volume "${HUATUO_GRAFANA_PLUGIN_VOLUME}:/var/lib/grafana/plugins:ro")
fi
mcp_grafana_container=$(docker run --detach --network host \
	--env GF_SERVER_HTTP_ADDR=127.0.0.1 --env "GF_SERVER_HTTP_PORT=${mcp_grafana_port}" \
	--env "GF_SERVER_ROOT_URL=${mcp_grafana_url}/" --env GF_SERVER_SERVE_FROM_SUB_PATH=true \
	--env GF_AUTH_ANONYMOUS_ENABLED=true --env GF_AUTH_ANONYMOUS_ORG_ROLE=Viewer \
	--env "HUATUO_GRAFANA_MCP_URL=${APISERVER_ADDR}" --env "HUATUO_GRAFANA_MCP_TOKEN=${MCP_READER_TOKEN}" \
	--volume "${MCP_GRAFANA_PROVISIONING}:/etc/grafana/provisioning:ro" \
	"${mcp_grafana_plugins[@]}" "${MCP_GRAFANA_IMAGE}")
wait_until 120 1 curl -fsS "${CURL_TIMEOUT[@]}" "${mcp_grafana_url}/api/health" > /dev/null \
	|| fatal "Grafana did not become ready"

mcp_grafana_request=$(mcp_metric_arguments "${MCP_WINDOW}")
for mcp_grafana_mode in time_series summary changes comparison; do
	mcp_grafana_arguments=$(jq -c --arg mode "${mcp_grafana_mode}" '
		.mode = $mode
		| if $mode == "time_series" or $mode == "comparison" then .names = ["mcp_counter_total"] else . end
		| if $mode == "comparison" then
		    {start: .window.start, end: "2025-01-01T00:04:00Z"} as $first
		    | .baselines = [{id: "halves", windows: [$first, {start: $first.end, end: .window.end}]}]
		  else . end
	' <<< "${mcp_grafana_request}")
	assert_mcp_tool query_metrics "${mcp_grafana_arguments}" "${MCP_RESPONSE}" \
		|| fatal "query_metrics ${mcp_grafana_mode} failed. Inspect ${MCP_RESPONSE}"
	jq -e '.result.structuredContent' "${MCP_RESPONSE}" > "${HUATUO_BAMAI_TEST_TMPDIR}/${mcp_grafana_mode}.json"
done

readonly MCP_GRAFANA_REPORT="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-browser.json"
timeout 100s node "${ROOT_DIR}/integration/testdata/test_mcp_grafana_browser.cjs" \
	"${mcp_grafana_chrome}" "${HUATUO_BAMAI_TEST_TMPDIR}" > "${MCP_GRAFANA_REPORT}" \
	|| fatal "Grafana browser interaction failed. Inspect ${MCP_GRAFANA_REPORT} and grafana.log"

jq -e --slurpfile time_series "${HUATUO_BAMAI_TEST_TMPDIR}/time_series.json" \
	--slurpfile changes "${HUATUO_BAMAI_TEST_TMPDIR}/changes.json" '
	(.time_series.raw == ($time_series[0].series[0].points | map(.value)))
	and (.time_series.refreshed.window == .time_series.initial.window)
	and (.time_series.edited.window.start == "2025-01-01T00:01:00.000Z")
	and (.time_series.edited.filters == .time_series.initial.filters)
	and (.time_series.rate | length > 0 and all(.[]; . >= 0))
	and (.time_series.rate_unit == "bytes/s")
	and (.time_series.empty_rate_points == 0)
	and (.time_series.empty_rate_status | contains("No rate samples in this window"))
	and (.summary.cards == ["30"])
	and (.summary.calls == 1)
	and (.changes.bands == ($changes[0].series[0].statistic_changes[0].description.intervals | length))
	and (.changes.bands > 0)
	and (.changes.detail | contains("jump up"))
	and (.comparison.curves | length == 2 and all(.[]; . > 0))
	and (.comparison.baseline_edited.baselines[0].windows[1].start == "2025-01-01T00:05:00.000Z")
	and (.comparison.baseline_edited.window == .comparison.initial.window)
	and (.comparison.rate_requests | length == 2
	  and .[0].step == .[1].step and .[0].query == .[1].query and .[0].start != .[1].start)
	and (.comparison.rate_lengths | length == 2 and all(.[]; . > 0))
	and (.comparison.refreshed.baselines == .comparison.baseline_edited.baselines)
	and (.comparison.refresh_rate_count == 2)
	and (.comparison.empty_baseline_points == 0 and .comparison.primary_points > 0)
	and (.comparison.empty_baseline_status | contains("Baseline · halves · No rate samples in this window"))
' "${MCP_GRAFANA_REPORT}" > /dev/null || fatal "Grafana browser results differ from the metric fixtures. Inspect ${MCP_GRAFANA_REPORT}"
