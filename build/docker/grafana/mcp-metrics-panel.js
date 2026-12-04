// Copyright 2026 The HuaTuo Authors
// SPDX-License-Identifier: Apache-2.0

const mode = "__HUATUO_METRICS_MODE__";
const chart = context.panel.chart;
const host = chart.getDom();
const encodedRequest = new URL(location.href).searchParams.get("var-request");

if (host.huatuoMetrics?.encodedRequest !== encodedRequest) {
  host.huatuoMetrics?.dispose();
  host.huatuoMetrics = createDashboard();
}
host.huatuoMetrics.sync(context);
return host.huatuoMetrics.chartOptions();

function createDashboard() {
  const theme = context.grafana.theme;
  const colors = theme.colors;
  const root = element("div");
  Object.assign(root.style, {
    position: "absolute", inset: "0", zIndex: "2", pointerEvents: "none",
    color: colors.text.primary, font: "inherit",
  });
  const toolbar = element("div");
  Object.assign(toolbar.style, { display: "flex", flexWrap: "wrap", alignItems: "end", gap: "8px 12px" });
  const status = element("div");
  status.setAttribute("role", "status");
  Object.assign(status.style, { margin: "8px 0", color: colors.text.secondary });
  const details = element("div");
  Object.assign(details.style, {
    overflow: "auto", maxHeight: "70%", pointerEvents: "auto",
  });
  root.append(toolbar, status, details);
  host.appendChild(root);

  let original;
  let rateSources = {};
  let problem = "";
  try {
    original = decodeRequest(encodedRequest);
    if (original.mode !== mode) throw new Error("The link belongs to a different query mode.");
    rateSources = JSON.parse(context.grafana.replaceVariables("$" + "{rate_sources:raw}"));
  } catch (error) {
    if (!original || original.mode !== mode) {
      original = undefined;
      problem = error.message;
    }
  }

  let request = original && structuredClone(original);
  let response;
  let queryController;
  let curveController;
  let queryPending = false;
  let curvePending = false;
  let curveProblem = "";
  let lastPanelRequestID;
  let selectedSeriesID;
  let selectedBaselineKey;
  let selectedFunction = "avg";
  let summaryFunction = "";
  let selectedChange = 0;
  let curveStep = original?.step_seconds || 60;
  let display = "raw";
  let expanded = false;
  let curveData = [];
  let zoom = {};
  const curveCache = new Map();

  const rememberZoom = () => {
    zoom = Object.fromEntries((chart.getOption()?.dataZoom || []).map(({ id, start, end }) => [id, { start, end }]));
  };
  const clickChange = (event) => {
    if (mode === "changes" && event.componentType === "markArea" && Number.isInteger(event.data?.intervalIndex)) {
      selectedChange = event.data.intervalIndex;
      refresh();
    }
  };
  chart.on("datazoom", rememberZoom);
  chart.on("click", clickChange);

  function sync(panelContext) {
    if (!original) {
      renderControls();
      return;
    }
    // Grafana runs the inline data source again on refresh, including for fixed windows.
    const panelData = panelContext.panel.data;
    const panelRequest = panelData.request;
    if (panelData.state !== "Done" || !panelRequest?.requestId ||
        panelRequest.requestId === lastPanelRequestID) return;
    lastPanelRequestID = panelRequest.requestId;
    const { from, to } = panelRequest.range;
    const window = { start: from.toISOString(), end: to.toISOString() };
    const key = windowKey(window);
    if (key !== windowKey(request.window)) {
      request.window = key === windowKey(original.window) ? original.window : window;
      zoom = {};
      selectedChange = 0;
    }
    reload();
  }

  function applyMainWindow(window) {
    const sameRange = windowKey(request.window) === windowKey(window);
    request.window = window;
    zoom = {};
    selectedChange = 0;
    if (sameRange) {
      reload();
      return;
    }
    context.grafana.locationService.partial({
      from: String(Date.parse(window.start)), to: String(Date.parse(window.end)),
    });
  }

  async function reload() {
    queryController?.abort();
    curveController?.abort();
    const controller = new AbortController();
    queryController = controller;
    queryPending = true;
    curvePending = false;
    problem = "";
    curveProblem = "";
    response = undefined;
    curveData = [];
    curveCache.clear();
    refresh();
    try {
      const payload = await queryMetrics(request, controller.signal);
      if (controller !== queryController || controller.signal.aborted) return;
      response = payload;
      const candidates = primarySeries();
      if (!candidates.some(({ id }) => id === selectedSeriesID)) selectedSeriesID = candidates[0]?.id;
      selectBaseline();
      if (!canShowRate()) display = "raw";
    } catch (error) {
      if (!controller.signal.aborted) problem = error.message;
    } finally {
      if (controller === queryController && !controller.signal.aborted) {
        queryPending = false;
        refresh();
        refreshCurves();
      }
    }
  }

  function primarySeries() {
    return (response?.series || []).filter((series) => mode !== "comparison" || series.statistics?.length);
  }
  function series() {
    return primarySeries().find(({ id }) => id === selectedSeriesID);
  }
  function definition() {
    return response?.definitions.find(({ name }) => name === series()?.name);
  }
  function selectBaseline() {
    const windows = baselineWindows();
    if (!windows.some((entry) => baselineKey(entry) === selectedBaselineKey)) {
      const next = series()?.comparisons?.[0] || windows[0];
      selectedBaselineKey = next && baselineKey(next);
    }
  }
  function baselineWindows() {
    return (request.baselines || []).flatMap((base) => base.windows.map((window, index) => ({
      baseline_id: base.id, baseline_window_index: index, baseline_window: window,
    })));
  }
  function comparison() {
    return series()?.comparisons?.find((entry) => baselineKey(entry) === selectedBaselineKey);
  }
  function canShowRate() {
    return (mode === "time_series" || (mode === "comparison" && expanded)) &&
      definition()?.type === "counter" && rateSources?.[series()?.labels.region]?.uid;
  }

  async function refreshCurves() {
    curveController?.abort();
    curveData = [];
    curveProblem = "";
    curvePending = false;
    if (!series() || (mode === "comparison" ? !expanded : mode !== "time_series" || display === "raw")) {
      refresh();
      return;
    }
    const step = mode === "comparison" ? curveStep : response.step_seconds;
    const selected = comparison();
    const sides = [{ title: mode === "comparison" ? "Primary" : series().name, window: response.window, series: series() }];
    if (mode === "comparison" && selected) {
      const baseline = response.series.find(({ id }) => id === selected.baseline_series_id);
      sides.push({ title: "Baseline · " + selected.baseline_id, window: selected.baseline_window, series: baseline });
    }
    const controller = new AbortController();
    curveController = controller;
    curvePending = true;
    refresh();
    const results = await Promise.allSettled(sides.map(async (side) => {
      if (!side.series) {
        return { ...side, points: [], error: "No matching baseline series" };
      }
      const key = JSON.stringify([side.series.id, side.window, step, display]);
      let points = curveCache.get(key);
      if (!points) {
        if (display === "rate") {
          points = await queryRate(rateSources[side.series.labels.region], side, step, controller.signal);
        } else {
          const filters = Object.entries(side.series.labels).map(([name, value]) => ({
            name, operator: "eq", values: [{ kind: "string", string: value }],
          }));
          const payload = await queryMetrics({
            regions: [side.series.labels.region], names: [side.series.name], filters,
            window: side.window, mode: "time_series", step_seconds: step, max_series: request.max_series,
          }, controller.signal);
          points = payload.series.find(({ id }) => id === side.series.id)?.points || [];
        }
        if (!controller.signal.aborted) curveCache.set(key, points);
      }
      const error = display === "rate" && !points.some(({ value }) => value != null)
        ? "No rate samples in this window" : "";
      return { ...side, points, error };
    }));
    if (controller !== curveController || controller.signal.aborted) return;
    curveData = results.map((result, i) => result.status === "fulfilled" ? result.value :
      { ...sides[i], points: [], error: result.reason.message });
    curveProblem = curveData.filter((side) => side.error).map((side) => side.title + " · " + side.error).join(" · ");
    curvePending = false;
    refresh();
  }

  function select(label, entries, value, change) {
    const input = field("select");
    input.style.minHeight = "32px";
    input.style.lineHeight = "normal";
    for (const [id, title] of entries) {
      const option = element("option", title);
      option.value = id;
      input.appendChild(option);
    }
    input.value = value;
    input.onchange = () => change(input.value);
    addControl(label, input);
  }
  function button(label, action) {
    const input = field("button", label);
    input.type = "button";
    input.onclick = action;
    toolbar.appendChild(input);
  }
  function addControl(label, input) {
    const wrapper = element("label", label);
    wrapper.style.cssText = "display:grid;gap:3px;font-size:12px;min-width:0";
    wrapper.appendChild(input);
    toolbar.appendChild(wrapper);
  }
  function field(tag, text) {
    const input = element(tag, text);
    Object.assign(input.style, {
      pointerEvents: "auto", color: colors.text.primary, background: colors.background.primary,
      border: "1px solid " + colors.border.medium, borderRadius: "4px", padding: "5px 8px",
      font: "inherit", fontSize: "13px", maxWidth: "100%",
    });
    return input;
  }
  function counterDisplay() {
    const group = element("fieldset");
    group.style.cssText = "display:flex;gap:4px;margin:0;padding:0;border:0";
    group.appendChild(element("legend", "Counter display"));
    for (const [value, label] of [["raw", "Cumulative value"], ["rate", "Per-second rate"]]) {
      const input = field("button", label);
      const active = value === display;
      input.type = "button";
      input.setAttribute("aria-pressed", String(active));
      if (active) {
        input.style.borderColor = colors.primary.main;
        input.style.background = colors.background.secondary;
        input.style.fontWeight = "bold";
      }
      input.onclick = () => {
        if (active) return;
        display = value;
        refreshCurves();
      };
      group.appendChild(input);
    }
    toolbar.appendChild(group);
  }
  function windowEditor(label, window, apply) {
    const start = field("input");
    const end = field("input");
    start.type = end.type = "datetime-local";
    start.step = end.step = "0.001";
    start.value = localDateTime(window.start);
    end.value = localDateTime(window.end);
    addControl(label + " start", start);
    addControl(label + " end", end);
    button("Apply " + label.toLowerCase(), () => {
      const read = (input, originalTime) => input.value === localDateTime(originalTime) ? originalTime :
        (input.value ? new Date(input.value).toISOString() : "");
      const next = { start: read(start, window.start), end: read(end, window.end) };
      if (!next.start || !next.end ||
          (Date.parse(next.start) >= Date.parse(next.end) && (next.start !== window.start || next.end !== window.end))) {
        status.textContent = label + " must have a start before its end.";
        return;
      }
      apply(next);
    });
  }
  function renderControls() {
    toolbar.replaceChildren();
    details.replaceChildren();
    status.textContent = [queryPending ? "Loading metrics…" : problem, curvePending ? "Loading curves…" : curveProblem,
      ...(response?.query_status.issues || []).map(({ reason }) => readableReason(reason))].filter(Boolean).join(" · ");
    if (!original) return;
    windowEditor("Window", request.window, applyMainWindow);
    button("Restore original windows", () => {
      request.baselines = structuredClone(original.baselines);
      applyMainWindow(original.window);
    });
    if (problem) button("Retry", reload);
    if (mode === "time_series" || mode === "changes" || (mode === "comparison" && expanded)) {
      const input = field("input");
      input.type = "number";
      input.min = "1";
      input.step = "1";
      input.value = String(mode === "comparison" ? curveStep : request.step_seconds);
      input.style.width = "100px";
      input.onchange = () => {
        if (!input.checkValidity() || !input.valueAsNumber) return;
        if (mode === "comparison") {
          curveStep = input.valueAsNumber;
          refreshCurves();
        } else {
          request.step_seconds = input.valueAsNumber;
          reload();
        }
      };
      addControl("Step (seconds)", input);
    }
    const candidates = primarySeries();
    if (candidates.length > 1) {
      select("Series", candidates.map((item) => [item.id, seriesTitle(item)]), selectedSeriesID, (id) => {
        selectedSeriesID = id;
        selectedChange = 0;
        selectBaseline();
        if (!canShowRate()) display = "raw";
        refreshCurves();
      });
    } else if (series()) {
      const title = element("div", seriesTitle(series()));
      title.style.cssText = "flex-basis:100%;overflow-wrap:anywhere;font-weight:600";
      toolbar.appendChild(title);
    }
    if (response && !series()) {
      status.textContent = ["No matching series", status.textContent].filter(Boolean).join(" · ");
    }
    if (canShowRate()) counterDisplay();
    if (mode === "summary" && series()) renderStatistics();
    if (mode === "changes" && series()) renderChanges();
    if (mode === "comparison") renderComparison();
  }

  function renderStatistics() {
    const statistics = series().statistics || [];
    if (!statistics.some((stat) => stat.function === summaryFunction)) summaryFunction = "";
    const cards = element("div");
    Object.assign(cards.style, { display: "flex", gap: "10px", flexWrap: "wrap", margin: "14px 0" });
    function updateCards() {
      cards.replaceChildren();
      for (const stat of statistics) {
        if (summaryFunction && stat.function !== summaryFunction) continue;
        const card = element("div");
        Object.assign(card.style, { border: "1px solid " + colors.border.weak, padding: "10px 14px", minWidth: "105px" });
        const label = element("div", statisticLabel(stat.function));
        const value = element("strong", formatValue(stat.value, statisticUnit(stat.function, definition())));
        value.style.fontSize = "20px";
        card.append(label, value);
        if (stat.missing_reason) card.appendChild(element("div", readableReason(stat.missing_reason)));
        cards.appendChild(card);
      }
    }
    select("Statistic", [["", "All statistics"], ...statistics.map(({ function: name }) => [name, statisticLabel(name)])],
      summaryFunction, (value) => {
        summaryFunction = value;
        updateCards();
      });
    updateCards();
    details.appendChild(cards);
  }

  function renderChanges() {
    const change = series().statistic_changes?.[0]?.description;
    if (!change) return;
    const intervals = change.intervals || [];
    if (intervals.length) {
      select("Change interval", intervals.map((window, i) => [String(i), formatWindow(window)]), String(selectedChange), (value) => {
        selectedChange = Number(value);
        refresh();
      });
    }
    const patterns = (change.patterns || []).map(readableReason).join(", ");
    const current = intervals[selectedChange];
    const rows = [patterns, current && formatWindow(current),
      change.amplitude != null && "Amplitude " + formatValue(change.amplitude, metricUnit(definition())),
      change.missing_reasons?.patterns && readableReason(change.missing_reasons.patterns)];
    status.textContent = [status.textContent, ...rows].filter(Boolean).join(" · ");
  }

  function renderComparison() {
    const windows = baselineWindows();
    if (!selectedBaselineKey && windows.length) selectedBaselineKey = baselineKey(windows[0]);
    if (windows.length) {
      select("Baseline", windows.map((entry) => [baselineKey(entry),
        entry.baseline_id + " · " + formatWindow(entry.baseline_window)]), selectedBaselineKey, (key) => {
        selectedBaselineKey = key;
        zoom = {};
        refreshCurves();
      });
    }
    const selected = comparison();
    const window = windows.find((entry) => baselineKey(entry) === selectedBaselineKey);
    const base = request.baselines?.find(({ id }) => id === window?.baseline_id);
    const index = window?.baseline_window_index ?? 0;
    if (base?.windows[index]) {
      windowEditor("Baseline", base.windows[index], (window) => {
        base.windows[index] = window;
        reload();
      });
    }
    if (!selected && !queryPending && response) {
      status.textContent = ["No comparison for the selected series", status.textContent].filter(Boolean).join(" · ");
    }
    if (!selected) {
      return;
    }
    select("Statistic", selected.statistic_changes.map(({ function: name }) => [name, statisticLabel(name)]),
      selectedFunction, (value) => {
        selectedFunction = value;
        refresh();
      });
    button(expanded ? "Hide curves" : "Show curves", () => {
      expanded = !expanded;
      refreshCurves();
    });
    const entry = selected.statistic_changes.find(({ function: name }) => name === selectedFunction);
    if (entry) {
      const parts = ["Difference " + formatValue(entry.value_change, statisticUnit(entry.function, definition())),
        "Relative change " + formatPercent(entry.value_change_ratio), entry.missing_reason && readableReason(entry.missing_reason)];
      status.textContent = [...parts, status.textContent].filter(Boolean).join(" · ");
    }
  }

  function refresh() {
    if (chart.isDisposed()) return;
    renderControls();
    chart.setOption(chartOptions(), { notMerge: true });
  }

  function chartOptions() {
    const options = {
      animation: false,
      textStyle: { color: colors.text.primary, fontFamily: theme.typography.fontFamily },
      tooltip: { trigger: "axis", renderMode: "richText", confine: true },
      grid: [], xAxis: [], yAxis: [], dataZoom: [], series: [],
    };
    const item = series();
    if (!item || mode === "summary") return options;
    const top = toolbar.offsetHeight + status.offsetHeight + 44;
    const height = Math.max(150, chart.getHeight() - top - 34);
    const unit = metricUnit(definition());
    const rateUnit = (unit || "units") + "/s";
    if (mode === "comparison") {
      const entry = comparison()?.statistic_changes.find(({ function: name }) => name === selectedFunction);
      if (entry) {
        const barHeight = expanded ? height * 0.24 : height - 12;
        options.grid.push({ top, height: barHeight, left: 70, right: 28, containLabel: true });
        options.xAxis.push({ type: "category", data: ["Baseline", "Primary"] });
        options.yAxis.push({ type: "value", name: statisticUnit(entry.function, definition()) });
        options.series.push({ type: "bar", barMaxWidth: 72, data: [
          { value: entry.baseline_value ?? null, itemStyle: { color: colors.primary.main } },
          { value: entry.primary_value ?? null, itemStyle: { color: colors.success.main } },
        ] });
        const curveHeight = height * 0.23;
        if (expanded) {
          curveData.forEach((side, i) => addCurve(options, side, top + barHeight + 36 + i * (curveHeight + 38),
            curveHeight, display === "rate" ? rateUnit : unit));
        }
      }
    } else {
      const side = display === "rate"
        ? (curveData[0] || { title: item.name, window: response.window, points: [] })
        : { title: item.name, window: response.window, points: item.points || [] };
      addCurve(options, side, top, height, display === "rate" ? rateUnit : unit);
      if (mode === "changes") {
        const intervals = item.statistic_changes?.[0]?.description.intervals || [];
        options.series[0].markArea = {
          data: intervals.map((window, i) => [
            { xAxis: Date.parse(window.start), intervalIndex: i, name: formatWindow(window),
              itemStyle: { color: colors.warning.main, opacity: i === selectedChange ? 0.30 : 0.13 } },
            { xAxis: Date.parse(window.end) },
          ]),
        };
      }
    }
    return options;
  }

  function addCurve(options, side, top, height, unit) {
    const index = options.grid.length;
    const id = "window-" + index;
    options.grid.push({ top, height, left: 70, right: 28, containLabel: true });
    options.xAxis.push({
      type: "time", gridIndex: index, min: Date.parse(side.window.start), max: Date.parse(side.window.end),
      axisLabel: { hideOverlap: true },
    });
    const axisTitle = mode === "comparison" ? [side.title, unit].filter(Boolean).join(" · ") : unit;
    options.yAxis.push({ type: "value", gridIndex: index, name: axisTitle, scale: true });
    options.dataZoom.push({ id, type: "inside", xAxisIndex: index, ...zoom[id] });
    options.series.push({
      name: side.title, type: "line", xAxisIndex: index, yAxisIndex: index,
      showSymbol: side.points.length < 2, connectNulls: false,
      data: side.points.map(({ time, value }) => [Date.parse(time), value ?? null]),
      itemStyle: { color: index <= 1 ? colors.primary.main : colors.success.main },
    });
    const missing = [...new Set(side.points.map((point) => point.missing_reason).filter(Boolean))];
    if (missing.length && !status.textContent.includes(readableReason(missing[0]))) {
      status.textContent = [status.textContent, ...missing.map(readableReason)].filter(Boolean).join(" · ");
    }
  }

  function dispose() {
    queryController?.abort();
    curveController?.abort();
    chart.off("datazoom", rememberZoom);
    chart.off("click", clickChange);
    root.remove();
  }

  return { encodedRequest, sync, chartOptions, dispose };
}

function element(tag, text) {
  const node = document.createElement(tag);
  if (text !== undefined) node.textContent = text;
  return node;
}
function windowKey(window) {
  return Date.parse(window.start) + ":" + Date.parse(window.end);
}
function baselineKey(entry) {
  return JSON.stringify([entry.baseline_id, entry.baseline_window_index]);
}
function localDateTime(time) {
  const date = new Date(time);
  return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, -1)
    .replace(/(\.\d*?[1-9])0+$|\.0+$/, "$1").replace(/:00$/, "");
}
function formatWindow(window) {
  return new Date(window.start).toLocaleString() + " – " + new Date(window.end).toLocaleString();
}
function seriesTitle(series) {
  return series.name + " · " + Object.entries(series.labels).sort()
    .map(([key, value]) => key + "=" + value).join(", ");
}
function statisticLabel(name) {
  return ({ min: "Minimum", max: "Maximum", count: "Sample count", avg: "Average", stddev: "Standard deviation" })[name] || name;
}
function statisticUnit(name, definition) {
  return name === "count" ? "samples" : metricUnit(definition);
}
function metricUnit(definition) {
  return definition?.unit || definition?.name.match(/_(bytes|seconds|meters|joules|volts|amperes)(?:_total)?$/)?.[1] || "";
}
function formatValue(value, unit) {
  return value == null ? "—" : [new Intl.NumberFormat(undefined, { maximumSignificantDigits: 6 }).format(value), unit]
    .filter(Boolean).join(" ");
}
function formatPercent(value) {
  return value == null ? "—" : new Intl.NumberFormat(undefined, { style: "percent", maximumFractionDigits: 2 }).format(value);
}
function readableReason(value) {
  if (value === "sample_type_unsupported") return "Unsupported sample type (native histogram)";
  return value.replaceAll("_", " ");
}
