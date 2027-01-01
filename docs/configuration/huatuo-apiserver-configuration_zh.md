---
title: API 服务配置
type: docs
description:
author: HUATUO Team
date: 2026-07-27
weight: 5
---

### 1. 概述

`huatuo-apiserver.conf` 用于配置 huatuo-apiserver 的 HTTP 服务、任务管理、节点通信、认证和性能剖析数据查询。

本文引用仓库中的配置文件，并用表格说明字段。下文“默认值”指省略字段时程序提供的值；未注释的赋值会覆盖默认值，以 `#` 注释的赋值仅为示例，不参与加载，也不一定等于默认值。

启动前，必须替换 `Agent.Auth.BearerToken` 占位符，并在 `Auth.Users` 中配置至少一个用户。地址和凭据示例需按部署环境填写。

配置文件采用 TOML 严格解析，未知或废弃的字段会阻止启动。修改文件后需重启服务。

### 2. 日志

```toml
# Process logging
[Log]
    # Levels: Debug, Info, Warn, Error, Panic (case-insensitive).
    # Level = "Info"
    # Empty uses stdout. A file path appends logs; "stderr" uses stderr.
    # File = ""
    # Size in MiB; 0 disables file rotation.
    # RotationSizeMiB = 100
```

| 字段 | 说明 |
| --- | --- |
| `Level` | 默认 `info`。TOML 接受 Debug、Info、Warn、Error 和 Panic，忽略大小写。 |
| `File` | 为空时使用 stdout。可指定 stderr 或追加写入的文件路径。日志文件无法打开，或与加载的 TOML 指向同一文件（含符号链接和硬链接）时，服务启动失败。 日志启用后，服务失败原因会输出到 stderr，并按 error 级别写入日志文件。轮转保留符号链接，归档与目标文件位于同一目录。 |
| `RotationSizeMiB` | 日志文件的轮转阈值，单位 MiB，默认 100。设为 0 关闭轮转。 |

显式指定的 `--log-level`、`--log-file`、`--log-size` 分别覆盖对应的 TOML 字段。命令行日志级别接受 trace、debug、info、warn 和 error。显式指定大小时，最终日志目的地必须是文件。

轮转时若无法继承日志文件属主，进程会向 stderr 报错，并继续向原文件追加日志。将文件属主调整为服务用户后，下次写入会重试轮转。

### 3. 资源限制

默认不创建服务自身的 cgroup。传入 `--enable-cgroup` 后，以下限制才会生效；Kubernetes 和 systemd 部署应使用各自的资源管理配置。

```toml
# Runtime limits for the huatuo-apiserver process.
[Runtime]
    # - CPULimitCores
    # CPU limit in cores.
    # Default: 20
    #
    # - MemoryLimitMiB
    # Memory limit in MiB.
    # Default: 4096
    #
    # CPULimitCores = 20
    # MemoryLimitMiB = 4096
```

| 字段 | 说明 |
| --- | --- |
| `CPULimitCores` | 整数，默认 `20`，单位为 CPU 核，必须大于 `0`。 |
| `MemoryLimitMiB` | 整数，默认 `4096`，单位为 MiB，必须大于 `0`。 |

### 4. HTTP 服务

```toml
# HTTP server configuration.
[APIServer]
    # - ListenAddress
    # Listen address in "host:port" form.
    # Default: ":12740"
    #
    # ListenAddress = ":12740"

    # Request rate limiting.
    [APIServer.RequestRateLimit]
        # - RequestsPerSecond
        # Maximum request rate per user or anonymous source address.
        # Default: 200
        #
        # - Burst
        # Maximum request burst per user or anonymous source address.
        # Default: 200
        #
        # RequestsPerSecond = 200
        # Burst = 200
```

| 字段 | 说明 |
| --- | --- |
| `ListenAddress` | 字符串，默认 `":12740"`。使用 `host:port` 格式，主机为空表示监听所有网络接口。 |
| `RequestRateLimit.RequestsPerSecond` | 整数，默认 `200`，单位为请求/秒，必须大于 `0`。按已认证用户限速，匿名请求按来源地址限速。 |
| `RequestRateLimit.Burst` | 整数，默认 `200`，必须大于 `0`。令牌桶容量，限制突发请求数量。 |

已有配置中的 `[APIServer.RateLimit]` 需改为 `[APIServer.RequestRateLimit]`。

HTTP 读取超时和请求大小限制使用服务内置值，不提供配置项。MCP 查询超时通过 `MCP.ToolTimeout` 配置。

### 5. 任务管理

#### 5.1 任务存储

```toml
# Job persistence.
[Jobs]
    # - StoreDSN
    # SQLite DSN. Relative paths are resolved from this file's directory.
    # Default: "jobs.db"
    #
    # StoreDSN = "jobs.db"
```

| 字段 | 说明 |
| --- | --- |
| `StoreDSN` | 字符串，默认 `"jobs.db"`，不能为空。指定持久化任务状态的 SQLite 数据源；普通相对路径基于 `--config-dir` 指定的目录解析，`file:` URI 原样传递。 |

任务记录必须符合当前存储格式，包含有效修订号；不兼容的旧记录无法读取。升级前应确认旧数据库兼容性。

#### 5.2 并发配额

Profiling 和 Tracing 分别计数、独立限额。以下配额均为正整数，限制尚未结束的任务数量。

```toml
    # Profiling and tracing retain independent quotas because their resource
    # costs and expected concurrency differ.
    [Jobs.Profiling]
        # - MaxConcurrentPerHost
        # Maximum concurrent profiling jobs on one host.
        # Default: 3
        #
        # - MaxConcurrent
        # Maximum concurrent profiling jobs across all hosts.
        # Default: 500
        #
        # MaxConcurrentPerHost = 3
        # MaxConcurrent = 500

    [Jobs.Tracing]
        # - MaxConcurrentPerHost
        # Maximum concurrent tracing jobs on one host.
        # Default: 5
        #
        # - MaxConcurrent
        # Maximum concurrent tracing jobs across all hosts.
        # Default: 1000
        #
        # MaxConcurrentPerHost = 5
        # MaxConcurrent = 1000
```

| 字段 | 说明 |
| --- | --- |
| `Jobs.Profiling.MaxConcurrentPerHost` | 每个节点的 Profiling 任务上限，默认 `3`。 |
| `Jobs.Profiling.MaxConcurrent` | 所有节点的 Profiling 任务总上限，默认 `500`。 |
| `Jobs.Tracing.MaxConcurrentPerHost` | 每个节点的 Tracing 任务上限，默认 `5`。 |
| `Jobs.Tracing.MaxConcurrent` | 所有节点的 Tracing 任务总上限，默认 `1000`。 |

#### 5.3 生命周期

`Jobs.Controller` 控制 API 服务对任务的状态轮询、超时处理和记录清理，独立于节点的 Operation 生命周期配置。以下值均为正整数。

```toml
    # Apiserver-owned Job supervision policy. These values are independent
    # from the Node operation lifecycle settings.
    [Jobs.Controller]
        # StatusPollIntervalSeconds = 5
        # PendingTimeoutSeconds = 30
        # CompletionGracePeriodSeconds = 60
        # NodeUnavailableGracePeriodSeconds = 30
        # JobRetentionPeriodHours = 720
```

| 字段 | 说明 |
| --- | --- |
| `StatusPollIntervalSeconds` | 状态轮询间隔，默认 `5` 秒。 |
| `PendingTimeoutSeconds` | 发起节点 Operation 前开始计时的启动等待期限，默认 `30` 秒。到期仍处于 Pending 时，进入停止流程。 |
| `CompletionGracePeriodSeconds` | 完成宽限期，默认 `60` 秒。Controller 从节点报告的开始时间起算，经过节点执行预算和一段宽限期后到达执行截止点。进入停止流程时，另计一段宽限期等待节点结束。 |
| `NodeUnavailableGracePeriodSeconds` | 节点不可用的恢复宽限期，默认 `30` 秒。从首次发现不可用时计时，持续不可用并超期后任务失败。 |
| `JobRetentionPeriodHours` | 已结束任务记录的保留期，默认 `720` 小时（30 天）。从任务结束时计时，过期后定期清理。 |

profiling 的节点执行预算包含采集时长和一段用于输出、提交窗口的宽限期。例如采集 10 秒、宽限期 60 秒时，节点预算为 70 秒。Controller 的执行截止点是节点开始后的第 130 秒。若到期后的轮询仍发现任务在运行，Controller 发起停止。tracing 直接使用请求中的 `execution_timeout_seconds` 作为节点预算。

服务退出不会停止节点上的活动 Operation。重启后从数据库恢复未结束任务并继续管理；已发起的 Operation 不会重复启动。

### 6. 节点通信

以下配置用于 API 服务访问 huatuo-bamai 节点，与客户端访问 API 服务所需的 `Auth.Users` 配置不同。

```toml
# huatuo-bamai Agent HTTP client configuration.
[Agent]
    # - HTTPPort
    # Agent HTTP server port.
    # Default: 19704
    #
    # HTTPPort = 19704

    [Agent.Auth]
        # Required service credential. It must match HTTPServer.Auth on every
        # huatuo-bamai Node.
        BearerToken = "REPLACE_WITH_RANDOM_HEX"
```

| 字段 | 说明 |
| --- | --- |
| `HTTPPort` | 整数，默认 `19704`，范围为 `1`–`65535`。必须与节点 HTTP 服务端口一致。 |
| `Auth.BearerToken` | 字符串，无内置凭据，必填且不能包含空白字符。必须与各节点的 `HTTPServer.Auth.BearerToken` 一致；配置文件中的占位符需替换。 |

节点请求的传输超时等保护参数使用客户端内置值。

### 7. 认证与授权

至少配置一个 `[[Auth.Users]]`。以下用户配置均为注释示例，使用时需取消注释并替换凭据；配置多个用户时，每个用户必须使用不同的 ID 和 BearerToken。

```toml
# Authentication configuration.
[Auth]
    # /readyz, /metrics, and /version are public. Flame graph query
    # endpoints and /debug/pprof/** are restricted to administrators.
    #
    # - ID
    # Stable principal identifier stored with jobs.
    #
    # - BearerToken
    # Secret used only to authenticate requests. IDs and tokens must be unique.
    #
    # - Admin
    # Whether the principal has unrestricted API access.
    #
    # - Permissions
    # API method and path patterns granted to a restricted principal.
    #
    # Administrator example:
    # [[Auth.Users]]
    #     ID = "administrator"
    #     BearerToken = "REPLACE_WITH_RANDOM_HEX"
    #     Admin = true
    #
    # Restricted example:
    # [[Auth.Users]]
    #     ID = "huatuo-front"
    #     BearerToken = "REPLACE_WITH_RANDOM_HEX"
    #     Permissions = [
    #         "GET /v1/tracing",
    #         "GET /v1/tracing/**",
    #         "GET /v1/profiling",
    #         "GET /v1/profiling/**",
    #     ]
```

| 字段 | 说明 |
| --- | --- |
| `ID` | 字符串，必填且唯一。稳定的用户标识，随任务持久化。 |
| `BearerToken` | 字符串，必填且唯一，不能包含空白字符。仅用于请求认证；轮换密钥不会改变任务归属。 |
| `Admin` | 布尔值，默认 `false`。为 `true` 时授予全部 API 权限，授权时不受 `Permissions` 限制。 |
| `Permissions` | 字符串数组，默认空，非管理员必填。每项为路径或 `HTTP方法 路径`；仅写路径时不限制方法。 |

路径中的 `*` 匹配一个路径段，`**` 匹配一个或多个后续路径段。例如，`GET /v1/profiling/**` 不包含集合路径 `GET /v1/profiling`，两者需分别授权。

`/readyz`、`/metrics`、`/version` 和 `/openapi.json` 无需认证。`/debug/pprof/**` 和 `/v1/profiling/flamegraph/**` 仅管理员可访问；pprof 接口还需通过 `--enable-pprof` 启用。

### 8. 性能剖析

#### 8.1 数据查询

Elasticsearch/OpenSearch 用于查询节点写入的剖析数据，与 `Jobs.StoreDSN` 中的任务记录分开存储。`Address`、`Username` 和 `Password` 必须同时为空或同时配置。

```toml
# Optional Elasticsearch/OpenSearch backend for querying profiling data.
[Elasticsearch]
    # Address, Username, and Password must be configured together to enable
    # this backend.
    #
    # - Address
    # Elasticsearch or OpenSearch HTTP address.
    #
    # - Username
    # Elasticsearch or OpenSearch username.
    #
    # - Password
    # Elasticsearch or OpenSearch password.
    #
    # - Index
    # Index containing huatuo-bamai profiling data.
    # Default: "huatuo_bamai"
    #
    # Address = "http://127.0.0.1:9200"
    # Username = "elastic"
    # Password = "REPLACE_WITH_PASSWORD"
    # Index = "huatuo_bamai"
```

| 字段 | 说明 |
| --- | --- |
| `Address` | 字符串，默认空。HTTP/HTTPS 地址，多个地址用逗号分隔。 |
| `Username` | 字符串，默认空。启用查询后端时必填。 |
| `Password` | 字符串，默认空。启用查询后端时必填，需替换示例占位符。 |
| `Index` | 字符串，默认 `"huatuo_bamai"`。启用查询后端时不能为空，需与节点写入剖析数据的索引一致。 |

未启用后端时，相关接口仍注册，但无法查询原始 Profile 和火焰图数据。

#### 8.2 Grafana 面板链接

```toml
# Grafana dashboard links.
[Grafana]
    # - DashboardBaseURL
    # Optional dashboard base URL. Result URLs are omitted when empty.
    # Default: empty
    #
    # DashboardBaseURL = "http://localhost:8006/d"
```

| 字段 | 说明 |
| --- | --- |
| `DashboardBaseURL` | 字符串，默认空。用于任务结果链接、MCP `flamegraph_view_url` 和 `metrics_view_url`。从旧版本升级时，将该配置从 `[Profiling]` 移到 `[Grafana]`。配置为包含主机的 HTTP/HTTPS 地址。仅配置主机时自动补 `/d`，也可指定 `/grafana/d` 等面板前缀。未配置时省略链接。 |

Profiling 任务结果链接仅在任务已结束、结果为已完成或未知，且查询后端确认数据已发布时生成。Profiler 的执行和聚合参数在节点配置中维护。

### 9. 按需 Tracing

`Tracing.Tools` 控制用户可通过 `POST /v1/tracing` 启动的工具，默认 `[]` 禁止新调用。具体名称区分大小写，或单独配置 `"*"`。星号与具体名称混用会导致启动失败。显式列出 `profiler` 或 `irqtracing` 也会导致启动失败。这两个工具归 `/v1/profiling` 使用，星号也不能放开。

```toml
[Tracing]
    Tools = ["dropwatch", "tcpshark", "iotracing", "sched-blame"]
```

修改后重启 apiserver。已受理任务仍可查询和停止。节点对新执行请求独立检查本机的 `Tracing.Tools`。

### 10. MCP 查询

MCP 使用同一服务的 `/v1/mcp` 入口，采用 Streamable HTTP 和现有 Bearer Token 认证。普通用户需要相应路径权限，例如 `Permissions = ["POST /v1/mcp"]`；查询工具不额外要求管理员角色。配置存储后，客户端通过 `tools/list` 获取本部署支持的工具。用法和能力边界见 [MCP 查询接口](/docs/reference/mcp_zh.md)。

以下地址和凭据为配置示例。两类 Storage 列表默认均为空；缺少来源的工具不会注册，不继承全局 `[Elasticsearch]` 写入配置。

```toml
[MCP]
    MaxQueryTimeRange = "12h"
    MaxRegionsPerQuery = 1
    MaxOutputPerQuery = 1048576
    ToolTimeout = "30s"

[[MCP.Storage.Prometheus]]
    RegionPattern = "cn-.*"
    Address = "http://prometheus:9090"

[[MCP.Storage.Elasticsearch]]
    RegionPattern = "cn-.*"
    Address = "http://elasticsearch:9200"
    Index = "huatuo_bamai"
    Username = "elastic"
    Password = "<password>"
```

| 字段 | 类型、默认值和约束 |
| --- | --- |
| `MaxQueryTimeRange` | 带单位的时长字符串，默认 `"12h"`，大于零且不超过 12 小时。目标和每个基线窗口分别检查，不要求窗口等长。 |
| `MaxRegionsPerQuery` | 整数，默认且只允许 `1`。从请求、对象和标签解析后，只查询一个具体 region。 |
| `MaxOutputPerQuery` | 整数，默认 `1048576` 字节，至少 `4096`。限制成功响应的 `structuredContent` 或错误响应的 `content` 的 JSON 大小，按 UTF-8 编码并包含 JSON 转义，不计协议外层字段。 |
| `ToolTimeout` | 带单位的时长字符串，默认 `"30s"`，必须大于零。限制单次查询的总执行时间；客户端可提前取消查询。 |
| `Storage.Prometheus[].RegionPattern` | 必填 Go 正则，匹配完整 region。 |
| `Storage.Prometheus[].Address` | 必填 HTTP(S) 地址，包含主机，不允许 URL 凭据、查询参数或 fragment。 |
| `Storage.Elasticsearch[].RegionPattern` | 必填 Go 正则，匹配完整 region。 |
| `Storage.Elasticsearch[].Address` | 必填 HTTP(S) 地址，约束同上。 |
| `Storage.Elasticsearch[].Index` | 必填索引名称。 |
| `Storage.Elasticsearch[].Username / Password` | 必填后端凭据，不传递给客户端。 |

同类来源按配置顺序选择第一个匹配项；重复模式拒绝启动，其他重叠允许。需要默认来源时，在最后配置 `.*`。未匹配或已选来源失败时不会尝试其他地址。修改来源或限制后重启服务。
