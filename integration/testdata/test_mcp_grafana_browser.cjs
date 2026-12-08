// Copyright 2026 The HuaTuo Authors
// SPDX-License-Identifier: Apache-2.0

const { spawn } = require("node:child_process");
const { createHash } = require("node:crypto");
const { mkdtempSync, readFileSync, rmSync } = require("node:fs");
const { join } = require("node:path");
const { setTimeout: delay } = require("node:timers/promises");

const [chromium, workspace] = process.argv.slice(2);
const profile = mkdtempSync(join(workspace, "chromium."));
const commandTimeoutMs = 10000;
const browserCloseTimeoutMs = 3000;
const browser = spawn(chromium, [
  // The dashboard uses 2D canvas. Both 3D paths can try to load GLES in CI.
  "--disable-gpu", "--disable-software-rasterizer",
  "--headless=new", "--no-sandbox", "--disable-dev-shm-usage", "--disable-background-networking",
  "--remote-debugging-pipe", "--window-size=1440,1100", "--user-data-dir=" + profile,
], { stdio: ["ignore", "ignore", "inherit", "pipe", "pipe"] });
const cdpInput = browser.stdio[3];
const cdpOutput = browser.stdio[4];
const browserClosed = new Promise((resolve) => browser.once("close", resolve));
const pending = new Map();
const queryResponses = new Set();
const comparisons = [];
let sequence = 0;
let sessionId;
let buffer = "";

function send(method, params, session) {
  const id = ++sequence;
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => finish(`no response in ${commandTimeoutMs} ms`), commandTimeoutMs);
    function finish(reason, result) {
      if (!pending.delete(id)) return;
      clearTimeout(timer);
      if (reason !== undefined) reject(new Error(`CDP ${method}: ${reason}`));
      else resolve(result);
    }
    pending.set(id, finish);
    cdpInput.write(JSON.stringify({ id, method, params, sessionId: session }) + "\0", (error) => {
      if (error) finish(error.message);
    });
  });
}

function failPending(reason) {
  for (const finish of pending.values()) finish(reason);
}

browser.once("exit", (code, signal) => failPending(`Chromium exited (${signal ?? code})`));
for (const stream of [browser, cdpInput, cdpOutput]) {
  stream.on("error", (error) => failPending(error.message));
}
cdpOutput.setEncoding("utf8").on("data", (chunk) => {
  buffer += chunk;
  let end;
  while ((end = buffer.indexOf("\0")) !== -1) {
    const { id, result, error, method, params } = JSON.parse(buffer.slice(0, end));
    buffer = buffer.slice(end + 1);
    if (id) {
      pending.get(id)?.(error?.message, result);
    } else if (method === "Network.responseReceived" && params.response.status === 200 &&
      new URL(params.response.url).pathname.endsWith("/api/ds/query")) {
      queryResponses.add(params.requestId);
    } else if (method === "Network.loadingFinished" && queryResponses.delete(params.requestId)) {
      send("Network.getResponseBody", {requestId: params.requestId}, sessionId).then((reply) => {
	const frames = Object.values(JSON.parse(reply.body).results || {}).flatMap(({ frames = [] }) => frames);
	for (const frame of frames) {
	  comparisons.push(Object.fromEntries(frame.schema.fields.map((field, i) => [field.name, frame.data.values[i]])));
	}
      }).catch((error) => console.error("Read Grafana data source response:", error.message));
    }
  }
});

async function evaluate(fn) {
  const expression = `(${fn})()`;
  const reply = await send("Runtime.evaluate", { expression, returnByValue: true }, sessionId);
  if (reply.exceptionDetails) {
    throw new Error(reply.exceptionDetails.exception?.description || reply.exceptionDetails.text);
  }
  return reply.result.value;
}

async function waitFor(label, check) {
  // Navigation can invalidate the execution context between polls.
  const navigationError = /^CDP Runtime\.evaluate: (Execution context was destroyed|Cannot find (default )?(execution )?context|Inspected target navigated or closed)/;
  const deadline = Date.now() + 20000;
  let state;
  while (Date.now() < deadline) {
    state = await evaluate(() => ({
      text: document.body?.innerText || "",
      charts: document.querySelectorAll(".uplot canvas").length,
      markers: [...document.querySelectorAll("[data-testid*='annotation-marker']")]
	.map((item) => {
	  const box = item.getBoundingClientRect();
	  return { x: box.x + box.width / 2, y: box.y + box.height / 2 };
	}),
    })).catch((error) => {
      if (!navigationError.test(error.message)) throw error;
      return null;
    });
    const value = state && check(state);
    if (value) return value;
    await delay(100);
  }
  throw new Error(label + " did not render: " + JSON.stringify({ state, comparisons }).slice(-5000));
}

async function visit(mode, changeURL, responseName = mode) {
  const { metrics_view_url } = JSON.parse(readFileSync(join(workspace, responseName + ".json"), "utf8"));
  const url = new URL(metrics_view_url);
  if (!url.pathname.endsWith("/d/huatuo-mcp-metrics") || url.searchParams.get("var-mode") !== mode) {
    throw new Error("Expected the shared MCP dashboard in mode " + mode);
  }
  changeURL?.(url);
  queryResponses.clear();
  comparisons.length = 0;
  const { errorText } = await send("Page.navigate", { url: url.href }, sessionId);
  if (errorText) throw new Error(errorText);
}

function seriesFrame(length) {
  return comparisons.find((frame) => Array.isArray(frame.Time) && frame.Time.length === length && Array.isArray(frame.Value));
}

function seriesValues(frame, name) {
  return frame?.Value?.filter((_, i) => frame.Series?.[i] === name);
}

async function targetValues(filters, expected) {
  await visit("time_series", (url) => {
    for (const [name, value] of Object.entries(filters)) url.searchParams.set("var-" + name, value);
  }, "targets");
  return waitFor("metric label filters " + JSON.stringify(filters), (state) => {
    if (state.charts !== 1 || !state.text.includes("Container hostname")) return;
    const values = [...new Set(comparisons.flatMap((frame) => frame.Value || []))].sort((a, b) => a - b);
    if (values.join(",") === expected.join(",")) return values;
  });
}

async function main() {
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  ({ sessionId } = await send("Target.attachToTarget", { targetId, flatten: true }));
  await send("Network.enable", {}, sessionId);

  await visit("time_series");
  const points = await waitFor("two native time series panels", (state) =>
    state.charts === 2 && state.text.includes("mcp_counter_total") && state.text.includes("mcp_percent") && seriesFrame(8)?.Time.length);
  await visit("time_series", (url) => url.searchParams.set("from", String(Date.parse("2025-01-01T00:01:00Z"))));
  const shorterPoints = await waitFor("shorter native time series window", (state) =>
    state.charts === 2 && seriesFrame(7)?.Time.length);

  const node = Buffer.from("node-a").toString("base64url");
  const containerHostname = ["web", "prod"].map((part) => Buffer.from(part).toString("base64url")).join(".");
  const legacySeries = createHash("sha256").update(JSON.stringify({
    metric_id: "", labels: { hostname: "node-a", region: "test" },
  })).digest().subarray(0, 16).toString("base64url");
  const targets = {
    node: await targetValues({ node }, [100, 301, 302, 401]),
    host: await targetValues({ node, scope: "host" }, [100]),
    container: await targetValues({ node, scope: "container" }, [301, 302, 401]),
    container_hostname: await targetValues({ node, scope: "container", container_hostname: containerHostname }, [301, 302]),
    legacy_series: await targetValues({ series: legacySeries }, [100]),
  };

  await visit("summary");
  const average = await waitFor("native summary reference lines", (state) =>
    state.charts === 1 && ["Average", "Minimum", "Maximum"].every((name) => state.text.includes(name)) &&
      comparisons.flatMap((frame) => seriesValues(frame, "Average · node-a") || []).find((value) => value === 30));

  await visit("changes");
  const marker = await waitFor("native change interval", (state) => state.charts === 1 && state.markers[0]);
  await send("Input.dispatchMouseEvent", { type: "mouseMoved", ...marker }, sessionId);
  const intervalText = await waitFor("change annotation tooltip", (state) => state.text.includes("jump up") && state.text);

  await visit("changes", (url) => url.searchParams.set("from", String(Date.parse("2024-12-31T23:56:00Z"))));
  const coveredMarker = await waitFor("change interval with missing leading samples", (state) =>
    state.charts === 1 && state.markers[0]);
  await send("Input.dispatchMouseEvent", { type: "mouseMoved", ...coveredMarker }, sessionId);
  await waitFor("covered analysis tooltip", (state) =>
    state.text.includes("jump up") && state.text.includes("Analysis limited to sample-covered time"));

  await visit("comparison");
  const comparison = await waitFor("native aligned comparison", (state) =>
    state.charts === 1 && !state.text.includes("Baseline window") &&
      comparisons.find((frame) => seriesValues(frame, "Difference")?.[0] === 40));
  const point = await evaluate(() => {
    const plot = document.querySelector(".uplot .u-over").getBoundingClientRect();
    return { x: plot.left + plot.width / 2, y: plot.top + plot.height / 2 };
  });
  await send("Input.dispatchMouseEvent", { type: "mouseMoved", ...point }, sessionId);
  await waitFor("comparison difference tooltip", (state) =>
    [/Baseline\s+10(?:\.0+)?\s*%/, /Current\s+50(?:\.0+)?\s*%/, /Difference\s+40(?:\.0+)?\s+pp/]
      .every((pattern) => pattern.test(state.text)));

  await visit("comparison", (url) => {
    url.searchParams.set("from", String(Date.parse("2025-01-01T00:05:00Z")));
    url.searchParams.set("var-baseline", "1");
  });
  const shorter = await waitFor("baseline follows the selected time range", (state) =>
    state.charts === 1 && comparisons.find((frame) =>
      seriesValues(frame, "Difference")?.join(",") === "40,40,0"));
  console.log(JSON.stringify({
    time_series: { metrics: ["mcp_percent", "mcp_counter_total"], points, shorter_points: shorterPoints },
    targets,
    summary: { average },
    changes: { interval_text: intervalText },
    comparison: { baseline: seriesValues(comparison, "Baseline"), current: seriesValues(comparison, "Current"),
      difference: seriesValues(comparison, "Difference"), shorter_difference: seriesValues(shorter, "Difference") },
  }));
}

main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
}).finally(async () => {
  const closeTimer = setTimeout(() => {
    console.error(`Chromium did not close in ${browserCloseTimeoutMs} ms`);
    process.exitCode = 1;
    browser.kill("SIGKILL");
    cdpInput.destroy();
    cdpOutput.destroy();
  }, browserCloseTimeoutMs);
  // Chromium can close the pipe before replying to Browser.close.
  if (cdpInput.writable) send("Browser.close").catch(() => {});
  await browserClosed;
  clearTimeout(closeTimer);
  rmSync(profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
});
