---
title: Profiling API
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 5
---

This reference covers profiling task requests, responses, and states. For a first collection, see the [Profiling Guide](/docs/best-practice/continuous-profiling_en.md#quick-start).

huatuo-apiserver creates, supervises, and stops profiling tasks through `/v1/profiling`. Each HTTP creation request is an independent execution. Profiling tasks are persisted as Jobs in huatuo-apiserver; the node keeps only in-memory operations and profiling tool processes.

Task control does not depend on Elasticsearch. Raw-result queries and dashboard links require it. huatuo-bamai and huatuo-apiserver must use the same index.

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

Non-admin users need permissions for `/v1/profiling` and `/v1/profiling/**`. Permissions may include an HTTP method prefix, such as `GET /v1/profiling/**`. Successful responses contain only `data`:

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
| `python` | `object_usage` | Allocations made after Memray attaches and still live at collection end; bytes, not RSS |

Python memory jobs use the installed Memray runtime, require `gdb` and ptrace
permission on the node, and upload one final retained profile. The API uses
Python-only stacks. To collect one, use the Java memory request below with
`"language": "python"`, keeping `"mode": "object_usage"` and
`"scope": "container"`. A job fails before attachment if its selected Python
processes exceed the node's positive `Profiling.MaxConcurrentProcesses` limit.
Concurrent memory jobs against the same Python process are rejected without
interrupting the active capture. If one process in a job fails, the profiler
stops the other captures and reports the failed PID.

Python memory results use `profile_type=memory:inuse_space:bytes:space:bytes`
and the pprof sample type `inuse_space`, in bytes. Use this result type when
querying retained-memory profiles, not `alloc_space` (cumulative allocations).
Only allocations observed after attachment are included. The request still uses
`"type": "memory"`; existing Java/native result types are unchanged.

A successful Python memory job stores one snapshot timestamped at collection
completion, with zero duration. If no samples were delivered, it still stores
an empty profile representing zero bytes, not a missing result. A capture needs
both a successful Memray control reply and a valid data trailer before it can
publish a completed result.

For Python memory jobs, `Profiling.ToolDir` on the node is the shared tools
root: install the bundle at `<ToolDir>/memray`. When unset, the profiler uses
`../tools/memray` relative to its actual executable. The node validates GDB and
the bundle's required runtime files and any installed file inventory before
launching the job; the child still checks the target's Python version. The
file check does not load the runtime. A configured but missing bundle
fails validation instead of falling back to the default. The CLI's `--tool-path`
differs: it takes the Memray bundle root itself, not the shared tools root.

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

`GET /v1/profiling/:request_id/raw` returns raw windows for tasks with `terminal.outcome` of `completed` or `unknown` only while the durable publication marker exists. A missing or expired marker returns `result_not_found`. Active states return `result_not_ready`; `failed` and `stopped` return `result_unavailable`.

Responses may be large; save them directly to a file:

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -o profile-raw.json \
  "${API_BASE}/v1/profiling/${JOB_ID}/raw?limit=100&offset=0"
```

Windows are in `data.items`; `data.limit`, `data.offset`, and `data.has_more` describe pagination. Each record includes `uploaded_timestamp`, `started_timestamp`, `profile_type`, and pprof-compatible `profile` data.

Native and Java memory profiles use `memory:<mode>:bytes:space:bytes`, where `<mode>` is
`virtual_alloc`, `physical_alloc`, `physical_usage`, `object_alloc`, or `object_usage`.
The mode is also the pprof sample name. Python retained memory uses
`memory:inuse_space:bytes:space:bytes` with the `inuse_space` sample name.

Optional `dropped_samples` records losses by reason; zero values may be omitted.
A nonzero `collection` count indicates incomplete results due to rate limiting
or collection capacity. The Grafana timeline shows this count on the right axis;
label filters affect only the flame graph.

A durably published empty result succeeds with an empty `items` array. Explicit `limit=0` is invalid; only omission uses the default. `limit` defaults to 20 and is capped at 100. Encoded Profile data above 64 MiB returns `413 result_too_large`; reduce `limit` and retry.

Each flame graph request can query at most 100000 windows, 1000000 samples, and 10000000 labels, counted before sample filtering. If a limit is exceeded, narrow the time range or add document filters. Query failures return no partial results. Raw Profile page limits do not cap flame graph aggregation.

## Stop a Task

Stopping is an asynchronous intent accepted for tasks in `pending`, `running`, or `stopping`:

```bash
curl -sS \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}/stop"
```

Success returns `200 OK` with the current task snapshot. Terminal tasks return `409 Conflict`. Because results may be incomplete, `stopped` tasks do not support result queries.

## Unified flame graph queries

Administrators can retrieve the default grouping labels with `GET /v1/profiling/flamegraph/metadata`.
The required `profile_type` query parameter is a Pyroscope profile type ID such as `irqtracing:irq:count:irq:count`.
The JSON response lists `default_grouping_label_keys` in display priority order.
IRQ returns `["irq_context","comm","irq_vector","pid"]`. Profile types without default grouping return an empty array.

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

Physical usage and Python retained-memory (`inuse_space`) queries require one
task `id`. They select the latest snapshot by observation time, including zero,
before applying sample filters. They do not sum snapshots or fall back to older
results. Raw per-task result listing is unchanged.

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
| `matchers` | One selector string. `LabelValues` requires `__profile_type__`; for `physical_usage` and `inuse_space` sample labels, both methods require the type and one task `id`. |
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

`result_url` includes the stored windows' Region and actual profile type. Results without windows do not provide a dashboard link.

For Grafana label-filter controls, see [View the Flame Graph](/docs/best-practice/continuous-profiling_en.md#5-view-the-flame-graph).
