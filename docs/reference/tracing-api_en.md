---
title: Tracing API
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 6
---

This reference covers on-demand tracing job requests, responses, and states.

huatuo-apiserver creates, supervises, and stops on-demand tracing jobs through `/v1/tracing`. The tool must write a single JSON value (up to 64 MiB) to stdout. When the job completes, huatuo-apiserver stores the result with the job record.

## Request Conventions

huatuo-apiserver listens on `:12740` by default. Every request must supply a configured Bearer token in `Authorization`:

```bash
API_BASE="http://127.0.0.1:12740"
API_TOKEN="REPLACE_WITH_RANDOM_HEX"
```

Non-admin users need permissions for `/v1/tracing` and `/v1/tracing/**`. Successful responses wrap payloads in `data`; error responses return `error.code` and `error.message`.

## Create a Job

On-demand tracing runs only tools in the same directory as the `huatuo-bamai` executable. It runs them directly without a shell and never searches `PATH` or subdirectories. The `--tools-bin-dir` flag does not change this directory for on-demand tracing.

JSON parameters for `POST /v1/tracing`:

| Parameter | Required | Description |
| --- | --- | --- |
| `hostname` | Yes | Hostname of the target node |
| `command` | Yes | Name of a regular executable in the tool directory matching `^[a-zA-Z0-9][a-zA-Z0-9_.-]*$` (max 255 bytes). Paths and symbolic links are rejected. |
| `args` | Yes | Command argument array (may be empty `[]`; entries must not contain NUL bytes) |
| `duration_seconds` | Yes | Positive execution timeout in seconds enforced by huatuo-apiserver; not passed to the command |

Execution scope is fixed to `host`. This example uses the default RPM installation path to run the bundled `perf` tool for 5 seconds with a 30-second job timeout. For other installations, set `--bpf-path` to the location of `perf.o` on the target node.

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "hostname": "node-01",
    "command": "perf",
    "args": ["--bpf-path", "/opt/huatuo-bamai/bpf/perf.o", "--duration", "5"],
    "duration_seconds": 30
  }' \
  "${API_BASE}/v1/tracing"
```

Success returns `201 Created`, a `Location` header pointing to `/v1/tracing/<request_id>`, and the initial pending job:

```json
{
  "data": {
    "request_id": "<tracing-job-id>",
    "hostname": "node-01",
    "duration_seconds": 30,
    "scope": "host",
    "command": "perf",
    "args": ["--bpf-path", "/opt/huatuo-bamai/bpf/perf.o", "--duration", "5"],
    "status": "pending",
    "created_at": "2026-08-24T10:00:00Z",
    "updated_at": "2026-08-24T10:00:00Z"
  }
}
```

## Query Jobs

**Job list**

`GET /v1/tracing` supports `limit` (default `100`, range `1`-`1000`) and `offset` (default `0`). Responses are ordered by `created_at` descending and omit `result`:

```bash
curl -sS -G \
  -H "Authorization: Bearer ${API_TOKEN}" \
  --data-urlencode "limit=20" \
  --data-urlencode "offset=0" \
  "${API_BASE}/v1/tracing"
```

**Job details and result**

`GET /v1/tracing/:request_id` returns one tracing job. When `status` is `terminal` and `terminal.outcome` is `completed`, `data.result` contains the raw JSON value written to stdout by the command:

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/tracing/${JOB_ID}"
```

Fields in `data`:

| Field | Description |
| --- | --- |
| `request_id` | Tracing job ID |
| `hostname` | Target node hostname |
| `duration_seconds` | Execution timeout in seconds |
| `scope` | Fixed to `host` |
| `command` | Name of the command executed in the tool directory |
| `args` | Argument array passed to the command |
| `status` | `pending`, `running`, `stopping`, or `terminal` |
| `terminal` | Terminal details `{outcome, reason, message}`; omitted before termination |
| `result` | Raw JSON stdout value; present only on `GET /v1/tracing/:request_id` when `terminal.outcome` is `completed` |
| `created_at` | Job creation time |
| `updated_at` | Last status update time |
| `started_at` | Observed start time; omitted until running |
| `ended_at` | Termination time; omitted until terminal |

If the command exits non-zero, is stopped, produces invalid JSON, or exceeds the 64 MiB stdout limit, stdout is discarded, `result` is omitted, and `terminal.outcome` is `failed` (or `stopped` when explicitly stopped).

## Stop a Job

`POST /v1/tracing/:request_id/stop` records an asynchronous stop intent and terminates the running command process group on the node:

```bash
curl -sS \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/tracing/${JOB_ID}/stop"
```

Calling stop on a terminal job returns HTTP `409` (`job_conflict`).
