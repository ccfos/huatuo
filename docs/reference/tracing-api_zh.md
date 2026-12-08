---
title: Tracing API
type: docs
author: HUATUO Team
date: 2026-12-08
weight: 6
---

按需 Tracing API 在目标节点执行 `<tools-bin-dir>/tracing` 下的托管诊断命令，并将标准输出的唯一完整 JSON 值（上限 64 MiB）持久化后返回。

| 方法与路径 | 说明 |
| --- | --- |
| `GET /v1/tracing/capabilities?hostname=<host>` | 查询目标节点已部署的可执行诊断命令。 |
| `POST /v1/tracing` | 创建异步 Tracing 任务（`{hostname, command, args}`），返回 `201 Created` 与 `Location`。 |
| `GET /v1/tracing` | 分页查询任务列表（`limit`、`offset`），不返回 `result`。 |
| `GET /v1/tracing/{request_id}` | 查询任务详情；完成后默认附带 `data.result`，`include_result=false` 省略，`include_result=true` 无结果返回 `404`。 |
| `POST /v1/tracing/{request_id}/stop` | 异步请求停止任务（已终态返回 `409`）。 |

```bash
curl -X POST http://127.0.0.1:19705/v1/tracing -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' -d '{"hostname":"node-1","command":"dropwatch","args":["--duration","5"]}'
```

接入新命令：在 `cmd/<tool>/main.go` 声明 `tracingtool.Command`（公开参数、节点默认值，NDJSON 设 `Events: true`），日志写 stderr，将 `<tool>` 加入 `Makefile` 的 `TRACING_TOOLS` 并部署到 `<tools-bin-dir>/tracing/`。
