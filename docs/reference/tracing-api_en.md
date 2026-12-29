---
title: CLI Tracing API
type: docs
author: HUATUO Team
date: 2026-12-18
weight: 6
---

Both huatuo-apiserver and the node must allow a tool in `[Tracing].Tools`. Both lists default to `[]`. The apiserver rejects an unlisted tool with `400 invalid_request` before creating a job. Even with `["*"]`, use `/v1/profiling` for `profiler` and `irqtracing`. See the [apiserver configuration](../configuration/huatuo-apiserver-configuration_en.md#9-on-demand-tracing) and [node configuration](../configuration/huatuo-bamai-configuration_en.md#54-on-demand-cli-tracing).

## Endpoints

Use `Authorization: Bearer <token>`. Non-admin users need `/v1/tracing` and `/v1/tracing/**` permissions and can operate only their own tasks.

| Method and path | Response |
| --- | --- |
| `POST /v1/tracing` | 201, task and Location; creation does not confirm execution success |
| `GET /v1/tracing` | 200, task page |
| `GET /v1/tracing/{request_id}` | 200, status and terminal details |
| `POST /v1/tracing/{request_id}/stop` | 200, stop intent; wait for terminal status |
| `GET /v1/tracing/{request_id}/raw` | 200, page of on-demand tracing observations for a completed or unknown job |

## Create

```json
{
  "hostname": "node-01",
  "cli": "dropwatch",
  "args": ["--duration", "5", "--filter", "tcp"],
  "execution_timeout_seconds": 30,
  "scope": "host"
}
```

`hostname`, `cli`, `args`, and `execution_timeout_seconds` are required. `cli` is a tool name without a path. `args` must be an array and may be empty. It accepts up to 256 arguments of up to 4096 Unicode code points each and rejects NUL.

The server encodes `cli` and `args` together as a JSON object. This object can occupy up to 1 MiB (1,048,576 bytes), including field names, quotes, delimiters, and JSON escapes. The other request fields are outside this budget. Exceeding it returns HTTP 400 (`invalid_request`) before job creation.

For usage, run `<tool> help`, `<tool> h`, `<tool> --help`, or `<tool> -h` locally. A leading `help` or `h` subcommand or a separate help or version flag in `args` returns HTTP 400 (`invalid_request`) before job creation. An option may still take `help` as its value. If a positional argument remains after the tool parses the capture options, as in `iotracing --duration 3 help`, the created job ends with outcome `failed`.

The execution budget includes output commit and differs from the tool's collection duration. Give continuous tools an appropriate `--duration` and leave time for result processing when natural completion is required.

`scope` defaults to `host`, the only scope currently supported by built-in tracing tools. Container requests require `container_id`; nodes reject tools that do not support that scope. Host requests cannot specify container_id.

Only business long options are accepted. The node supplies `--tracer-type tracing`, `--output-sync-mode sync`, `--output-format stream`, `--output-path`, and `--tracer-task-id`. API callers cannot override these options or set executable, BPF, configuration, scope, interactive, or diagnostic-server options. Custom tools must send JSON to tracing_store_service and exit nonzero on a failed commit; unsupported output fails without stdout fallback. The old tracing `type`, `duration_seconds`, and capabilities endpoint are removed.

Install tools in `bin/` with a sibling `bpf/` directory (or a link to the installed objects). Each tool resolves its own objects relative to its executable. sched-blame reads `Pod.KubeletSync` from `conf/huatuo-bamai.conf` and discovers containers locally. For remote output, configure kubelet access for both sched-blame and the receiving huatuo-bamai. The receiver uses its own container cache to enrich each event. Before starting collection, verify that its `GET /v1/containers/{container_id}` returns the target container. Install `cgroup_css_events.o` and `cgroup_css_sync.o` alongside `sched_blame.o` in the object directory. Manual CLI invocations may override the object directory with `--bpf-path-dir` or a single object with `--bpf-path`.

## Status and results

States are `pending`, `running`, `stopping`, and `terminal`. `terminal.outcome` is `completed`, `failed`, `stopped`, or `unknown`; failure reason/message follows profiling conventions. Fetching a failed task still returns HTTP 200.

Raw pages use `data.items/limit/offset/has_more`, with a default limit of 20 and a maximum of 100. Events/snapshots preserve tool business data in `tracer_data`. Shared metadata includes host, region, timestamps, container, and invocation association:

- Job creation returns `data.request_id`. Use it in the path to look up or stop the Job or read its raw results. Each raw entry in `data.items[]` carries that value as `tracer_task_id` and identifies the observation with `tracer_id`.
- Job `request_id`, task `tracer_task_id`, and observation `tracer_id` use non-zero 20-character XIDs (lowercase base32hex, ending in `0` or `g`).
- `tracer_task_id` groups observations from one collection. An API job supplies its ID. A standalone on-demand CLI assigns one ID before opening its remote stream. An explicit `--tracer-task-id` or Node `request_id` must use the same XID format.
- `tracer_id` identifies one stored observation and is its storage key. Two always-on dropwatch reports each use their own event ID for both fields. A user-started dropwatch task shares its task ID across distinct event IDs.
- `tracer_name` identifies business output and can differ from the CLI name.

Raw reads for active tasks return `409 result_not_ready`; failed/stopped tasks return `409 result_unavailable`. Completed and unknown tasks return visible events, newest upload first. An empty page means no matching events are currently visible. Completeness is unknown for an unknown job.

For either admitted outcome, the apiserver filters the configured index by both `tracer_task_id = Job.ID` and `tracer_type = tracing` before paging. This includes tracing observations written later by a manual CLI using the same ID. Background events, automatic snapshots and profiling windows retain their own classifications. A standalone ID without an API job returns 404.

All four tracing CLIs default to `--tracer-type tracing`. The node enforces this value for API jobs. Background network tools use `event` and automatic iotracing uses `autotracing`. All samples from one execution share `started_timestamp`. Each native sample must supply its own `observed_timestamp`. Standalone commands accept `--tracer-started-timestamp <RFC3339Nano>` to inherit a caller’s start time. API jobs use the CLI start time and reject this option in `args`. Background events omit the start time and reject the option. Dropwatch and tcpshark omit the legacy invocation source from JSON, text and stored payloads. Deploy the tools, node and apiserver together.

CLI invocation actions do not get an additional ES document; task metadata stays in SQLite. Apiserver raw queries require queryable ES result storage; local-only node storage does not expose remote file reads. Configure the same business index on both services.

Output/response budget violations fail explicitly rather than returning truncated complete results. Node policy, environment, and capacity failures appear in asynchronous task outcomes. Node execution deadlines remain effective when apiserver disconnects.

The service's `/openapi.json` defines complete request, response, and error contracts.

In MCP, use `query_traces` with `tracer_types: ["tracing"]` and `tracer_task_ids: ["<tracer_task_id>"]` for on-demand output. The default type is `autotracing` for `query_traces` and `event` for `query_events`.

After business conversion, a synchronous result document is limited to 32 MiB and a complete raw response to 64 MiB, leaving room to retrieve each accepted item with limit=1.

If the requested raw page exceeds 64 MiB, the API returns `413 result_too_large`. Reduce `limit` and retry. Skipped events and the lookahead event are excluded. Old Job payloads are not read; deploy with a new Jobs.StoreDSN. Existing business ES data follows its existing retention policy.

Dropwatch, tcpshark, iotracing, and sched-blame support `--output-sync-mode async|sync` for remote output. The CLI default is `sync`. A standalone CLI can use `sync` without an API Job. The node sets `--output-format stream`, `--output-path` and `--output-sync-mode sync` for API jobs. Both modes use `tracing_store_service` on the existing Unix socket. Deploy the daemon and tool binaries together for toolstream protocol v6.

With `sync`, the node writes each accepted event to the configured backends. The CLI waits once, at the end. The ACK carries a status and a count of failed data frames. Earlier failures allow later valid events to be saved. An `incomplete` or `failed` ACK causes a nonzero exit. An empty stream succeeds if a write backend is configured. Losing the ACK leaves the remote outcome unconfirmed. With `async`, the CLI may exit before persistence completes.

Each synchronous Elasticsearch write waits for search visibility. The refresh interval and the event rate therefore affect how long the CLI waits at the end of capture. Dropwatch and tcpshark allow five seconds for that acknowledgement and fail if it times out. Use `--max-events-per-second` to limit their capture rate.

Perf is outside this on-demand API's supported scope. Sched-blame reuses existing collection and event construction with the same output confirmation protocol; native collection still requires a supported kernel.

Custom CLIs admitted through `Tracing.Tools` accept the same node-supplied arguments. Go tools built inside the HuaTuo source tree can encode `tracing.StreamMetadata` as JSON and pass it to `toolstream.NewClient` in `ClientOptions.Metadata`.

An independently built CLI can use the Cap’n Proto schema at `internal/toolstream/transport/event.capnp` in the node release’s source tree. Open the Unix socket for each execution and use standard unpacked Cap’n Proto stream framing. Send one `Message.connect` with `protoVersion=6`, `serviceName="tracing_store_service"`, the tool’s `toolName` and `version`, the selected `syncMode` and the collection XID in `id`. Leave `id` empty for event streams. Put the UTF-8 JSON metadata in `ConnectRequest.metadata`. An on-demand run uses the following metadata.

```json
{"tracer_type":"tracing","started_unix_nano":1797811200000000000}
```

`tracer_type` accepts `event`, `tracing`, or `autotracing`. For tracing and autotracing, determine a positive `started_unix_nano` once at command entry and reuse it throughout the execution. Omit it for event output. Metadata stays fixed for the connection and must be valid even when no samples are produced.

Send a `Message.chunk` for each native sample. Its `Chunk.data` field contains UTF-8 JSON like the following sample.

```json
{"sequence":1,"observed_timestamp":"2026-12-21T00:00:01Z"}
```

For synchronous output, set both `end=true` and `commit=true` on the last chunk. It can carry the last sample or have empty `data`. Read one `Message.ack` and report success only if `status=committed` and `failedDataFrames=0`. Exit nonzero on a missing, invalid or unsuccessful ACK. For asynchronous output, finish with `end=true` and `commit=false` and close the connection.

The receiver stores the native sample in `tracer_data` and the connection's classification and execution start time in the document's top-level fields.

## Running tools directly

Run these commands from a built checkout on a node with huatuo-bamai, the corresponding receiver, and storage enabled. Each example waits for storage confirmation. For asynchronous output, use `--output-sync-mode async`. API requests take business arguments only. The node selects synchronous output.

```bash
PATH="$PWD/_output/bin:$PATH"
socket=/var/run/huatuo-toolstream.sock

dropwatch --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
tcpshark --mode retransmit --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
iotracing --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
sched-blame --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
```
