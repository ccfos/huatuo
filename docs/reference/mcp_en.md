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
| `query_profiles` | ES; supply `selector.object / window / profile_type_id / filters` for a summary and function hotspots. `top_n`: default 10, maximum 1000. `sort_by=self / total`, default `total`. |
| `compare_profiles` | ES; two explicit Profile ranges, `match_by=stack`, `normalization=none / total`, and `method=absolute / relative / both`. Compare complete inputs before returning the first `top_n` differences (default 10, maximum 1000). |

`search_objects.fields` currently supports only `region / hostname`; other fields return an `unsupported` tool error.

Events and AutoTracing accept all stored non-null JSON payloads. `search_observations` declares existing tracer names and types without asserting collection coverage; historical names outside the catalog can also be queried through `tracer_names`. Producers define payload fields and types; queries preserve extension fields and integer precision. Missing or `null` payloads return an error. `search_relations`, Pod identity, lifecycle/state history, distributed request traces, exact raw Profile product references, and container Profile selection are unavailable.

`query_events/query_traces` return `documents[]` with stored host/container metadata, tracer identities, and upload, start, event-observation, and kernel-observation timestamps where present, plus a unified observation `timestamp`. `ref.region / ref.id` identify the stored record. MCP metadata omits `sources` and record/catalog `completeness`; query issues are reported through `meta.issues`. These names do not restrict producer-defined business fields inside `tracer_data`. Use `query_metrics` for independent metric time series and statistics.

`query_traces` returns one record per CPU autotracing trigger. For `cpuidle` and `cpusys` records produced by `perf` or `profiler`, the response always keeps the trigger metrics and omits `tracer_data.flamedata`. It includes a `view_url` when `Profiling.DashboardBaseURL` is configured and a link can be built. Link construction errors appear in `meta.issues`. Historical records with a missing or unknown tool retain their stored payload.

Both links use the same Grafana base URL. A host-only base gets the `/d` prefix. An explicit dashboard prefix such as `/grafana/d` can also be supplied. The `perf` dashboard's data source needs access to the Elasticsearch index containing the trigger record. The `profiler` dashboard's data source needs access to the associated Profile windows.

All query label conditions use `filters`, for example:

```json
{"filters":[{"name":"hostname","operator":"eq","values":[{"kind":"string","string":"node-a"}]}]}
```

Use the names declared in each entry's `labels` and explicitly set `operator` to `eq`. `values` must contain exactly one nonempty string (`kind=string`, with only the `string` member populated). Values retain whitespace and case; regex-shaped strings match literally. Multiple filters use AND; omit `filters` to add no user conditions. Other operators, empty values, multiple values, and non-string values are rejected. Metric baselines and both sides of Profile comparisons follow the same rules. Profile document labels reject the reserved values `*`, `all`, and `All`; only matching samples contribute to the result. Object, region, and label conditions must agree.

`query_profiles` returns `profile.summary`, `profile.hotspots`, and an optional `profile.view_url`. The summary includes type, unambiguous collection mode, applied filters, sample count, unit, and total weight. Hotspots merge source lines by function, module, and file. Self weight counts leaf samples; total weight counts each function once per stack. Ratios use the complete weight before Top N truncation. Selecting the requested Top N is a normal result and does not create an issue.

`view_url` uses `Profiling.DashboardBaseURL` and links to the same selection. It is omitted when unconfigured, no samples match, or the page cannot express all conditions. The current Grafana page uses an inclusive upload-time range, so links are currently omitted for MCP’s half-open observation windows. MCP no longer returns full stacks, call graphs, or flamegraphs; existing Pyroscope endpoints remain available.

The `query_metrics` mode determines the returned data:

| `mode` | Function |
| --- | --- |
| `time_series` | Return time series for the selected metrics. |
| `summary` | Return window statistics for the selected metrics. |
| `changes` | Return time series and descriptions for metrics that changed within the window. Counter growth and resets remain visible. Histogram change analysis is unsupported. Change descriptions do not identify anomalies. |
| `comparison` | Compare each window in `baselines`, returning statistics, differences, change ratios, and comparability. Baselines are required; other modes do not accept them. |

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

Reuse `objects[].object.ref` from discovery for event, trace, catalog, and Profile queries. Windows use absolute timestamps and `[start,end)`. Events filter by observation time; AutoTracing and Profile ranges filter by collection start time. Upload time is not a substitute.

### Interpreting Results

Successful queries return data only in `result.structuredContent`, with `result.content` set to `[]`. Clients must support structured results. `meta` contains `status`, `queried_at`, and optional `issues`:

- `status=ok`: normal results, successful empty reads, normal pagination, or the requested Top N. Issues with only `impact=limitation` keep this status.
- `status=partial`: at least one issue has `impact=incomplete`; available data is retained. This does not describe object health.
- `issues` is omitted when empty. Its absence does not establish complete historical collection coverage.

Each issue's `path` is a JSON Pointer relative to `structuredContent`, preferably addressing an existing item or collection. Optional `metric_id / series_id / function` identify missing results without an item index. `request_path` is a JSON Pointer relative to the original tool arguments, such as `/baselines/0/windows/1`, identifying an affected baseline window. Issues do not repeat objects, regions, labels, or time windows. Identical issues are deduplicated. `retryable=true` indicates a retry may help; false is omitted. Raw backend diagnostics remain internal.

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

Unavailable metric definitions retain an unknown type and `definition_unavailable`. Metric comparisons match by region, metric name, and actual values of label names specified by either side. Business reasons for ambiguous matches, missing samples, unknown definitions, incompatible units, and zero baselines remain on comparison entries without duplication in `meta.issues`. Profile comparison requires complete samples and identifiable stack frames on both sides. `total` normalizes each side to fractions of its total weight.

For collection pagination, pass the returned `next_cursor` as `page.cursor` to the same tool with the same query. Cursors expire after 15 minutes and on service restart. Data updates during a query can affect subsequent pages. Interrupted queries may return partial results without a continuation cursor. On `result_window_exceeded`, narrow the window or add filters before retrying.

Arguments that do not match the tool input schema may return plain error text. A wholly failed query returns no successful data. Tool execution errors set `result.isError=true`; `result.content[0].text` contains a JSON error with `reason / retryable / message`, and `structuredContent` is omitted. HTTP requests exceeding the rate limit return 429; retry later. For output limits, narrow the scope or reduce `page.limit` when the tool supports pagination.

A metric query that fails entirely because a series, point, or evaluation budget was exceeded uses `evaluation_limit_exceeded`, including limits exceeded after combining metrics or windows. Narrow the query or add filters before retrying.
