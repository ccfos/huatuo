---
title: MCP Queries
type: docs
description: Query stored metrics, events, traces, and Profiles through MCP
author: HUATUO Team
date: 2026-11-25
weight: 8
---

`huatuo-apiserver` exposes read-only queries at `/v1/mcp` using Streamable HTTP. Configure [MCP read sources](/docs/configuration/huatuo-apiserver-configuration_en.md), then connect with an existing Bearer Token. The interface queries stored data without starting collection or executing host commands.

### Tools

`tools/list` returns only tools with configured sources.

| Tool | Source and current capability |
| --- | --- |
| `search_objects` | Prometheus or ES; discover observed nodes by region and hostname. Supply exactly one of `at` and `window`; ES supports window queries. References identify an observed host in a region, without asserting boot identity or Kubernetes Node UID. |
| `search_observations` | Return metric, event, AutoTracing, and Profile entries with declared query `labels`; use `ids` to select entries. No data queries or label-value enumeration. Declarations do not prove collection coverage. |
| `query_metrics` | Prometheus; `time_series / summary / changes / comparison`. Names are exact native names; an empty list selects all metrics within the requested region, labels, window, and budgets. Labels support only single-value exact matching with `eq`. |
| `query_events` | ES; defaults to the `event` type. Select exact tracer names with `tracer_names`; omit it to query all names. |
| `query_traces` | ES; defaults to `autotracing` and reads existing Huatuo automatic tracing records. |
| `query_profiles` | ES. Supply `selector.object / window / profile_type_id / filters` for sample statistics and function hotspots. `top_n` defaults to 10 and has a maximum of 1000. `sort_by` accepts `self` or `total` and defaults to `total`. |
| `compare_profiles` | ES; two explicit Profile ranges, `match_by=stack`, `normalization=none / total`, and `method=absolute / relative / both`. Compare complete inputs before returning the first `top_n` differences (default 10, maximum 1000). |

`search_objects.fields` currently supports only `region / hostname`; other fields return an `unsupported` tool error.

Event, AutoTracing and on-demand tracing queries accept all stored non-null JSON payloads. `search_observations` declares existing tracer names and types without asserting collection coverage; historical names outside the catalog can also be queried through `tracer_names`. Producers define payload fields and types; queries preserve extension fields and integer precision. Missing or `null` payloads return an error. `search_relations`, Pod identity, lifecycle/state history, distributed request traces, exact raw Profile product references, and container Profile selection are unavailable.

`query_events/query_traces` return `documents[]` with stored host/container metadata, tracer identities, and the original time fields where present (`uploaded_timestamp`, `started_timestamp`, `observed_timestamp`, and `kernel_observed_timestamp`). On either tool, set `"tracer_types": ["tracing"]` to read on-demand tracing. Within the selected node and window, pass a collection’s `tracer_task_id` in `tracer_task_ids` or an individual record’s `tracer_id` in `tracer_ids`. Query issues appear in `query_status.issues`. Producers define the business fields inside `tracer_data`. Use `query_metrics` for independent metric time series and statistics.

By default, `query_traces` returns stored AutoTracing records. For `cpuidle` and `cpusys` records produced by `perf` or `profiler`, the response always keeps the trigger metrics and omits `tracer_data.flamedata`. It includes a `flamegraph_view_url` when `Grafana.DashboardBaseURL` is configured and a link can be built. Published Dload snapshots also include this link when configured. The link uses the record’s `started_timestamp` and `uploaded_timestamp` to set the dashboard range. Link construction errors appear in `query_status.issues`. Historical CPU records with a missing or unknown tool retain their stored payload.

Both links use the same Grafana base URL. A host-only base gets the `/d` prefix. An explicit dashboard prefix such as `/grafana/d` can also be supplied. The `perf` dashboard's data source needs access to the Elasticsearch index containing the trigger record. The `profiler` dashboard's data source needs access to the associated Profile windows.

All query label conditions use `filters`, for example:

```json
{"filters":[{"name":"hostname","operator":"eq","values":[{"kind":"string","string":"node-a"}]}]}
```

Use the names declared in each entry's `labels` and explicitly set `operator` to `eq`. `values` must contain exactly one nonempty string (`kind=string`, with only the `string` member populated). Values retain whitespace and case; regex-shaped strings match literally. Multiple filters use AND; omit `filters` to add no user conditions. Other operators, empty values, multiple values, and non-string values are rejected. Metric baselines and both sides of Profile comparisons follow the same rules. Profile document labels reject the reserved values `*`, `all`, and `All`; only matching samples contribute to the result. Object, region, and label conditions must agree.

`query_profiles` returns `sample_type`, `sample_unit`, `sample_count`, `total_sample_weight`, `hotspots`, and `objects` directly in `profile`. It includes `sample_mode` when the collection mode can be determined. `total_sample_weight` sums the weights of all matching samples and is the denominator for hotspot ratios. Both the sample total and hotspot weights use `sample_unit`. Hotspots merge source lines by function, module, and file. Self weight counts leaf samples, and each hotspot's `total_weight` counts a stack once. Selecting the requested Top N is a normal result and does not create an issue.

`flamegraph_view_url` uses `Grafana.DashboardBaseURL` and links to the flame graph for the same selection. It is omitted when unconfigured, no samples match, or the page cannot express all conditions. The current Grafana page uses an inclusive upload-time range, so links are currently omitted for MCP’s half-open observation windows. MCP no longer returns full stacks, call graphs, or flamegraphs; existing Pyroscope endpoints remain available.

All `query_metrics` modes return the primary query `window`, `definitions`, `series`, and `query_status`. The `time_series` and `changes` modes also return the effective `step_seconds`.

| `mode` | Data in `series[]` |
| --- | --- |
| `time_series` | `points[]` evaluated at the requested step. |
| `summary` | `statistics[]` computed from raw samples in the window. |
| `changes` | `points[]`, `statistics[]`, and `statistic_changes[]`. Each changed series has one detection record with amplitude, patterns, intervals, and policy. Counter growth and resets remain visible. Histogram change analysis is unsupported. |
| `comparison` | `statistics[]` and `comparisons[]`. Each comparison contains one baseline window and its `statistic_changes[]`. This mode requires `baselines` in the request. |

`series[].name` links to `definitions[].name`, which carries the metric's `name`, `help`, `type`, and `unit`. The 22-character `series[].id` is the unpadded Base64URL encoding of the first 16 bytes of the SHA-256 hash of the JSON containing the metric name and full labels. The hash input uses the keys `metric_id` and `labels`, with label names sorted. The same series ID applies across modes, windows, and query steps.

`points[].time` is the evaluation time. The `statistics[]` array contains `min`, `max`, `count`, `avg`, and `stddev` for raw samples in `[start, end)`. The raw sample count can differ from the number of plotted points. An unavailable statistic carries `missing_reason`.

In `comparisons[]`, `baseline_id` and the zero-based `baseline_window_index` locate the request window, which is also returned in `baseline_window`. A unique match includes a `baseline_series_id` reference. A series referenced only as a baseline contains `id`, `name`, and `labels`. Each `statistic_changes[]` entry identifies a `function` and carries `primary_value`, `baseline_value`, `value_change`, and `value_change_ratio` when available. The difference is the primary value minus the baseline value. The ratio divides that difference by the baseline value. With a known metric definition and valid input values, a zero baseline produces a difference and `missing_reason` set to `zero_baseline`. The ratio is omitted. When the metric definition is unavailable, the entry carries both input values and `comparison_incompatible`. When the primary series cannot be uniquely matched, `query_status.issues[]` identifies the relevant baseline window through `request_path`.

With `Grafana.DashboardBaseURL` and the Infinity data source configured, `metrics_view_url` opens the **MCP** dashboard with the query mode selected. The link carries the original query and is omitted if it exceeds 8,000 bytes or the response budget. **Region** comes from the link. **Node** filters by hostname, and **Scope** offers **All**, **Host**, and **Container**. In **Container** scope, use **Container hostname** to narrow the selection. Namespaces distinguish duplicate container hostnames. The Grafana time picker controls the primary window. **Step (seconds)** displays the plotting step and accepts a positive integer override. **Aggregation** draws reference lines from the raw sample statistics, and **Trends & Fluctuations** annotates detected intervals. **Period-over-Period** uses the equal-length window immediately preceding the selected primary window and aligns their starts on the primary timeline. The tooltip shows both values and their difference. Counters display cumulative values by default. **Time Series** and **Period-over-Period** offer **Rate · per second** when at least one selected counter supports rates and the region has a configured scrape interval. Gauges keep their original values. Histogram samples appear as gaps. The Grafana data source requires `POST /v1/grafana/metrics`.

### Example

This request reads window statistics for a metric in one region. Replace the address, token, region, metric name, and window with real deployment values. Clients normally negotiate the protocol and discover tools with `tools/list` first.

```bash
curl -sS --max-time 40 http://localhost:12740/v1/mcp \
  -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'MCP-Protocol-Version: 2025-11-25' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{
    "name":"query_metrics","arguments":{
      "regions":["cn-example"],"names":["<metric_name>"],
      "window":{"start":"2026-11-25T00:00:00Z","end":"2026-11-25T01:00:00Z"},
      "mode":"summary"
    }
  }}'
```

Reuse `objects[].object.ref` from discovery for event, trace, catalog, and Profile queries. Windows use absolute timestamps and `[start,end)`. Event and on-demand tracing samples filter by `observed_timestamp` and AutoTracing records by `started_timestamp`. The `query_profiles` tool applies `selector.window` to each profile window's `observed_timestamp`.

### Interpreting Results

Successful queries return data only in `result.structuredContent`, with `result.content` set to `[]`. Clients must support structured results. `query_status` contains the status of the returned data (`status`), the time the server generated that status (`queried_at`), and any issues affecting the data (`issues`).

- `status=ok`: normal results, successful empty reads, normal pagination, or the requested Top N. Issues with only `impact=limitation` keep this status.
- `status=partial`: at least one issue has `impact=incomplete`; available data is retained. This does not describe object health.
- `issues` is omitted when empty. Its absence does not establish complete historical collection coverage.

Each issue's `path` is a JSON Pointer relative to `structuredContent` and addresses the affected item when available. A metric-level issue can include `name`. A series-level issue can use `series_id` to reference a returned series or change. If both are absent, the issue uses `name` and the full `labels` to identify the series. An issue can name the affected statistic through `function`. `request_path` is a JSON Pointer into the original tool arguments. For example, `/baselines/0/windows/1` identifies a baseline window. Identical issues are deduplicated. A `retryable` value of `true` indicates that a retry may help. Raw backend diagnostics remain internal.

Reasons and impacts are fixed enums with a centrally defined mapping:

| `reason` | `impact` | Meaning |
| --- | --- | --- |
| `execution_timed_out` | `incomplete` | A subquery timed out |
| `execution_failed` | `incomplete` | A subquery failed without a more specific reason |
| `budget_exceeded` | `incomplete` | An internal query, point, or result budget was exhausted |
| `shard_failed` | `incomplete` | One or more storage shards failed |
| `result_window_exceeded` | `incomplete` | A storage result window limit was exceeded |
| `sample_count_insufficient` | `incomplete` | Too few valid samples for the calculation |
| `statistics_invalid` | `incomplete` | Required statistics are missing, non-finite, or inconsistent; backend annotations indicate potentially omitted or altered values |
| `sample_type_unsupported` | `incomplete` | The query cannot process the returned sample type |
| `sample_loss_detected` | `incomplete` | The collector explicitly reported sample loss |
| `sample_timestamp_unavailable` | `limitation` | The original sample timestamp cannot be reliably paired with the evaluation value |
| `definition_unavailable` | `limitation` | Definition metadata is unavailable or ambiguous |
| `stack_frame_unresolved` | `limitation` | Some stack frames could not be resolved to symbols |

For example, an unavailable original timestamp does not invalidate evaluation values:

```json
{"status":"ok","queried_at":"2026-11-28T00:00:00Z","issues":[{"path":"/series","reason":"sample_timestamp_unavailable","impact":"limitation"}]}
```

A point's `time` is its evaluation time and may reuse an older sample. When `sample_time` is unknown, `sample_timestamp_unavailable` describes this limitation. Use these points for trends, not event ordering. Change intervals are approximate.

When missing samples at either edge prevent **Trends & Fluctuations** from locating a change, Grafana retries the analysis over the sample-covered time. The annotation identifies that limited analysis range. The chart uses the selected time window.

Unavailable metric definitions retain an unknown type and `definition_unavailable`. Metric comparisons match by region, metric name, statistic function, and actual values of label names specified by either side. The comparison entry records reasons such as ambiguous matches, missing samples, unknown definitions, and zero baselines. Profile comparison requires complete samples and identifiable stack frames on both sides. `total` normalizes each side to fractions of its total weight.

For collection pagination, pass the returned `next_cursor` as `page.cursor` to the same tool with the same query. Cursors expire after 15 minutes and on service restart. Data updates during a query can affect subsequent pages. Interrupted queries may return partial results without a continuation cursor. On `result_window_exceeded`, narrow the window or add filters before retrying.

Arguments that do not match the tool input schema may return plain error text. A wholly failed query returns no successful data. Tool execution errors set `result.isError=true`; `result.content[0].text` contains a JSON error with `reason / retryable / message`, and `structuredContent` is omitted. HTTP requests exceeding the rate limit return 429; retry later. For output limits, narrow the scope or reduce `page.limit` when the tool supports pagination.

A metric query that fails entirely because a series, point, or evaluation budget was exceeded uses `evaluation_limit_exceeded`, including limits exceeded after combining metrics or windows. Narrow the query or add filters before retrying.
