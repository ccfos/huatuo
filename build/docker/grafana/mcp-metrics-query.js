// Copyright 2026 The HuaTuo Authors
// SPDX-License-Identifier: Apache-2.0

function decodeRequest(encoded) {
  if (!encoded) throw new Error("Open this dashboard from a HuaTuo query_metrics link.");
  const bytes = Uint8Array.from(atob(encoded.replaceAll("-", "+").replaceAll("_", "/")), (char) => char.charCodeAt(0));
  const request = JSON.parse(new TextDecoder().decode(bytes));
  if (!request || typeof request !== "object" || !request.regions?.length ||
      !Number.isFinite(Date.parse(request.window?.start)) || !Number.isFinite(Date.parse(request.window?.end))) {
    throw new Error("The HuaTuo metrics link has invalid query arguments.");
  }
  return request;
}

async function queryMetrics(request, signal) {
  const rpc = { jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "query_metrics", arguments: request } };
  const result = await grafanaQuery("api/ds/query", signal, {
    from: String(Date.parse(request.window.start)),
    to: String(Date.parse(request.window.end)),
    queries: [{
      refId: "A",
      datasource: { uid: "huatuo-mcp-metrics", type: "yesoreyeram-infinity-datasource" },
      type: "json", parser: "backend", source: "url", format: "table", url: "/v1/mcp",
      url_options: { method: "POST", body_type: "raw", body_content_type: "application/json", data: JSON.stringify(rpc) },
      root_selector: "[]",
    }],
  });
  const query = result.results?.A;
  // Infinity preserves the RPC envelope in frame metadata, including error responses.
  const payload = query?.frames?.[0]?.schema?.meta?.custom?.data;
  if (!payload) throw new Error(query?.error || "Grafana returned no MCP response.");
  const rpcResponse = typeof payload === "string" ? JSON.parse(payload) : payload;
  if (rpcResponse.error) throw new Error(rpcResponse.error.message || "MCP request failed.");
  if (rpcResponse.result?.isError) {
    let message = rpcResponse.result.content?.find(({ type }) => type === "text")?.text;
    try { message = JSON.parse(message).message || message; } catch { /* MCP content can be ordinary text. */ }
    throw new Error(message || "MCP metrics query failed.");
  }
  const content = rpcResponse.result?.structuredContent;
  if (!content) throw new Error("The MCP metrics response has no structured content.");
  return content;
}

async function queryRate(source, side, step, signal) {
  const labelEntries = Object.entries(side.series.labels);
  if (!source?.uid || !Number.isInteger(source.scrapeIntervalSeconds) || source.scrapeIntervalSeconds <= 0 ||
      !/^[a-zA-Z_:][a-zA-Z0-9_:]*$/.test(side.series.name) ||
      labelEntries.some(([key]) => !/^[a-zA-Z_][a-zA-Z0-9_]*$/.test(key))) {
    throw new Error("No usable Prometheus source for the selected series.");
  }
  const selector = side.series.name + "{" + labelEntries.map(([key, value]) => key + "=" + JSON.stringify(value)).join(",") + "}";
  const lookback = Math.max(step + source.scrapeIntervalSeconds, 4 * source.scrapeIntervalSeconds);
  const params = new URLSearchParams({
    query: "rate(" + selector + "[" + lookback + "s])",
    start: String(ceilTimestampMs(side.window.start) / 1000),
    end: String((ceilTimestampMs(side.window.end) - 1) / 1000),
    step: String(step),
  });
  const path = "api/datasources/proxy/uid/" + encodeURIComponent(source.uid) + "/api/v1/query_range";
  const result = await grafanaQuery(path + "?" + params, signal);
  if (result.status !== "success") throw new Error(result.error || "Prometheus rate query failed.");
  const matching = result.data.result.find(({ metric }) => {
    const labels = Object.entries(metric).filter(([key]) => key !== "__name__");
    return labels.length === labelEntries.length && labels.every(([key, value]) => side.series.labels[key] === value);
  });
  return (matching?.values || []).map(([timestamp, value]) => ({
    time: new Date(timestamp * 1000).toISOString(),
    value: Number.isFinite(Number(value)) ? Number(value) : null,
  }));
}

async function grafanaQuery(path, signal, body) {
  const options = { signal };
  if (body) {
    options.method = "POST";
    options.headers = { "Content-Type": "application/json" };
    options.body = JSON.stringify(body);
  }
  const response = await fetch(new URL(path, document.baseURI), options);
  const json = await response.json();
  if (!response.ok) throw new Error(json.message || "Grafana data query failed (HTTP " + response.status + ").");
  return json;
}

function ceilTimestampMs(time) {
  const fraction = time.match(/\.(\d+)/)?.[1] || "";
  return Date.parse(time) + (/[1-9]/.test(fraction.slice(3)) ? 1 : 0);
}
