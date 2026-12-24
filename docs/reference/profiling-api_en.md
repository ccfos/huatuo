---
title: Profiling API
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 5
---

This reference covers profiling task requests, responses, and states. For a first collection, see the [Profiling Guide](/docs/best-practice/continuous-profiling_en.md#quick-start).

huatuo-apiserver creates, supervises, and stops profiling tasks through `/v1/profiling`. Each HTTP creation request is an independent execution. Profiling tasks are persisted as Jobs in huatuo-apiserver; the node keeps only in-memory operations and profiling tool processes.

Task control does not depend on Elasticsearch. Raw-result queries and dashboard links require it. Configure matching index names on huatuo-bamai and huatuo-apiserver for each result type.

## Request Conventions

huatuo-apiserver listens on `:12740` by default. These examples set the address and Bearer token through environment variables:

```bash
API_BASE="http://127.0.0.1:12740"
API_TOKEN="REPLACE_WITH_RANDOM_HEX"
```

Every request must supply the configured Bearer token in `Authorization`:

```text
Authorization: Bearer REPLACE_WITH_RANDOM_HEX
```

Non-admin users need permissions for `/v1/profiling` and `/v1/profiling/**`. Permissions may include an HTTP method prefix, such as `GET /v1/profiling/**`. Successful JSON responses contain only `data`:

```json
{
  "data": {}
}
```

Error responses contain a stable error code and a readable message:

```json
{
  "error": {
    "code": "result_unavailable",
    "message": "Job state does not provide a complete Profiling result"
  }
}
```

Clients should branch on `error.code`, not parse `error.message`.

## Query Capabilities

Before creating a task, query supported profiling types, languages, CPU and memory modes, and runtime parameters:

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/capabilities"
```

`data.items` is a static capability table shipped with each version. Entries contain:

| Field | Description |
| --- | --- |
| `type` | Profiling type: `cpu`, `memory`, or `irq` |
| `language` | Target language for CPU and memory; omitted for IRQ |
| `modes` | Allowed `mode` values for this type/language combination |
| `supports_binary_match` | Whether `binary_match_path` is allowed |
| `supported_scopes` | Allowed `scope` values |

CPU profiling for `c`, `c++`, and `go` supports `oncpu` and `offcpu`; `java` and `python` support only `oncpu`. Memory profiling supports:

| Language | `mode` | Description |
| --- | --- | --- |
| `c`, `c++`, `go` | `virtual_alloc` | Virtual address space allocations |
| `c`, `c++`, `go` | `physical_alloc` | Physical-page allocations |
| `c`, `c++`, `go` | `physical_usage` | Live bytes of physical pages tracked in this collection |
| `java` | `object_alloc` | JVM object allocations |
| `java` | `object_usage` | JVM live objects |

## Create a Task

JSON parameters for `POST /v1/profiling`:

| Parameter | Required | Description |
| --- | --- | --- |
| `type` | Yes | Profiling type: `cpu`, `memory`, or `irq` |
| `language` | CPU and memory only | Target process language; omit for IRQ |
| `mode` | Yes | Mode declared by the capability table for the type and language |
| `duration_seconds` | Yes | Collection duration in seconds |
| `hostname` | Yes | Hostname of the node running the target process, used for scheduling |
| `scope` | Yes | `host` or `container`, as allowed by the capability table |
| `container_id` | For container scope | Target container ID |
| `result_kind` | No | `summary` (default) or `recording` (native OnCPU only) |
| `binary_match_path` | No | Executable-path match, when allowed by the capability table |
| `host_cpu_list` | No | Target host logical CPU list, such as `"1,3-10"`; omitted or empty means all CPUs |

`host_cpu_list` uses the target host's logical CPU IDs for both `host` and `container` scopes. Container and CPU filters are intersected without changing the container cpuset or process affinity. It accepts one ID, comma-separated lists and inclusive ranges. Lists are sorted, deduplicated and adjacent IDs merged before storage. Leading and trailing whitespace is allowed; internal whitespace, negative IDs, reversed ranges and empty components are rejected. Input is limited to 65536 bytes and 65536 expanded entries before deduplication; IDs must be between 0 and 2147483647. The target node checks that selected CPUs are online at startup.

Native CPU oncpu/offcpu supports multiple CPUs; offcpu attribution uses the switch-out CPU. IRQ currently supports one CPU, including equivalent singleton forms such as `"1,1"` and `"1-1"`. Java, Python and memory CPU targeting are unsupported. Valid lists are accepted at creation even when unsupported by the backend; backend rejection terminates the task with a failure and reports the reason in `terminal.message`.

Every request creates a new task, even with identical content. Exceeding per-node or process-wide active task quotas returns HTTP 429.

Create a host Go CPU profiling task:

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "type": "cpu",
    "language": "go",
    "mode": "oncpu",
    "scope": "host",
    "duration_seconds": 60,
    "hostname": "node-01"
  }' \
  "${API_BASE}/v1/profiling"
```

Create a Java live-object profiling task in a container:

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "type": "memory",
    "language": "java",
    "mode": "object_usage",
    "scope": "container",
    "duration_seconds": 60,
    "container_id": "9f4c2f1a8b7d",
    "hostname": "node-01"
  }' \
  "${API_BASE}/v1/profiling"
```

Create a host softirq profiling task:

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"hostname":"node-01","duration_seconds":10,"scope":"host","type":"irq","mode":"softirq"}' \
  "${API_BASE}/v1/profiling"
```

IRQ supports only `scope=host` and `mode=softirq`; omit `language`, `container_id`,
and `binary_match_path`. It traces all CPUs by default; `host_cpu_list` selects one CPU. The limits are 500 source and 500 victim
samples per CPU per second, with no rate-limit parameter.
Results are published once after collection with profile type
`irqtracing:irq:count:irq:count` and count units. Hardware interrupt stacks are not collected.

Success returns `201 Created`, a `Location` header pointing to the new task, and the task ID needed for later queries:

```json
{
  "data": {
    "request_id": "<profile-job-id>",
    "hostname": "node-01",
    "duration_seconds": 60,
    "scope": "host",
    "type": "cpu",
    "language": "go",
    "mode": "oncpu",
    "status": "pending",
    "created_at": "2026-08-24T10:00:00Z",
    "updated_at": "2026-08-24T10:00:00Z"
  }
}
```

```bash
JOB_ID="<profile-job-id>"
```

## Query Tasks

**Task list**

`GET /v1/profiling` supports these query parameters:

| Parameter | Default | Description |
| --- | --- | --- |
| `limit` | `100` | Page size from 1 to 1000 |
| `offset` | `0` | Starting offset, at least 0 |

Query the 20 most recent profiling tasks:

```bash
curl -sS -G \
  -H "Authorization: Bearer ${API_TOKEN}" \
  --data-urlencode "limit=20" \
  --data-urlencode "offset=0" \
  "${API_BASE}/v1/profiling"
```

The server returns only profiling tasks, ordered by `created_at` descending. `data.items` is the task array; `data.limit` and `data.offset` are the effective pagination parameters; `data.has_more` indicates another page. Non-admin users see only their own tasks.

**Task details**

`GET /v1/profiling/:request_id` returns one task:

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}"
```

Task information is in `data`:

| Field | Description |
| --- | --- |
| `request_id` | Profiling task ID used in all subsequent requests |
| `container_id` | Target container ID; omitted for host tasks |
| `hostname` | Target node hostname |
| `duration_seconds` | Requested profiling duration in seconds |
| `scope` | `host` or `container` |
| `type` | `cpu`, `memory`, or `irq` |
| `language` | Target process language; omitted for IRQ |
| `mode` | Profiling mode selected from the capability table |
| `binary_match_path` | Executable match path; omitted when unused |
| `host_cpu_list` | Normalized CPU selection; omitted when unrestricted |
| `status` | Current task status |
| `terminal` | Terminal details `{outcome, reason, message}`; omitted before termination |
| `created_at` | Task creation time |
| `updated_at` | Last task status update time |
| `started_at` | Actual start time; omitted until execution is observed |
| `ended_at` | Time of entering a terminal state; omitted while running |
| `result_kind` | Requested result, including `summary` for older tasks. This field does not indicate publication. |
| `result_url` | Dashboard link returned by the single-task detail endpoint when complete results are available |

Task states:

| State | Description |
| --- | --- |
| `pending` | Created and waiting for agent execution |
| `running` | Agent is collecting profile data |
| `stopping` | Stop intent is persisted and being processed asynchronously |
| `terminal` | Task ended; see `terminal.outcome` |

`terminal.outcome` is `completed`, `failed`, `stopped`, or `unknown`. For `failed`, inspect `terminal.reason` and `terminal.message`. `stopped` means an explicit stop and possibly incomplete results. `unknown` means huatuo-apiserver cannot confirm the final operation state, although durably published results may still be available.

`operation_lost` and `execution_timed_out` are `terminal.reason` codes, not task states. Other reasons include startup or stop timeouts, unavailable nodes, execution-capacity limits, startup or runtime failure, `invalid_node_request` for an invalid node request constructed by huatuo-apiserver, and protocol errors.

## Get Results

`GET /v1/profiling/:request_id/raw` returns raw windows for summary tasks with `terminal.outcome` of `completed` or `unknown` only while the durable publication marker exists. A missing or expired marker returns `result_not_found`. Active states return `result_not_ready`; `failed` and `stopped` return `result_unavailable`.

Responses may be large; save them directly to a file:

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -o profile-raw.json \
  "${API_BASE}/v1/profiling/${JOB_ID}/raw?limit=100&offset=0"
```

Windows are in `data.items`; `data.limit`, `data.offset`, and `data.has_more` describe pagination. Each record includes `uploaded_timestamp`, `started_timestamp`, `profile_type`, and pprof-compatible `profile` data.

Memory profiles use `memory:<mode>:bytes:space:bytes`, where `<mode>` is
`virtual_alloc`, `physical_alloc`, `physical_usage`, `object_alloc`, or `object_usage`.
The mode is also the pprof sample name.

Optional `dropped_samples` records losses by reason; zero values may be omitted.
A nonzero `collection` count indicates incomplete results due to rate limiting
or collection capacity. The summary timeline shows this count on the right axis.
Sample labels leave window and drop counts unchanged.

A durably published empty result succeeds with an empty `items` array. Explicit `limit=0` is invalid; only omission uses the default. `limit` defaults to 20 and is capped at 100. Encoded Profile data above 64 MiB returns `413 result_too_large`; reduce `limit` and retry.

Each flame graph request can query at most 100000 windows, 1000000 samples, and 10000000 labels, counted before sample filtering. If a limit is exceeded, narrow the time range or add document filters. Query failures return no partial results. Raw Profile page limits do not cap flame graph aggregation.

### Start a native OnCPU recording from the platform

Create a separate index using `docs/configuration/fine-grained-recordings.json`.
Set the same `FineGrainedRecordingIndex` under the Agent's
`[Storage.Elasticsearch]` and the apiserver's `[Elasticsearch]`. Upgrade the
profiler, Agent and read service before requesting recordings. Only
`cpu` / `oncpu` with `c`, `c++` or `go` accepts this option. Omitting it or
sending `"summary"` keeps the original Node request and profiler command.

```http
POST /v1/profiling
Authorization: Bearer <owner-token>
Content-Type: application/json

{"hostname":"node-1","scope":"host","duration_seconds":10,"type":"cpu","language":"c","mode":"oncpu","result_kind":"recording"}
```

When recording reads are disabled, creation returns 503 before starting a
recording task. This check does not probe the Agent or its ES write access.
Use `data.request_id` to retrieve the task. The Agent publishes one recording.
The apiserver derives full and selected flame graphs from it on demand.
Delivery failure fails the task without a summary fallback. The producer
rejects captures over 64 MiB or 1,000,000 hits before publication.

### Read a recording

`GET /v1/profiling/:request_id/results/recording` returns the original
Perfetto bytes as `application/octet-stream`. The caller needs GET permission
and ownership of the persisted recording Job, or administrator access.
A valid publication remains readable even during collection or after a stop,
failure or unknown outcome. A failed task may have lost its acknowledgement
after the Agent published the recording.

- A missing publication returns 409 for active Jobs and 404 for terminal Jobs.
  Summary Jobs and removed Jobs return 404. Recording Jobs return 404 on `/raw`.
- Recording reads verify the blocks, length, SHA-256, encoding and embedded Job ID.
  Validation failure, unavailable storage or a read timeout returns 503 without partial data.
- Recordings exceeding 64 MiB or 1,000,000 hits return 413. Each service instance
  allows two concurrent loads with validation. Downloads return 503 if both slots are busy.
  Reading and decoding share a 30-second timeout.

### Query a flame graph by hit time

`GET /v1/profiling/:request_id/results/recording/flamegraph` applies the Job
permissions and recording limits above. A successful response contains a
Pyroscope `querier.v1.SelectMergeStacktracesResponse` as `application/proto`.
The server uses only the published recording. No download or summary is
required. The administrator flame graph routes keep their existing behavior.

| Parameter | Meaning |
| --- | --- |
| `time_basis` | Required. `elapsed_ns` measures monotonic nanoseconds from the capture start. `unix_ms` uses milliseconds since the Unix epoch. |
| `start`, `end` | Required in the selected unit. The interval includes start and excludes end. Require `0 <= start < end`. |
| `max_nodes` | Optional Pyroscope node trimming target. Omit or pass zero to disable trimming. |

This request selects hits from 120 to 140 ms after the capture started.

```http
GET /v1/profiling/{request_id}/results/recording/flamegraph?time_basis=elapsed_ns&start=120000000&end=140000000
```

A hit at precisely 140 ms belongs to the next interval. Partial overlap
includes only recorded hits. Weights represent estimated CPU nanoseconds.
A one-nanosecond selection still includes the full weight of a matching hit.
This does not measure function duration. Unresolved stacks contribute under
`[stack unavailable]`. A covered interval without hits returns a zero-total
graph. Capture-wide losses cannot be assigned to individual intervals.

- A disjoint range returns `400 selection_outside_recording`.
- Unix time requires clock snapshots spanning the capture and a common
  offset consistent with all readings. Missing evidence, time reversal,
  incompatible offsets or ambiguous boundaries return
  `409 recording_clock_uncertain`. The `elapsed_ns` basis remains available.
- Each query has 30 seconds to load, decode and select hits, including
  any wait for a load or calculation slot. Even a narrow selection requires the
  complete recording to pass validation.

### Select a time range in Grafana

1. Provision the Continuous Profiling dashboard and the data sources in
   `build/docker/grafana/datasources/`. Use Grafana 12 with Infinity 3.4.1
   and Business Charts 7.2.2. The Infinity source `huatuo-profile-options`
   requires `GET /v1/grafana/profiling/options`. This permission allows
   discovery of cluster-wide summary metadata, including automatic profiles.
   Keep the existing summary and autotracing credentials separate.
2. To enable recordings, provision `build/docker/grafana/recording/datasource.yaml`.
   Use the **same non-admin owner** for `huatuo-profile-options` and
   `huatuo-oncpu-recordings`. In the former, replace the bearer token in
   `pyroscope.yaml`. The latter reads `HUATUO_RECORDING_TOKEN`. Also grant
   `GET /v1/profiling/recordings/labels` and `POST /v1/profiling/recordings/**`.
   Only use shared credentials where all viewers can act as this owner.
   Configure the apiserver addresses and `Grafana.DashboardBaseURL`.
3. Before starting the Agent, apply the [recording mapping](../configuration/fine-grained-recordings.json).
   Existing strict mappings require two additional keyword properties,
   `region` and `hostname`. The Agent writes them on publication only. The
   apiserver obtains scope, container and ownership from the persisted Job.
   Discovery needs a searchable publication with node identity and reliable
   clock bounds. Allow for ES refresh after publishing. Unprojectable
   recordings still support downloads and elapsed time queries.
4. Select time range, **Region**, **Node**, **Scope**, **Container ID**,
   **Profile type** and **Task ID**, or open a Job's `result_url`.
   **OnCPU · Recording** selects one capture by overlap. The trend sums
   sampled CPU time per bucket. **OnCPU · Summary** and **OffCPU · Summary**
   use summary windows and dropped sample counts. Other profile types retain
   their existing IDs. The dashboard value `native.oncpu` routes queries to
   the recording source using the regular CPU profile type. The options
   endpoint takes `field` (region, hostname, container_id, profile_type or id),
   `from` and `to` in Unix milliseconds and upstream filters `region`,
   `hostname`, `scope`, `container_id` and `type`. It returns text/value pairs.
   Recording tasks are ordered by capture start time, newest first, with
   task ID ascending for identical timestamps. The caption shows whole seconds.
   A failed search contributes no options, even if earlier pages succeeded.
   If a search fails and no options remain, the endpoint returns HTTP 502.
   A successful search with no matches returns an empty array.
   Discovery covers up to 5,000 distinct summary values and the 5,000 most
   recent matching publications before checking Job ownership and scope.
   Narrow the time range if an older capture is missing.
5. Drag over the trend to recalculate the graph. For recordings, **Labels** filter both
   sampled CPU time and the flame graph. For summaries, they filter only
   the flame graph. The recording Pyroscope RPCs `SelectSeries` and `SelectMergeStacktraces`
   under `/v1/profiling/recordings/querier.v1.QuerierService/` require one
   exact job UUID. Both accept exact `comm`, `pid` and `cpu` matchers.
   All conditions must match. Label discovery uses the same selector in `query`, a millisecond
   range (`start`, `end`) and an optional `label` for values. Job access is
   checked for every read.

Both panels use half-open Unix millisecond ranges. Each point sums sampled CPU
nanoseconds in an occupied bucket at its left edge. The requested step in
seconds rounds up to milliseconds with at most 10,000 buckets. Gaps do not
establish idleness. The flame graph always reselects individual hits. Clock
midpoints only position selected samples on the chart. An uncertain selection
boundary fails both queries. Use the `elapsed_ns` endpoint to check the trace.

Overlapping selections for one job on the same server share one verified
recording. Each request checks access and calculates its own result.
Canceling a panel leaves the load running for other callers. The last caller
releases the recording, so a later query loads it again. Downloads load
separately and use the same two load slots.

Each server runs up to two selection calculations at a time. Up to eight
requests can share a recording, including those waiting to load or calculate.
When both load slots are busy, up to two more jobs can wait up to 500 ms
for a slot. Panels for one job share a wait and its original deadline.
Canceling the last request removes the wait. A full queue, an expired wait
or a ninth request for the same recording returns 503. Use short captures
to keep load and selection costs down.

## Stop a Task

Stopping is an asynchronous intent accepted for tasks in `pending`, `running`, or `stopping`:

```bash
curl -sS \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}/stop"
```

Success returns `200 OK` with the current task snapshot. Terminal tasks return `409 Conflict`. The `/raw` endpoint remains unavailable for `stopped` tasks. A published recording remains accessible.

## Unified flame graph queries

Administrators can retrieve the default grouping labels with `GET /v1/profiling/flamegraph/metadata`.
The required `profile_type` query parameter is a Pyroscope profile type ID such as `irqtracing:irq:count:irq:count`.
The JSON response lists `default_grouping_label_keys` in display priority order.

| Profile type | `default_grouping_label_keys` |
|---|---|
| IRQ | `["irq_context","comm","pid","irq_vector"]` |
| On-CPU, including Java CPU | `["comm","pid","java_entry"]` |
| Off-CPU | `["comm","pid","offcpu_reason"]` |
| Dload | `["stack_scope","comm","pid"]` |
| Other types | `[]` |

The root `total` shows the total weight for the query. Label groups use
`[key=value,...]`, for example `[comm=worker,pid=123]`. CPU groups include
`java_entry` or `offcpu_reason` when present for their profile type. Java groups show each `java_entry` value in sorted order.

For Dload, use `scope="container"` for the profile. Within it, `stack_scope`
selects container or host stacks, `comm` selects the sampled task name, and
`pid` selects the host process ID (TGID) as a decimal string. Combine them
in a selector such as `{scope="container",id="job-1",stack_scope="host",comm="worker",pid="1234"}`.
Only profiles collected after the upgrade contain the new labels. Older
profiles with `stack_scope` still support filtering by collection scope.

Grafana uses the `huatuo-apiserver` data source to request links for published Autotracing profiles
from `GET /v1/profiling/flamegraph/autotracing-views`. The request requires administrator access,
`tracer_name` (`cpuidle`, `cpusys`, `dload`, or `irqtracing`), and `from` and `to` in Unix milliseconds.
Optional repeated `var-region` and `var-hostname` parameters narrow the selection.
The response contains up to 500 `rows` with event document `_id` and a Grafana-relative `view_url`.
Links use the event's `started_timestamp` and `uploaded_timestamp`. The response skips individual
events with unpublished profiles or unusable timestamps and returns links for the remaining events.
Storage query failures return `502`.

Grafana uses the Pyroscope-compatible endpoints under `/v1/profiling/flamegraph/querier.v1.QuerierService/`.
Requests and successful responses use binary `application/proto` and require administrator access. The `id` condition filters data without enforcing task ownership.

Error responses use JSON. Invalid parameters or an exceeded pagination result window return
`400/invalid_request`; `SelectMergeStacktraces` returns `404/result_not_found` when no profiles match.
Backend timeouts, shard failures, denied access, unsupported queries, and retrieval or processing
failures return `503/service_unavailable` without raw backend diagnostics. For persistent failures,
check the server logs and storage configuration.

`SelectMergeStacktraces` selectors require `scope="host"` or `scope="container"`.
`region` is the Agent's configured region; `hostname` is only the collection node.
Container queries require `container_id` or one task `id`. Host queries cannot include container filters.
For example: `{region="example",hostname="node-01",scope="container",container_id="…",id="…"}`.

Document labels (node, container, task, and similar metadata) accept one equality condition. On this endpoint the wildcard values `*`, `all`,
and the empty string only drop the restriction for that label, so
`{scope="host",hostname="*",id="job-1"}` still selects one task; `scope` is still required.
Container filters also support `container_name`, `container_hostname`, `container_namespace`, `container_type`, and `container_qos`, each matching the complete field value. Names and namespaces do not replace the container ID.
Repeating a label with the same value is accepted, while contradictory duplicates such as
`{hostname="host-a",hostname="host-b"}` are rejected with `400` and the error reports both
values, because one query cannot select two hosts. A document matcher that uses any operator other
than `=` is rejected as well, including `hostname!="*"`.

Sample labels `pid`, `comm`, `cpu`, and extension labels support `=` and `=~`, combined with AND.
For example, `{scope="host",id="job-1",pid="1234",cpu="0"}` filters by host PID and CPU 0.
Native on-CPU `cpu` identifies the CPU at sampling time. Native off-CPU `cpu` identifies the
original switch-out CPU, preserved across blocked/runqueue phases even if the thread wakes
or resumes on another CPU. `pid` is the host TGID; `comm` is the sampled thread's name,
captured at switch-out for off-CPU. Historical samples without `cpu` are not assigned CPU 0.
Omit a condition or use `=~".*"` for all values,
including missing labels. Values `all`, `*`, and empty strings are literal. Multi-valued labels
match their value sets; numeric labels use forms such as `4096 bytes`.
Physical usage selects the latest snapshot before filtering, without falling back to older snapshots.

Native off-CPU samples use `offcpu_reason` to attribute time away from the CPU:

| Value | Meaning |
| --- | --- |
| `blocked` | Blocked time from switch-out to wakeup |
| `runqueue` | Waiting for CPU after wakeup |
| `runqueue_preempted` | Waiting for CPU after preemption |
| `runqueue_yielded` | Waiting for CPU after a non-preemptive switch-out while runnable |
| `runqueue_missed_wakeup` | No wakeup was observed, so blocked and run queue time cannot be separated |
| `unknown` | Unrecognized event kind |

For example, `{scope="host",id="job-1",offcpu_reason="blocked"}` selects blocked time.
`offcpu_reason=~"runqueue.*"` selects all reasons with the `runqueue` prefix;
`runqueue_missed_wakeup` does not establish that the interval was spent on a run queue.
Sample weights are in nanoseconds.

Label queries use `LabelNames` and `LabelValues`:

| Field | Constraints |
| --- | --- |
| `matchers` | One selector string. `LabelValues` requires `__profile_type__`; for `physical_usage` sample labels, both methods require the type and one task `id`. |
| `name` | Required label name for `LabelValues`, such as `pid`. |
| `start`, `end` | Unix milliseconds, with `end >= start`. Omitted fields become `0`, not an unbounded range. |

Example request fields; encode as Protobuf before sending:

```json
{
  "name": "pid",
  "matchers": ["{__profile_type__=\"process_cpu:cpu:nanoseconds:cpu:nanoseconds\",id=\"job-1\"}"],
  "start": "1787565600000",
  "end": "1787565660000"
}
```

Responses contain a `names` list, such as `{"names":["1234","5678"]}`. Sample-label results are sorted and deduplicated; unknown sample labels return an empty list. Without `matchers`, `LabelNames` returns the document-label list; with conditions, it returns that list plus observed sample labels. More than 1000 sample-label names or values for one sample label returns an error. Document-label queries return at most 100 values and reject sample filters. `scope` always returns `host` and `container`; unknown labels beginning with `__` are rejected.

For summaries, `result_url` includes the stored windows' Region and profile type. Jobs without windows omit this summary link. For recordings, `result_url` uses the job ID and capture time range.

For Grafana label-filter controls, see [View the Flame Graph](/docs/best-practice/continuous-profiling_en.md#5-view-the-flame-graph).
