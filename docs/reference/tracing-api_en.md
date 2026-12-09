---
title: Tracing API
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 6
---

This reference covers on-demand tracing job requests, responses, and states.

huatuo-apiserver creates, supervises, and stops on-demand tracing jobs through `/v1/tracing`. Each HTTP creation request executes `<ToolBinDir>/tracing/<command>` directly on the target node without a shell, captures stdout as a single JSON value (up to 64 MiB), and persists the result with the terminal job record in huatuo-apiserver.

## Request Conventions

huatuo-apiserver listens on `:12740` by default. Every request must supply a configured Bearer token in `Authorization`:

```bash
API_BASE="http://127.0.0.1:12740"
API_TOKEN="REPLACE_WITH_RANDOM_HEX"
```

Non-admin users need permissions for `/v1/tracing` and `/v1/tracing/**`. Successful responses wrap payloads in `data`; error responses return `error.code` and `error.message`.

## Create a Job

JSON parameters for `POST /v1/tracing`:

| Parameter | Required | Description |
| --- | --- | --- |
| `hostname` | Yes | Hostname of the target node |
| `command` | Yes | Executable name under `<ToolBinDir>/tracing/`, matching `^[a-zA-Z0-9][a-zA-Z0-9_.-]*$` (max 255 bytes; regular executable file, symlinks rejected) |
| `args` | Yes | Command argument array (may be empty `[]`; entries must not contain NUL bytes) |
| `duration_seconds` | Yes | Positive execution timeout in seconds enforced by huatuo-apiserver; not passed to the command |

Execution scope is fixed to `host`. Commands that accept a duration parameter must receive it explicitly through `args`.

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "hostname": "node-01",
    "command": "dropwatch",
    "args": [],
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
    "command": "dropwatch",
    "args": [],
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
| `command` | Executed command name under `<ToolBinDir>/tracing/` |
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
