---
title: Tracing API
type: docs
author: HUATUO Team
date: 2026-12-08
weight: 6
---

The On-Demand Tracing API executes managed binaries under `<tools-bin-dir>/tracing` on a target node and persists the single JSON value written to stdout (up to 64 MiB).

| Method & Path | Purpose |
| --- | --- |
| `GET /v1/tracing/capabilities?hostname=<host>` | List deployed tracing commands on `<host>`. |
| `POST /v1/tracing` | Create an async tracing job (`{hostname, command, args}`); returns `201 Created` + `Location`. |
| `GET /v1/tracing` | Paginate job metadata (`limit`, `offset`); omits `result`. |
| `GET /v1/tracing/{request_id}` | Fetch job state; attaches `data.result` when completed unless `include_result=false` (`include_result=true` returns `404` when absent). |
| `POST /v1/tracing/{request_id}/stop` | Request async stop (`409` if already terminal). |

```bash
curl -X POST http://127.0.0.1:19705/v1/tracing -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' -d '{"hostname":"node-1","command":"dropwatch","args":["--duration","5"]}'
```

To add a command: declare a `tracingtool.Command` in `cmd/<tool>/main.go` (allowed flags, node defaults, `Events: true` for NDJSON), write logs to stderr, add `<tool>` to `TRACING_TOOLS` in `Makefile`, and deploy under `<tools-bin-dir>/tracing/`.
