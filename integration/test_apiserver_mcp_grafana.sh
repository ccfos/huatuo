#!/usr/bin/env bash

# Copyright 2026 The HuaTuo Authors
# SPDX-License-Identifier: Apache-2.0

# Follow query_metrics links through provisioned Grafana and replay the original request.
set -euo pipefail

source "${ROOT_DIR}/integration/lib_mcp_fixtures.sh"

readonly MCP_GRAFANA_IMAGE=grafana/grafana-oss:12.0.3
readonly MCP_GRAFANA_PROVISIONING="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-provisioning"
require_commands curl jq node ss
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
mcp_grafana_container=""
trap cleanup EXIT

cleanup() {
	local status=$?
	if [[ -n ${mcp_grafana_container} ]]; then
		docker logs "${mcp_grafana_container}" > "${HUATUO_BAMAI_TEST_TMPDIR}/grafana.log" 2>&1 || true
		docker rm -f "${mcp_grafana_container}" > /dev/null || status=1
	fi
	mcp_cleanup "${status}"
}

readonly MCP_GRAFANA_METRICS="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-metrics.om"
sed -e 's/^# TYPE mcp_value /# TYPE mcp_percent /' -e 's/^mcp_value{/mcp_percent{/' -e '/^# EOF$/d' \
	"${ROOT_DIR}/integration/testdata/test_mcp_metrics.om" > "${MCP_GRAFANA_METRICS}"
cat << 'EOF' >> "${MCP_GRAFANA_METRICS}"
# TYPE mcp_target gauge
mcp_target{region="test",hostname="node-a"} 100 1735689600
mcp_target{region="test",hostname="node-a",container_id="web",container_hostname="web",container_namespace="prod"} 301 1735689600
mcp_target{region="test",hostname="node-a",container_id="web-sidecar",container_hostname="web",container_namespace="prod"} 302 1735689600
mcp_target{region="test",hostname="node-a",container_id="web-staging",container_hostname="web",container_namespace="staging"} 401 1735689600
mcp_target{region="test",hostname="node-b",container_id="batch",container_hostname="batch",container_namespace="prod"} 501 1735689600
# EOF
EOF
mcp_start_prometheus "${MCP_GRAFANA_METRICS}"
mkdir -p "${MCP_GRAFANA_PROVISIONING}"/{dashboards,datasources}
cp "${ROOT_DIR}/build/docker/grafana/dashboards/dashboad.yaml" "${MCP_GRAFANA_PROVISIONING}/dashboards/"
cp "${ROOT_DIR}/build/docker/grafana/datasources/mcp-metrics.yaml" "${MCP_GRAFANA_PROVISIONING}/datasources/"
bash "${ROOT_DIR}/build/docker/grafana/generate_mcp_metrics_dashboards.sh" --output-dir "${MCP_GRAFANA_PROVISIONING}/dashboards"

integration_huatuo_apiserver_start write_config_apiserver_mcp

mcp_grafana_plugins=(--env "GF_INSTALL_PLUGINS=yesoreyeram-infinity-datasource 3.4.1")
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
		| .names = (if $mode == "time_series" then ["mcp_percent", "mcp_counter_total"] else ["mcp_percent"] end)
		| if $mode == "comparison" then
		    {start: .window.start, end: "2025-01-01T00:04:00Z"} as $first
		    | .baselines = [{id: "halves", windows: [$first, {start: $first.end, end: .window.end}]}]
		    | .window.start = $first.end
		  else . end
	' <<< "${mcp_grafana_request}")
	assert_mcp_tool query_metrics "${mcp_grafana_arguments}" "${MCP_RESPONSE}" \
		|| fatal "query_metrics ${mcp_grafana_mode} failed. Inspect ${MCP_RESPONSE}"
	jq -e '.result.structuredContent' "${MCP_RESPONSE}" > "${HUATUO_BAMAI_TEST_TMPDIR}/${mcp_grafana_mode}.json"
done
mcp_grafana_arguments=$(jq -c '.mode = "time_series" | .names = ["mcp_target"] | del(.filters)' <<< "${mcp_grafana_request}")
assert_mcp_tool query_metrics "${mcp_grafana_arguments}" "${MCP_RESPONSE}" \
	|| fatal "query_metrics for the label fixtures failed. Inspect ${MCP_RESPONSE}"
jq -e '.result.structuredContent' "${MCP_RESPONSE}" > "${HUATUO_BAMAI_TEST_TMPDIR}/targets.json"

readonly MCP_GRAFANA_LABELS="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-labels.json"
mcp_grafana_arguments=$(jq -nc --argjson request "${mcp_grafana_arguments}" '
	{view: "nodes", request: ($request | @base64 | gsub("\\+"; "-") | gsub("/"; "_") | sub("=+$"; ""))}
')
assert_mcp_http "${APISERVER_ADDR}/v1/grafana/metrics" 200 "${MCP_READER_TOKEN}" "${mcp_grafana_arguments}" "${MCP_GRAFANA_LABELS}" \
	|| fatal "Grafana node discovery failed. Inspect ${MCP_GRAFANA_LABELS}"
jq -e '[.rows[].text] == ["All", "node-a", "node-b"]' "${MCP_GRAFANA_LABELS}" > /dev/null \
	|| fatal "Expected one option per node. Inspect ${MCP_GRAFANA_LABELS}"

mcp_grafana_arguments=$(jq -c '.view = "container_hostnames" | .scope = "container" | .node = ("node-a" | @base64)' <<< "${mcp_grafana_arguments}")
assert_mcp_http "${APISERVER_ADDR}/v1/grafana/metrics" 200 "${MCP_READER_TOKEN}" "${mcp_grafana_arguments}" "${MCP_GRAFANA_LABELS}" \
	|| fatal "Grafana container discovery failed. Inspect ${MCP_GRAFANA_LABELS}"
jq -e '[.rows[].text] == ["All", "web (prod)", "web (staging)"]' "${MCP_GRAFANA_LABELS}" > /dev/null \
	|| fatal "Expected one option per container hostname and namespace on node-a. Inspect ${MCP_GRAFANA_LABELS}"

readonly MCP_GRAFANA_REPORT="${HUATUO_BAMAI_TEST_TMPDIR}/grafana-browser.json"
timeout --kill-after=5s 100s node "${ROOT_DIR}/integration/testdata/test_mcp_grafana_browser.cjs" \
	"${mcp_grafana_chrome}" "${HUATUO_BAMAI_TEST_TMPDIR}" > "${MCP_GRAFANA_REPORT}" \
	|| fatal "Grafana browser exited with status $?. Inspect stderr.log, grafana.log and ${MCP_GRAFANA_REPORT}"

jq -e '
  (.time_series.metrics | sort == ["mcp_counter_total", "mcp_percent"])
  and (.time_series.points == 8 and .time_series.shorter_points == 7)
  and (.targets.node == [100,301,302,401] and .targets.host == [100])
  and (.targets.container == [301,302,401] and .targets.container_hostname == [301,302])
  and (.targets.legacy_series == [100])
  and (.summary.average == 30)
  and (.changes.interval_text | contains("jump up"))
  and (.comparison.baseline == [10,10,10,10])
  and (.comparison.current == [50,50,50,50])
  and (.comparison.difference == [40,40,40,40])
  and (.comparison.shorter_difference == [40,40,0])
' "${MCP_GRAFANA_REPORT}" > /dev/null || fatal "Grafana results differ from the metric fixtures. Inspect ${MCP_GRAFANA_REPORT}."
