// Copyright 2026 The HuaTuo Authors
// SPDX-License-Identifier: Apache-2.0

const { spawn } = require("node:child_process");
const { once } = require("node:events");
const { mkdtempSync, readFileSync, rmSync } = require("node:fs");
const { join } = require("node:path");
const { setTimeout: delay } = require("node:timers/promises");

const [chromium, workspace] = process.argv.slice(2);
const profile = mkdtempSync(join(workspace, "chromium."));
const browser = spawn(chromium, [
  "--headless=new", "--no-sandbox", "--disable-dev-shm-usage", "--disable-background-networking",
  "--remote-debugging-pipe", "--window-size=1440,1100", "--user-data-dir=" + profile,
], { stdio: ["ignore", "ignore", "inherit", "pipe", "pipe"] });
const browserClosed = once(browser, "close").catch(() => {});
const pending = new Map();
const calls = [];
const rates = [];
const exceptions = [];
let sequence = 0;
let sessionId;
let buffer = "";

function send(method, params, session) {
  const id = ++sequence;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    browser.stdio[3].write(JSON.stringify({ id, method, params, sessionId: session }) + "\0");
  });
}

browser.on("exit", (code) => {
  for (const { reject } of pending.values()) reject(new Error("Chromium exited with status " + code));
});
browser.on("error", (error) => {
  for (const { reject } of pending.values()) reject(error);
});
browser.stdio[4].setEncoding("utf8").on("data", (chunk) => {
  buffer += chunk;
  let end;
  while ((end = buffer.indexOf("\0")) !== -1) {
    const { id, result, error, method, params } = JSON.parse(buffer.slice(0, end));
    buffer = buffer.slice(end + 1);
    if (id) {
      const request = pending.get(id);
      pending.delete(id);
      if (error) request.reject(new Error(error.message));
      else request.resolve(result);
    } else if (method === "Runtime.exceptionThrown") {
      exceptions.push(params.exceptionDetails.exception?.description || params.exceptionDetails.text);
    } else if (method === "Network.requestWillBeSent") {
      const request = params.request;
      const url = new URL(request.url);
      if (url.pathname.endsWith("/api/ds/query") && request.postData) {
        for (const query of JSON.parse(request.postData).queries || []) {
          if (query.url_options?.data) {
            const rpc = JSON.parse(query.url_options.data);
            if (rpc.params?.name === "query_metrics") calls.push(rpc.params.arguments);
          }
        }
      }
      if (url.pathname.endsWith("/api/v1/query_range") && url.searchParams.get("query")?.startsWith("rate(")) {
        rates.push(Object.fromEntries(url.searchParams));
      }
    }
  }
});

async function evaluate(fn, ...args) {
  const expression = "(" + fn.toString() + ")(" + args.map((arg) => JSON.stringify(arg)).join(",") + ")";
  const reply = await send("Runtime.evaluate", { expression, returnByValue: true }, sessionId);
  if (reply.exceptionDetails) {
    throw new Error(reply.exceptionDetails.exception?.description || reply.exceptionDetails.text);
  }
  return reply.result.value;
}

function pageState() {
  const owner = [...document.querySelectorAll("[_echarts_instance_]")].find((node) => node.huatuoMetrics);
  const options = owner?.huatuoMetrics.chartOptions();
  const controls = owner ? [...owner.querySelectorAll("button[aria-pressed=true]")] : [];
  const selectedRate = controls.some((button) => button.textContent === "Per-second rate");
  return {
    cards: owner ? [...owner.querySelectorAll("strong")].map(({ textContent }) => textContent) : [],
    lines: options?.series.filter(({ type }) => type === "line").map(({ data }) => data.map(([, value]) => value)) || [],
    bars: options?.series.find(({ type }) => type === "bar")?.data.map(({ value }) => value) || [],
    bands: options?.series[0]?.markArea?.data.length || 0,
    previousIntervalControl: !!owner?.querySelector("[data-before-interval-click]"),
    axes: options?.yAxis.map(({ name }) => name) || [],
    selectedRate,
    status: owner?.querySelector("[role=status]")?.textContent || document.body?.innerText.slice(-1000),
  };
}

async function waitFor(label, condition) {
  const deadline = Date.now() + 12000;
  while (Date.now() < deadline) {
    const state = await evaluate(pageState).catch(() => null);
    if (state && condition(state)) return state;
    await delay(100);
  }
  throw new Error(label + " timed out. " + JSON.stringify({
    state: await evaluate(pageState).catch(() => null),
    calls, rates, exceptions: exceptions.slice(-3),
  }));
}

function click(label) {
  return evaluate((text) => {
    const button = [...document.querySelectorAll("button")].find((node) => node.textContent.trim() === text);
    if (!button) throw new Error("Button not found: " + text);
    button.click();
  }, label);
}

function select(label, value) {
  return evaluate((text, option) => {
    const control = [...document.querySelectorAll("label")].find((node) => node.firstChild?.textContent === text)
      ?.querySelector("select");
    control.value = option;
    control.dispatchEvent(new Event("change"));
  }, label, value);
}

function shiftWindowBoundary(label, boundary, minutes) {
  return evaluate((name, edge, offset) => {
    const control = [...document.querySelectorAll("label")].find((node) => node.firstChild?.textContent === name + " " + edge)
      .querySelector("input");
    const date = new Date(control.value);
    date.setMinutes(date.getMinutes() + offset);
    control.value = new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, -1);
    [...document.querySelectorAll("button")].find((button) =>
      button.textContent === "Apply " + name.toLowerCase()).click();
  }, label, boundary, minutes);
}

async function clickFirstChange() {
  const point = await evaluate(() => {
    const owner = [...document.querySelectorAll("[_echarts_instance_]")].find((node) => node.huatuoMetrics);
    const options = owner.huatuoMetrics.chartOptions();
    const { left, right, top, height } = options.grid[0];
    const { min, max } = options.xAxis[0];
    const [start, end] = options.series[0].markArea.data[0];
    const offset = ((start.xAxis + end.xAxis) / 2 - min) / (max - min);
    const rect = owner.getBoundingClientRect();
    const control = [...owner.querySelectorAll("label")].find((node) => node.firstChild?.textContent === "Change interval");
    control.setAttribute("data-before-interval-click", "");
    return {
      x: rect.left + left + (rect.width - left - right) * offset,
      y: rect.top + top + height / 2,
    };
  });
  await send("Input.dispatchMouseEvent", { type: "mousePressed", button: "left", clickCount: 1, ...point }, sessionId);
  await send("Input.dispatchMouseEvent", { type: "mouseReleased", button: "left", clickCount: 1, ...point }, sessionId);
}

async function visit(mode, condition) {
  const { metrics_view_url } = JSON.parse(readFileSync(join(workspace, mode + ".json"), "utf8"));
  calls.length = rates.length = exceptions.length = 0;
  const { errorText } = await send("Page.navigate", { url: metrics_view_url }, sessionId);
  if (errorText) throw new Error(errorText);
  return waitFor(mode, (state) => calls.some((call) => call.mode === mode) && condition(state));
}

async function main() {
  const { targetId } = await send("Target.createTarget", { url: "about:blank" });
  ({ sessionId } = await send("Target.attachToTarget", { targetId, flatten: true }));
  await send("Page.enable", {}, sessionId);
  await send("Runtime.enable", {}, sessionId);
  await send("Network.enable", { maxPostDataSize: 200000 }, sessionId);

  const report = {};
  const timeSeries = await visit("time_series", (state) => state.lines[0]?.length);
  const initial = calls[0];
  let before = calls.length;
  await click("Refresh");
  await waitFor("fixed-window refresh", (state) => calls.length > before && state.lines[0]?.length);
  const refreshed = calls[before];
  before = calls.length;
  await shiftWindowBoundary("Window", "start", 1);
  await waitFor("new time window", (state) => calls.length > before && state.lines[0]?.length);
  const edited = calls[before];
  await click("Per-second rate");
  const rate = await waitFor("Counter rate", (state) => rates.length && state.selectedRate && state.lines[0]?.length);
  let beforeRates = rates.length;
  await click("Restore original windows");
  await waitFor("original Counter window", (state) => rates.length > beforeRates && state.selectedRate && state.lines[0]?.length);
  beforeRates = rates.length;
  // Only the first raw sample is inside the first minute, so rate has no values.
  await shiftWindowBoundary("Window", "end", -7);
  const emptyRate = await waitFor("empty rate window", (state) => rates.length > beforeRates && state.selectedRate &&
    state.lines.length === 1 && !state.status.includes("Loading curves"));
  report.time_series = {
    initial, refreshed, edited, raw: timeSeries.lines[0], rate: rate.lines[0], rate_unit: rate.axes[0],
    empty_rate_points: emptyRate.lines[0].length, empty_rate_status: emptyRate.status,
  };

  await visit("summary", (state) => state.cards.length > 1);
  await select("Statistic", "avg");
  const summary = await waitFor("Average card", (state) => state.cards.length === 1);
  report.summary = { cards: summary.cards, calls: calls.length };

  const changes = await visit("changes", (state) => state.bands > 0);
  await clickFirstChange();
  const changeDetails = await waitFor("change interval click", (state) => state.bands > 0 && !state.previousIntervalControl);
  report.changes = { bands: changes.bands, detail: changeDetails.status };

  await visit("comparison", (state) => state.bars.length === 2);
  const comparison = calls[0];
  await click("Show curves");
  const curves = await waitFor("comparison curves", (state) => state.lines.filter((line) => line.length).length === 2);
  await select("Baseline", JSON.stringify(["halves", 1]));
  before = calls.length;
  await shiftWindowBoundary("Baseline", "start", 1);
  await waitFor("independent baseline edit", (state) => calls.slice(before).some((call) => call.mode === "comparison") &&
    state.lines.filter((line) => line.length).length === 2);
  const baselineEdited = calls.slice(before).find((call) => call.mode === "comparison");
  await click("Per-second rate");
  const comparisonRate = await waitFor("comparison rates", (state) => rates.length >= 2 && state.selectedRate &&
    state.lines.filter((line) => line.length).length === 2);
  const comparisonRateRequests = rates.slice();
  before = calls.length;
  beforeRates = rates.length;
  await click("Refresh");
  await waitFor("comparison refresh", (state) => calls.slice(before).some((call) => call.mode === "comparison") &&
    rates.length >= beforeRates + 2 && state.selectedRate && state.lines.filter((line) => line.length).length === 2);
  const comparisonRefreshed = calls.slice(before).find((call) => call.mode === "comparison");
  const refreshedRateCount = rates.length - beforeRates;
  await select("Baseline", JSON.stringify(["halves", 0]));
  await waitFor("first baseline rates", (state) => state.lines.filter((line) => line.length).length === 2);
  beforeRates = rates.length;
  await shiftWindowBoundary("Baseline", "end", -3);
  const emptyBaseline = await waitFor("empty baseline rate", (state) => rates.length >= beforeRates + 2 && state.selectedRate &&
    state.lines.length === 2 && !state.status.includes("Loading curves"));
  report.comparison = {
    initial: comparison, curves: curves.lines.map((line) => line.length), baseline_edited: baselineEdited,
    rate_requests: comparisonRateRequests, rate_lengths: comparisonRate.lines.map((line) => line.length),
    refreshed: comparisonRefreshed, refresh_rate_count: refreshedRateCount,
    empty_baseline_points: emptyBaseline.lines[1].length, primary_points: emptyBaseline.lines[0].length,
    empty_baseline_status: emptyBaseline.status,
  };
  console.log(JSON.stringify(report, null, 2));
}

main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
}).finally(async () => {
  if (browser.exitCode === null && browser.signalCode === null) {
    await send("Browser.close").catch(() => browser.kill());
  }
  await browserClosed;
  rmSync(profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
});
