---
title: Tracing API
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 6
---

本文列出按需追踪（On-Demand Tracing）任务的请求、响应和状态约定。

huatuo-apiserver 通过 `/v1/tracing` 创建、监督和停止 Tracing Job。每次创建请求会在目标节点上直接执行 `<ToolBinDir>/tracing/<command>`（不经过 shell），捕获 stdout 中的单个 JSON 值（上限 64 MiB），并在进入终态时与 Job 记录一起持久化在 huatuo-apiserver 中。

## 请求约定

huatuo-apiserver 默认监听 `:12740`，所有请求均需在 `Authorization` 请求头中提供 Bearer token：

```bash
API_BASE="http://127.0.0.1:12740"
API_TOKEN="REPLACE_WITH_RANDOM_HEX"
```

非管理员用户需配置 `/v1/tracing` 和 `/v1/tracing/**` 权限。成功响应包含 `data`，错误响应返回 `error.code` 与 `error.message`。

## 创建任务

`POST /v1/tracing` 的 JSON 参数如下：

| 参数 | 是否必需 | 说明 |
| --- | --- | --- |
| `hostname` | 是 | 目标节点主机名 |
| `command` | 是 | `<ToolBinDir>/tracing/` 下的可执行文件名，需匹配 `^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`（最长 255 字节；必须为普通可执行文件，拒绝符号链接） |
| `args` | 是 | 传递给命令的参数数组（可为空数组 `[]`；元素不得包含 NUL 字节） |
| `duration_seconds` | 是 | 正整数执行超时时间（秒），仅由 huatuo-apiserver 作为作业超时使用，不会传给命令 |

执行范围固定为 `host`。需要时长的命令请通过 `args` 自行传入参数。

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

成功返回 `201 Created`、指向 `/v1/tracing/<request_id>` 的 `Location` 响应头以及初始 `pending` 状态任务：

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

## 查询任务

**任务列表**

`GET /v1/tracing` 支持 `limit`（默认 `100`，范围 `1`–`1000`）和 `offset`（默认 `0`）。列表按 `created_at` 倒序返回，且不返回 `result`：

```bash
curl -sS -G \
  -H "Authorization: Bearer ${API_TOKEN}" \
  --data-urlencode "limit=20" \
  --data-urlencode "offset=0" \
  "${API_BASE}/v1/tracing"
```

**任务详情与结果**

`GET /v1/tracing/:request_id` 返回单个 Tracing Job。当 `status` 为 `terminal` 且 `terminal.outcome` 为 `completed` 时，`data.result` 原样包含命令输出到 stdout 的 JSON 值：

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/tracing/${JOB_ID}"
```

`data` 字段说明：

| 字段 | 说明 |
| --- | --- |
| `request_id` | Tracing Job ID |
| `hostname` | 目标节点主机名 |
| `duration_seconds` | 执行超时时间（秒） |
| `scope` | 固定为 `host` |
| `command` | `<ToolBinDir>/tracing/` 下执行的命令名 |
| `args` | 传递给命令的参数数组 |
| `status` | `pending`、`running`、`stopping` 或 `terminal` |
| `terminal` | 终态详情 `{outcome, reason, message}`；终态前省略 |
| `result` | 命令输出的原始 JSON 值；仅在 `GET /v1/tracing/:request_id` 且 `terminal.outcome` 为 `completed` 时出现 |
| `created_at` | 创建时间 |
| `updated_at` | 最近状态更新时间 |
| `started_at` | 实际开始时间；开始前省略 |
| `ended_at` | 进入终态时间；终态前省略 |

若命令非零退出、被停止、stdout 不是合法 JSON 或超过 64 MiB 上限，stdout 会被丢弃，响应中不出现 `result`，`terminal.outcome` 为 `failed`（或被显式停止时为 `stopped`）。

## 停止任务

`POST /v1/tracing/:request_id/stop` 记录异步停止意图并在节点上终止运行中的命令进程组：

```bash
curl -sS \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/tracing/${JOB_ID}/stop"
```

对已进入终态的任务调用停止接口会返回 HTTP `409`（`job_conflict`）。
