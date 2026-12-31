---
title: 节点配置
type: docs
description:
author: HUATUO Team
date: 2026-07-27
weight: 4
---

### 1. 概述

`huatuo-bamai.conf` 用于配置 huatuo-bamai 的采集范围、追踪规则、资源限制、存储和日志。

本文引用仓库中的 `huatuo-bamai.conf`，并用表格说明字段。值的含义区分如下：

- **内置默认值**：省略字段时由程序提供；下文的“默认”均指此值。
- **配置文件显式值**：未注释的赋值，加载文件时覆盖内置默认值。
- **注释示例值**：以 `#` 注释的赋值，不参与配置加载，也不一定等于内置默认值。

使用内置默认值无需取消注释。手动修改配置文件后需重启；通过 Node API 更新时，生效范围见 5.1 节。

### 2. 全局模块选择

```toml
# Global tracing and metrics configuration.
# Default comments describe built-in values used when a field is omitted.
# Uncommented assignments override those values; commented assignments are
# inactive examples and may differ from the built-in defaults.
#
EnabledModules = []

# - BlackList
# Global blacklist for tracing and metrics.
# Default: [] (empty). The list below explicitly disables these modules.
#
BlackList = ["netdev_hw", "netdev_qdisc", "net_conntrack", "metax_gpu", "ascend_npu", "tcp_retransmit", "mthreads_gpu", "mthreads_xid"]
```

| 字段 | 说明 |
| --- | --- |
| `EnabledModules` | 功能测试专用，默认 `[]`。非空时仅启用列表中的模块，忽略 `BlackList` 和 `--disable-tracing`；为空时按黑名单筛选。修改后需重启，不建议用于生产。 |
| `BlackList` | 禁用的模块名称数组，默认 `[]`，仅在 `EnabledModules` 为空时生效。修改后需重启。 |

`EnabledModules` 覆盖自动追踪、事件追踪和指标采集，使用当前注册名并区分大小写；未知名称或空字符串校验失败。模块自身的开关和依赖仍需满足。

`BlackList` 和 `--disable-tracing` 兼容旧名称 `io_health`、`iolatency`、`iocost`、`diskio`，分别转换为 `blk_device_health`、`blk_iotrace`、`blk_iocost`、`blk_iostat`。旧配置仍禁用相同的采集器，新配置请使用新名称。

配置文件显式禁用以下模块：

| 黑名单项 | 功能 |
| --- | --- |
| `netdev_hw` | 网卡硬件统计 |
| `netdev_qdisc` | 队列统计 |
| `net_conntrack` | 连接跟踪统计 |
| `metax_gpu` | Metax GPU 指标 |
| `ascend_npu` | Ascend NPU 指标 |
| `tcp_retransmit` | TCP 重传追踪 |
| `mthreads_gpu` | 摩尔线程 GPU 指标 |
| `mthreads_xid` | 摩尔线程 GPU XID 事件 |

### 3. 日志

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

### 4. 资源限制

默认不创建 Huatuo 自身 cgroup。只有显式传入 `--enable-cgroup` 时，本节配置才会生效；Kubernetes 和 systemd 部署应使用各自的资源管理配置。

```toml
# Runtime limits for the huatuo-bamai process.
[Runtime]
    # - StartupCPULimitCores
    # CPU limit during startup, in cores.
    # Default: 0.5
    #
    # - CPULimitCores
    # CPU limit after startup, in cores.
    # Default: 2.0
    #
    # - MemoryLimitMiB
    # Memory limit in MiB.
    # Default: 2048
    #
    # StartupCPULimitCores = 0.5
    # CPULimitCores = 2.0
    # MemoryLimitMiB = 2048
```

| 字段 | 说明 |
| --- | --- |
| `StartupCPULimitCores` | 初始化阶段 CPU 上限，默认 `0.5` 核。 |
| `CPULimitCores` | 启动完成后的 CPU 上限，默认 `2.0` 核。 |
| `MemoryLimitMiB` | 进程内存上限，默认 `2048` MiB。 |

### 5. HTTP 服务

HTTP 服务提供配置更新、按需任务管理和事件订阅接口。

```toml
# HTTP server configuration.
[HTTPServer]
    # - ListenAddress
    # Listen address in "host:port" form.
    # Default: ":19704"
    #
    # - MaxEventStreamClients
    # Maximum number of concurrent clients allowed to hold an open
    # /v1/events/watch SSE connection. Once the limit is reached, new requests
    # are rejected with HTTP 429 until an existing client disconnects.
    # Default: 100
    #
    # - EventStreamKeepAliveIntervalSeconds
    # Interval in seconds at which the server sends an SSE comment ping to each
    # connected client. The ping keeps the connection alive through load
    # balancers and proxies that would otherwise time out idle connections.
    # Default: 30
    #
    # ListenAddress = ":19704"
    # MaxEventStreamClients = 100
    # EventStreamKeepAliveIntervalSeconds = 30

    [HTTPServer.Auth]
        # Shared service credential used by huatuo-apiserver.
        # Default: "" (invalid). Replace the placeholder before starting.
        BearerToken = "REPLACE_WITH_RANDOM_HEX"
```

| 字段 | 说明 |
| --- | --- |
| `ListenAddress` | 监听地址，默认 `":19704"`。使用 `host:port` 格式，主机为空时监听所有接口。 |
| `MaxEventStreamClients` | `POST /v1/events/watch` 的最大并发连接数，默认 `100`，必须为正整数。达到上限后，新连接返回 HTTP 429。 |
| `EventStreamKeepAliveIntervalSeconds` | SSE 心跳注释间隔，单位秒，默认 `30`，必须为正整数。应小于上游代理的空闲超时时间。 |
| `Auth.BearerToken` | 服务鉴权凭证，内置默认值为 `""`，必须配置非空且不含空白字符的值，并与 huatuo-apiserver 配置的 Node 凭证一致。部署前必须替换配置文件中的占位值。 |

配置更新、Operations 和事件订阅接口均要求 `Authorization: Bearer <token>`。`/readyz`、指标、版本和 `GET /openapi.json` 保持公开；完整接口定义可通过 `GET /openapi.json` 查询。

#### 5.1 通过 API 更新配置

`PUT /v1/config` 接收一个非空的 `config` 对象。键名使用与 TOML 结构一致的
点分路径，值保留 JSON 类型：

```bash
curl -i -X PUT 'http://127.0.0.1:19704/v1/config' \
  -H 'Authorization: Bearer REPLACE_WITH_RANDOM_HEX' \
  -H 'Content-Type: application/json' \
  --data '{
    "config": {
      "BlackList": ["dropwatch", "netdev_hw"],
      "Runtime.CPULimitCores": 1.5,
      "Runtime.MemoryLimitMiB": 1024
    }
  }'
```

更新成功返回 `204 No Content`。Node Agent 先校验完整配置，再原子替换配置文件，最后更新内存中的配置。校验或持久化失败时，继续使用原配置。
未知键、无效值类型和空更新对象返回 `400 Bad Request`。

动态读取配置的组件无需重启即可使用新配置。HTTP 监听与鉴权、存储初始化、cgroup 设置等仅在启动时读取的配置会写入文件，重启 `huatuo-bamai` 后生效。

#### 5.2 按需任务管理（Operations）

`Operations` 为节点上的 Profiling 和 Tracing 提供统一的任务管理，包括并发限制、启动、停止、收尾和终态保留。按需 Tracing 通过 CLI 白名单准入，拒绝的请求不创建 Operation。

```toml
# Shared lifecycle policy for on-demand operations.
[Operations]
    # MaxConcurrent = 10
    # LaunchTimeoutSeconds = 10
    # StopGracePeriodSeconds = 5
    # FinalizationTimeoutSeconds = 30
    # TerminalRetentionPeriodSeconds = 600
```

| 字段 | 说明 |
| --- | --- |
| `MaxConcurrent` | Profiling 与 Tracing 共用的未完成任务数上限，默认 `10`，必须为正整数。达到上限后拒绝新任务，不排队。 |
| `LaunchTimeoutSeconds` | 任务执行器的启动超时，单位秒，默认 `10`，必须为正整数。 |
| `StopGracePeriodSeconds` | 停止任务时的等待期限，单位秒，默认 `5`，必须为正整数。 |
| `FinalizationTimeoutSeconds` | 执行器收尾阶段的超时，单位秒，默认 `30`，必须为正整数。 |
| `TerminalRetentionPeriodSeconds` | 任务结束后在节点内存中保留终态记录的时长，单位秒，默认 `600`，必须为正整数。到期后无法再通过任务接口查询该记录。 |

| 接口 | 用途 |
| --- | --- |
| `POST /v1/operations` | 创建任务。新任务返回 `202`，命中已有幂等任务时返回 `200`；达到并发上限时返回 `429`。 |
| `GET /v1/operations/{request_id}` | 查询任务状态；记录不存在或已过期时返回 `404`。 |
| `POST /v1/operations/{request_id}/stop` | 请求停止任务。接受停止请求时返回 `202`；任务已在停止或已结束时返回 `200`。 |

启动请求通过 `kind` 选择 `profiling` 或 `tracing`，通过 `duration_seconds` 指定执行时长。上述启动、停止和收尾超时分别作用于各自阶段，不替代执行时长。

#### 5.3 性能剖析（Profiling）

Profiling 通过 `POST /v1/operations` 启动。请求需提供 `request_id`、`duration_seconds`、`scope`，设置 `kind = "profiling"`，并在 `spec` 中提供 `type`、`language` 和 `mode`；容器范围还需提供 `container_id`。查询与停止使用 5.2 节的统一任务接口。

```toml
# Node-local on-demand profiling settings.
[Profiling]
    # AggregationIntervalSeconds = 10
    # MaxConcurrentProcesses = 10
    # CommandOutputLimitBytes = 65536
    # Java uses bin/asprof and lib/libasyncProfiler.so; Python uses py-spy.
    # ToolDir defaults to ""; the path below is an example.
    # ToolDir = "/opt/huatuo/tools"
```

| 字段 | 说明 |
| --- | --- |
| `AggregationIntervalSeconds` | 采样结果聚合间隔，单位秒，默认 `10`，必须为正整数。实际间隔不超过请求时长。原生 OnCPU 的 `stream` 输出还会将间隔限制在 1 秒以内。Python 使用整个请求时长作为聚合窗口。 |
| `MaxConcurrentProcesses` | 单次 profiler 执行允许的最大并发采样子进程数，默认 `10`，必须为非负整数；`0` 表示不限。任务总并发数仍受 `Operations.MaxConcurrent` 限制。 |
| `CommandOutputLimitBytes` | Node 保留的 profiler 标准输出上限，单位字节，默认 `65536`，必须为正整数。超出时保留末尾内容，用于错误诊断；该值不限制剖析结果大小。 |
| `ToolDir` | 外部采样工具根目录，内置默认值为 `""`；`/opt/huatuo/tools` 是未生效的注释示例。该值传给 profiler 的 `--tool-path`。 |

Java 使用 `ToolDir` 下的 `bin/asprof` 和 `lib/libasyncProfiler.so`，Python 使用 `py-spy`；原生采集不需要这些外部工具。只检查请求语言所需的工具，缺少工具时拒绝请求且不创建任务。

`Operations` 和 `Profiling` 配置在服务启动时读取，通过 API 更新后需重启 `huatuo-bamai` 才能生效。

#### 5.4 按需 CLI Tracing

```toml
[Tracing]
    Tools = ["dropwatch", "tcpshark", "iotracing", "sched-blame"]
```

`Tools` 默认 `[]`，禁止新调用；名称精确匹配，`["*"]` 允许工具目录中的所有名称。星号不能与名称混用。apiserver 也需要配置 `Tracing.Tools`。`profiler`、`irqtracing` 必须通过 `/v1/profiling` 调用，不能由节点白名单放开。白名单不影响常驻采集和自动追踪。工具必须支持同步 toolstream 输出并传播存储确认错误，不能覆盖节点生成的路径、输出、任务及 scope 参数。

通过配置 API 更新 `Tracing.Tools` 后，新调用按新名单准入。已有任务仍可查询。

接口、参数和结果见 [CLI Tracing API](../reference/tracing-api_zh.md)。

### 6. 数据存储

#### 6.1 Elasticsearch/OpenSearch

```toml
# Storage configuration
[Storage]
    # Elasticsearch and OpenSearch Storage
    #
    # Store the tracing and events data of linux kernel to ES/OS.
    #
    # - Address
    # Port 9200 is commonly used for Elasticsearch/OpenSearch HTTP APIs.
    # e.g.
    # http://127.0.0.1:9200
    # https://127.0.0.1:9200
    #
    # Address, Username, and Password must be either all empty (disabled) or
    # all configured (enabled). Partial connection settings are invalid.
    #
    # - Index
    # Elasticsearch or OpenSearch index, a logical namespace that holds a collection of
    # documents for huatuo-bamai.
    # Default: huatuo_bamai
    #
    # - Username
    # - Password
    # There are no default connection credentials.
    #
    [Storage.Elasticsearch]
        # Address = "http://127.0.0.1:9200"
        # Index = "huatuo_bamai"
        # Username = "elastic"
        # Password = "REPLACE_WITH_PASSWORD"
```

| 字段 | 说明 |
| --- | --- |
| `Address` | Elasticsearch/OpenSearch 服务地址，支持 HTTP/HTTPS，默认为空。`Address`、`Username`、`Password` 全部为空时禁用该存储后端；启用时必须同时配置，缺少任一项会导致启动失败。 |
| `Index` | 保存追踪与事件数据的索引名称，默认 `huatuo_bamai`。 |
| `Username` | Basic Auth 用户名，默认为空。 |
| `Password` | Basic Auth 密码，默认为空。生产环境建议使用强密码并启用 HTTPS。 |

**可选的 Profiling 索引映射**

新建 Elasticsearch 主索引时，可将以下映射合入建索引请求。已有索引模板时，将相应字段合入模板的 `mappings`。

```json
{
	"mappings": {
		"properties": {
			"profile_data": {
				"properties": {
					"first_ms": { "type": "long" },
					"last_ms": { "type": "long" },
					"profile": { "type": "object", "enabled": false }
				}
			}
		}
	}
}
```

CPU 查询使用 `first_ms` 和 `last_ms` 筛选可能包含选区样本的窗口。apiserver 从 `_source` 读取完整的 pprof，再筛选样本。设置 `enabled: false` 可省去为各类 profile 内部字段建立索引的开销。这些字段仍可读回，但无法直接在 Elasticsearch 中搜索。

#### 6.2 本地文件

```toml
# LocalFile Storage
#
# Store data to local directory for troubleshooting on the host machine.
#
# - Path
# The directory for storing data. If the Path is empty, LocalFile will be disabled.
# Default: "huatuo-local"
#
# - RotationSizeMiB
# The maximum size in MiB of a record file before it gets rotated
# for per linux kernel tracer.
# Default: 100 MiB
#
# - MaxRotatedFiles
# The maximum number of old log files to retain for per tracer.
# Default: 10
#
[Storage.LocalFile]
    # Path = "huatuo-local"
    # RotationSizeMiB = 100
    # MaxRotatedFiles = 10
```

| 字段 | 说明 |
| --- | --- |
| `Path` | 本地数据存储目录，默认 `huatuo-local`。设为空字符串时禁用本地文件存储；启用时建议使用绝对路径。 |
| `RotationSizeMiB` | 每个追踪器记录文件的轮转大小，单位 MiB，默认 `100`。 |
| `MaxRotatedFiles` | 每个追踪器最多保留的历史文件数，默认 `10`。超出数量后删除最早的文件。 |

### 7. 自动追踪

自动追踪根据资源使用情况和配置阈值触发性能采集。

IOTracing、IRQTracing 和 Dropwatch 各自使用整数配置 `KernelLineMode`。主内核默认只查符号（`0`）。`1` 补充文件和行号。`2` 再展开可用的 DWARF 内联帧。IOTracing 和 Dropwatch 只采集内核栈。

通过 Node API 更新 `KernelLineMode` 不会重启正在运行的追踪器。IOTracing 在注册时读取配置，修改后需重启 `huatuo-bamai` 才能生效。IRQTracing 和 Dropwatch 在各自的追踪器下次启动时读取新值。Node API 不支持单独重启追踪器。

CPUIdle 和 CPUSys 调用 `perf` 或 `profiler` 时均使用默认模式 `0`。所有模式下，用户态 C/C++ 都会查询源码行并尝试展开 DWARF 内联帧。Go 程序通过 `pclntab` 查询，每个地址最多返回一个源码位置。

工具按 PID 缓存进程映射。栈中有地址不在任何已缓存映射内时，工具可为该栈补读一次 `/proc/<pid>/maps`。进程启动时间和可执行文件均匹配且缓存有余量时，工具只补充与旧映射不重叠的代码映射。补查若确认进程启动时间或可执行文件已变，本次用户栈只显示原始地址。已有映射在采集期间不刷新。PID 复用、进程执行新程序或地址重映射可能导致用户态符号和行号缺失或指向旧代码。重新采集会读取当前映射。

开发版配置中的 `EnableLine` 改名为 `KernelLineMode`，数值保持不变。旧版 `SourceLines` 为 `true` 时改用 `KernelLineMode = 2`，为 `false` 时改用 `KernelLineMode = 0`。

主内核和原生用户程序的 DWARF 解析仅支持 x86-64 ELF。其他架构保留符号名或地址。用户态缺少函数名时，`ELF` 表示文件中的虚拟地址，`PC` 表示运行时地址。通过 `pclntab` 查询 Go 源码不受此限制。

查询主内核源码时，工具从 `/sys/kernel/notes` 读取运行内核的 GNU Build ID。工具依次检查 `/usr/lib/debug/.build-id/xx/rest.debug`（`xx` 为 ID 的前两位十六进制数字，`rest` 为剩余部分）、`/usr/lib/debug/boot/vmlinux-<release>` 和 `/usr/lib/debug/lib/modules/<release>/vmlinux`。工具使用首个 Build ID 匹配、必要的 DWARF 调试节可用且 `.text` 大小与运行内核的代码区间长度一致的文件。找不到可用文件时，栈中保留可用的内核符号或原始地址。

`AutoTracing.CPUIdle.ToolName` 和 `AutoTracing.CPUSys.ToolName` 可分别设为 `perf` 或 `profiler`，缺省为 `perf`；空字符串及其他值无效。配置更新后，下一次触发使用新工具，运行中的采集不变。

- `perf` 使用 `huatuo-bamai-infinity-auto-flamegraph` 数据源按文档 ID 读取事件中的 `flamedata`。当事件的 `profile_tool=perf` 且 `flamedata` 为非空数组时，Grafana 和 MCP 提供火焰图链接。Grafana 可独立于 huatuo-apiserver 展示。Elasticsearch 地址或凭据变更时，同步更新该数据源。
- `profiler`：使用原生 CPU on-CPU 采集，将 profile 独立存入 Elasticsearch，通过 huatuo-apiserver 的 Pyroscope 兼容接口展示。需要启用 bamai 的 Elasticsearch 存储，且不能使用 `--disable-storage`。事件保留触发指标，`flamedata` 为 `null`。

两种工具均使用 `RunTracingToolTimeout` 指定采集秒数。工具失败时不自动切换。

点击 Grafana CPU 事件列表的火焰图入口，打开所选事件对应的图。两种工具的展示时间都取自事件的 `started_timestamp` 和 `uploaded_timestamp`。
也可在 **HuaTuo Continuous Profiling** 面板中按宿主机或容器查询 `profiler` 结果。将 Task ID 设为事件的 `tracer_task_id`，将 `type` 设为 `process_cpu:cpu:nanoseconds:cpu:nanoseconds`，并选择覆盖采样时段的时间范围。 [查看火焰图](/docs/best-practice/continuous-profiling_zh.md#5-查看火焰图)

#### 7.1 容器 CPU 突增

```toml
# cpuidle
#
# For a high cpu usage all of a sudden in containers.
#
# - UserThreshold
# User CPU usage must exceed this threshold and its increase must exceed
# DeltaUserThreshold.
# Default: 75%
#
# - SysThreshold
# System CPU usage must exceed this threshold and its increase must exceed
# DeltaSysThreshold.
# Default: 45%
#
# - UsageThreshold
# Total CPU usage (system + user) must exceed this threshold and
# its increase must exceed DeltaUsageThreshold.
# Default: 90%
#
# - DeltaUserThreshold
# User CPU usage increase from the previous sample, in percentage points.
# Default: 45 percentage points
#
# - DeltaSysThreshold
# System CPU usage increase from the previous sample, in percentage points.
# Default: 20 percentage points
#
# - DeltaUsageThreshold
# Total CPU usage increase from the previous sample, in percentage points.
# Default: 55 percentage points
#
# - Interval
# The sample interval of the cpu usage for all containers.
# Default: 10s
#
# - IntervalTracing
# Time since last run. Avoid frequently executing this tracing to prevent
# damage to the system.
# Default: 1800s
#
# - RunTracingToolTimeout
# The executing time of this tracing program.
# Default: 10s
#
# NOTE:
# Running this performance tool, when:
# 1. UserThreshold and DeltaUserThreshold are true, or
# 2. SysThreshold and DeltaSysThreshold are true, or
# 3. UsageThreshold and DeltaUsageThreshold
#
[AutoTracing.CPUIdle]
    # ToolName: perf (default) or profiler. Both use RunTracingToolTimeout.
    # ToolName = "perf"
    # UserThreshold = 75
    # SysThreshold = 45
    # UsageThreshold = 90
    # DeltaUserThreshold = 45
    # DeltaSysThreshold = 20
    # DeltaUsageThreshold = 55
    # Interval = 10
    # IntervalTracing = 1800
    # RunTracingToolTimeout = 10
```

| 字段 | 说明 |
| --- | --- |
| `UserThreshold` | 用户态 CPU 使用率阈值，默认 `75%`。 |
| `SysThreshold` | 系统态 CPU 使用率阈值，默认 `45%`。 |
| `UsageThreshold` | 总 CPU 使用率阈值，默认 `90%`。 |
| `DeltaUserThreshold` | 用户态 CPU 使用率相对上次采样的增量阈值，默认 `45` 个百分点。 |
| `DeltaSysThreshold` | 系统态 CPU 使用率相对上次采样的增量阈值，默认 `20` 个百分点。 |
| `DeltaUsageThreshold` | 总 CPU 使用率相对上次采样的增量阈值，默认 `55` 个百分点。 |
| `Interval` | 容器 CPU 使用率采样间隔，单位秒，默认 `10`。 |
| `IntervalTracing` | 两次自动追踪之间的最小间隔，单位秒，默认 `1800`（30 分钟）。 |
| `RunTracingToolTimeout` | 采集时长，单位秒，默认 `10`。 |

**触发条件**：满足追踪间隔后，以下任一组的使用率及其增量均严格大于对应阈值时，容器成为追踪候选：

- `UserThreshold` 与 `DeltaUserThreshold`；
- `SysThreshold` 与 `DeltaSysThreshold`；
- `UsageThreshold` 与 `DeltaUsageThreshold`。

**容器过滤**：通过 `Included` 和 `Excluded` 规则数组控制监控范围。

```toml
# CPUIdle-specific filtering rules (array form, supports multiple rules)
# Use [[double-bracket]] syntax to define each rule entry.
#
# Supported fields:
# - container_namespace: namespace label of the container
# - container_hostname: hostname of the container
# - container_type: container type (CPUIdle selects normal containers)
# - container_qos: qos level (guaranteed, burstable, besteffort)
#
# Pattern uses regex matching.
#
# Logic:
# - No rules: all containers are monitored
# - Excluded only: blacklist, matched containers are skipped
# - Included only: whitelist, only matched containers are monitored
# - Both: containers must match Included AND not match Excluded
#
# Examples:
# # Blacklist: ignore besteffort containers
# [[AutoTracing.CPUIdle.Filter.Excluded]]
#     Field = "container_qos"
#     Pattern = "besteffort"
#
# # Whitelist: only monitor application namespaces
# [[AutoTracing.CPUIdle.Filter.Included]]
#     Field = "container_namespace"
#     Pattern = "^application-"
#
# # Combine: monitor application namespaces except kube-system
# [[AutoTracing.CPUIdle.Filter.Included]]
#     Field = "container_namespace"
#     Pattern = ".*"
# [[AutoTracing.CPUIdle.Filter.Excluded]]
#     Field = "container_namespace"
#     Pattern = "^kube-system$"
```

| 字段 | 说明 |
| --- | --- |
| `Filter` | 容器过滤规则，默认无规则，监控所有容器。使用 TOML 数组表 `[[...]]` 定义规则，每条包含过滤字段 `Field` 和正则表达式 `Pattern`。 |

- 仅配置 `Excluded`：排除匹配的容器。
- 仅配置 `Included`：仅监控匹配的容器。
- 同时配置两者：监控匹配 `Included` 且不匹配 `Excluded` 的容器。

#### 7.2 宿主机 CPU 突增

```toml
# cpusys
#
# For a high system cpu usage all of a sudden on host machine.
#
# - SysThreshold
# System CPU usage must exceed this threshold and its increase must exceed
# DeltaSysThreshold.
# Default: 45%
#
# - DeltaSysThreshold
# System CPU usage increase from the previous sample, in percentage points.
# Default: 20 percentage points
#
# - Interval
# The sample interval of the cpu usage for host machine.
# Default: 10s
#
# - IntervalTracing
# Minimum time between profiling runs.
# Default: 1800s
#
# - RunTracingToolTimeout
# The executing time of this tracing program.
# Default: 10s
#
# NOTE:
# Running this performance tool, when:
# SysThreshold and DeltaSysThreshold are true.
#
[AutoTracing.CPUSys]
    # ToolName: perf (default) or profiler. Both use RunTracingToolTimeout.
    # ToolName = "perf"
    # UserThreshold = 75
    # DeltaUserThreshold = 45
    # UsageThreshold = 90
    # DeltaUsageThreshold = 55
    # SysThreshold = 45
    # DeltaSysThreshold = 20
    # Interval = 10
    # IntervalTracing = 1800
    # RunTracingToolTimeout = 10
```

| 字段 | 说明 |
| --- | --- |
| `UserThreshold` / `DeltaUserThreshold` | 宿主机用户态使用率 / 增量阈值，默认 `75%` / `45` 个百分点。 |
| `UsageThreshold` / `DeltaUsageThreshold` | 宿主机总执行 CPU 使用率 / 增量阈值，默认 `90%` / `55` 个百分点。 |
| `SysThreshold` | 宿主机系统态 CPU 使用率阈值，默认 `45%`。 |
| `DeltaSysThreshold` | 系统态 CPU 使用率相对上次采样的增量阈值，默认 `20` 个百分点。 |
| `Interval` | 宿主机 CPU 使用率采样间隔，单位秒，默认 `10`。 |
| `IntervalTracing` | 两次追踪之间的最小间隔，单位秒，默认 `1800`。 |
| `RunTracingToolTimeout` | 采集时长，单位秒，默认 `10`。 |

**触发条件**：共用冷却结束后，system/user/total 任一组的使用率及增幅同时严格超过阈值即可触发。
system 使用上表中的 CPUSys 阈值；user 和 total 分别使用 CPUSys 的
UserThreshold/DeltaUserThreshold（默认 75/45）和
UsageThreshold/DeltaUsageThreshold（默认 90/55），与 CPUIdle 独立配置。
使用率单位为百分比，增幅单位为百分点。三组条件均按阈值严格比较，0 为普通阈值，不表示关闭。
主机三组条件共用 CPUSys 的采集和冷却，不与容器触发状态共享。

#### 7.3 容器 D 状态负载

常规阈值触发依赖 Legacy cgroup v1 的负载统计接口。cgroup v2 可通过 `EnableDebug = true` 采集栈。

火焰图快照默认关闭。将 `EnableProfiling` 设为 `true` 并配置 Elasticsearch 后，dload 才会发布采到的有效任务栈。仅配置 LocalFile 时，文本仍写入本地，`profile_status` 为 `disabled`。`--disable-storage` 关闭持久化。状态与看板用法见 [dload 参考页](../reference/autotracing_zh.md#容器-d-状态负载)。

```toml
# dload
#
# linux tasks D state profiling for containers.
#
# - ThresholdLoad
# D-state load average threshold for each container. Profiling is triggered
# when D-state load exceeds this value and IntervalTracing has elapsed.
# Default: 5
#
# - Interval
# The sample interval of the load for all containers.
# Default: 10s
#
# - IntervalTracing
# Time since last run. Avoid frequently executing this tracing to prevent
# damage to the system.
# Default: 1800s
#
# - EnableDebug
# Bypass ThresholdLoad and IntervalTracing; include task stacks regardless
# of task state. For debugging only.
# Default: false
#
[AutoTracing.Dload]
    # ThresholdLoad = 5
    # Interval = 10
    # IntervalTracing = 1800
    # EnableDebug = false
    # EnableProfiling = false
```

| 字段 | 说明 |
| --- | --- |
| `ThresholdLoad` | 容器 D 状态（不可中断睡眠）任务的负载平均值阈值，默认 `5`。D 状态负载严格大于该值且满足 `IntervalTracing` 时触发追踪；不使用包含运行中任务的总负载判断。 |
| `Interval` | 容器负载采样间隔，单位秒，默认 `10`。 |
| `IntervalTracing` | 两次自动追踪之间的最小间隔，单位秒，默认 `1800`（30 分钟）。 |
| `EnableDebug` | 调试开关，默认 `false`。支持 Legacy cgroup v1 和 cgroup v2。启用后跳过负载阈值和最小追踪间隔检查，尝试采集容器及宿主机各状态任务的栈，可能增加开销，仅用于调试。cgroup v2 的调试事件省略负载统计字段。 |
| `EnableProfiling` | 发布 Dload 火焰图快照，默认 `false`。需要启用 Elasticsearch。修改后重启 huatuo-bamai 生效。 |

#### 7.4 容器 I/O 性能

```toml
# iotracing
#
# io profiling for containers.
#
# - WbpsThreshold
# NVMe write throughput threshold in MiB/s. Both throughput and utilization
# must exceed their thresholds for two consecutive samples.
# Default: 1500 MiB/s
#
# - RbpsThreshold
# NVMe read throughput threshold in MiB/s. Both throughput and utilization
# must exceed their thresholds for two consecutive samples.
# Default: 2000 MiB/s
#
# - UtilThreshold
# Disk busy time percentage. Two consecutive samples must exceed this value.
# NVMe devices also require RbpsThreshold or WbpsThreshold to be exceeded.
# Default: 90%
#
# - AwaitThreshold
# Average read or write IO wait time in ms. Two consecutive samples exceeding
# this threshold trigger tracing independently of utilization and throughput.
# Default: 100ms
#
# - RunTracingToolTimeout
# The executing time of this tracing tool.
# Default: 10s
#
# - MaxProcDump
# The number of processes displayed by iotracing tool.
# Default: 10
#
# - MaxFilesPerProcDump
# The number of files per process displayed by iotracing tool.
# Default: 5
#
[AutoTracing.IOTracing]
    # KernelLineMode = 0
    # WbpsThreshold = 1500
    # RbpsThreshold = 2000
    # UtilThreshold = 90
    # AwaitThreshold = 100
    # RunTracingToolTimeout = 10
    # MaxProcDump = 10
    # MaxFilesPerProcDump = 5
```

| 字段 | 说明 |
| --- | --- |
| `WbpsThreshold` | NVMe 写吞吐量阈值，单位 MiB/s，默认 `1500`。写吞吐量和磁盘利用率都需连续两次采样超过各自阈值。 |
| `RbpsThreshold` | NVMe 读吞吐量阈值，单位 MiB/s，默认 `2000`。读吞吐量和磁盘利用率都需连续两次采样超过各自阈值。 |
| `UtilThreshold` | 磁盘忙碌时间百分比阈值，默认 `90`。非 NVMe 设备连续两次采样超过该值时触发；NVMe 设备还需满足读或写吞吐量条件。 |
| `AwaitThreshold` | 平均读或写 IO 等待时间阈值，单位 ms，默认 `100`。读等待或写等待连续两次采样超过该值即可触发，不要求同时满足利用率和吞吐量条件。 |
| `RunTracingToolTimeout` | IO 追踪工具执行超时，单位秒，默认 `10`。 |
| `MaxProcDump` | IO 追踪结果中最多显示的进程数，默认 `10`。 |
| `MaxFilesPerProcDump` | 每个进程最多显示的文件数，默认 `5`。 |
| `KernelLineMode` | 主内核栈默认只查符号（`0`）。`1` 补充文件和行号，`2` 再展开可用的内联帧。 |

#### 7.5 宿主机匿名内存突增

该模块检测宿主机匿名内存突增，触发后记录按 RSS 排序的进程信息，并尝试采集运行时内存快照。匿名内存取 `/proc/meminfo` 中 `Active(anon)` 与 `Inactive(anon)` 之和。历史采样窗口填满后，增长比例和占总内存比例必须同时达到阈值，并满足追踪间隔才会上报。

```toml
# memory burst
#
# Detect host anonymous-memory bursts and capture snapshots of top RSS processes.
#
# - Interval
# The sample interval of Active(anon) + Inactive(anon) from /proc/meminfo.
# Default: 10s
#
# - DeltaMemoryBurst
# Anonymous-memory growth relative to the oldest sample in the full history
# window. 100% means doubling, e.g., from 200 MiB to 400 MiB.
# Default: 100%
#
# - DeltaAnonThreshold
# Active(anon) + Inactive(anon) as a percentage of host MemTotal.
# Both this threshold and DeltaMemoryBurst must be reached to report a burst.
# Default: 70%
#
# - IntervalTracing
# Time since last run. Avoid frequently executing this tracing
# to prevent damage to the system.
# Default: 1800s
#
# - DumpProcessMaxNum
# Maximum RSS-ranked processes retained in the event.
# Runtime snapshots follow this ranking, capped at 3 processes.
# Default: 10
#
[AutoTracing.MemoryBurst]
    # DeltaMemoryBurst = 100
    # DeltaAnonThreshold = 70
    # Interval = 10
    # IntervalTracing = 1800
    # DumpProcessMaxNum = 10
```

| 字段 | 说明 |
| --- | --- |
| `DeltaMemoryBurst` | 匿名内存相对历史窗口最早采样值的增长比例阈值，默认 `100%`，即至少翻倍，例如从 200 MiB 增至 400 MiB。 |
| `DeltaAnonThreshold` | 匿名内存占宿主机 `MemTotal` 的比例阈值，默认 `70%`，范围 `0–100`；表示占比，不是增长比例。 |
| `Interval` | 宿主机匿名内存采样间隔，单位秒，默认 `10`。 |
| `IntervalTracing` | 两次内存突发追踪之间的最小间隔，单位秒，默认 `1800`（30 分钟）。 |
| `DumpProcessMaxNum` | 按 RSS 降序保留的进程数上限，默认 `10`。尝试为排名前 `min(DumpProcessMaxNum, 3)` 个进程采集运行时快照；大于 `3` 时只增加排名数量。 |

快照支持范围、采集预算和输出裁剪规则见[自动追踪字段](/docs/reference/autotracing_zh.md#宿主机匿名内存)。

#### 7.6 容器内存阈值快照

容器内存达到条件时，尝试采集 Go、HotSpot 或 CPython 运行时快照。默认开启；将 `memory_threshold_snapshot` 加入全局 `BlackList` 并重启 `huatuo-bamai` 服务可关闭。运行时支持仍为实验性，需在目标版本验证，不保证在 OOM 前完成采集。

```toml
# Capture Go/Java/Python snapshots under container memory pressure.
# Add memory_threshold_snapshot to the global BlackList and restart to disable it.
# v1 uses a usage threshold; v2 checks usage after native high/max events.
# Registration and hard-limit changes also trigger a usage check.
# memory.high is never changed; v2 cannot notify at arbitrary percentages.
# IntervalTracing is the node-wide minimum interval in seconds after each
# successful or failed capture attempt.
# RunTracingToolTimeout is the capture timeout in seconds for all runtimes.
# Timeouts cannot interrupt synchronous syscalls; capture may delay shutdown.
[AutoTracing.MemoryThresholdSnapshot]
    # ThresholdPercent = 90
    # IntervalTracing = 300
    # RunTracingToolTimeout = 2
    # MaxMemoryObjectEntries = 10
```

| 字段 | 说明 |
| --- | --- |
| `ThresholdPercent` | 容器内存使用量占限额的百分比阈值，默认 `90`，范围 `1–100`。触发方式受 cgroup 版本影响，见下方说明。 |
| `IntervalTracing` | 成功或失败采集尝试完成后的节点级最小间隔，单位秒，默认 `300`，必须为正数。 |
| `RunTracingToolTimeout` | 运行时采集超时，单位秒，默认 `2`，必须为正数。超时采用协作式取消，不含运行时识别和保存时间，不能中断同步系统调用，因此不是整个操作的耗时上限。 |
| `MaxMemoryObjectEntries` | 单次快照最多保留的内存对象排序条目数，默认 `10`，范围 `1–100`。最终 JSON 上限为 512 KiB，超限时裁剪。 |

**触发条件**：cgroup v1 注册配置比例对应的内存阈值；cgroup v2 在 `high` 或 `max` 事件后检查当前使用量与限额的比例，不设置 `memory.high`，不能保证在恰好达到配置比例时收到通知。两种版本均在注册和硬限制变化时检查水位。

**启用条件**：需要 Linux、memory cgroup、已启用的 Pod 管理器、kubelet 元数据、宿主机 PID/procfs/cgroup 视图、内核 BTF，以及 BPF 和目标进程内存访问权限。`--procfs-prefix` 不会重定向快照的进程内存读取。

监控运行中的普通容器和可重启 init sidecar，每个容器需有独立的 memory cgroup。最多监听 4096 个容器；注册失败或监听失效后不自动重试，需检查日志并在修复后重启 `huatuo-bamai` 服务。

#### 7.7 中断利用率异常

该模块检测单个 CPU 的 irq+softirq 利用率异常，并调用 `irqtracing` 采集
softirq source 和 victim 调用栈。自动触发事件记录触发规则、CPU 和发布状态，通过 `tracer_task_id` 关联独立 profile。
IRQ profile 写入 profiling 存储，需要
配置 Elasticsearch。窗口可查询且发布标记保存成功后，任务才成功；仅配置
LocalFile 不足以保存该结果。

```toml
# irqtracing
#
# Detect per-cpu irq+softirq utilization spikes. When enough cpus rise at
# the same time (see Rules), an eBPF program is attached for
# RunTracingToolTimeout seconds to capture the softirq source/victim stacks
# and a flame graph.
#
# - SampleInterval
# The sample interval of /proc/stat per-cpu irq+softirq utilization.
# Default: 2s
#
# - RunTracingToolTimeout
# The executing time of this tracing program.
# Default: 3s
#
# - IntervalTracing
# Time since last run. Avoid frequently executing this tracing to prevent
# damage to the system.
# Default: 300s
#
# - MaxEventsPerSecond
# Maximum source and victim stack samples collected per second on the
# traced CPU. The budget is divided between softirq raise and entry probes.
# Default: 1000
#
# - Rules
# Trigger conditions. Evaluated in order; the first match wins.
#
# Spike rule: fires when >= CPUsThreshold cpus simultaneously rise by >=
# PercentDeltaThreshold percentage points and >= RelativeIncreaseThreshold%
# relative to the previous sample.
#
# Sustained rule: fires when a single CPU's irq+softirq util stays >=
# PercentThreshold for SampleThreshold consecutive samples.
#
[AutoTracing.IRQTracing]
    # KernelLineMode = 0
    # SampleInterval = 2
    # RunTracingToolTimeout = 3
    # IntervalTracing = 300
    # MaxEventsPerSecond = 1000
    # CPUsThreshold = 3
    # PercentDeltaThreshold = 20
    # RelativeIncreaseThreshold = 30
    # SampleThreshold = 10
    # PercentThreshold = 80
```

| 字段 | 说明 |
| --- | --- |
| `SampleInterval` | 各 CPU 的 irq+softirq 利用率采样间隔，数据来自 `/proc/stat`，单位秒，默认 `2`。 |
| `RunTracingToolTimeout` | 单次 `irqtracing` 采集时长，单位秒，默认 `3`。 |
| `IntervalTracing` | 两次触发之间的最小间隔，单位秒，默认 `300`。 |
| `MaxEventsPerSecond` | 被跟踪 CPU 上每秒采集的 source 与 victim 栈样本总上限，默认 `1000`，范围 `2–8589934590`。额度尽量均分给 `softirq_raise` 和 `softirq_entry`，默认各 `500` 条/秒。 |
| `CPUsThreshold`、`PercentDeltaThreshold` 和 `RelativeIncreaseThreshold` | 控制多 CPU irq+softirq 利用率突增规则；两个阈值分别表示利用率增加的百分点和相对上一采样值的增长百分比。 |
| `SampleThreshold` 和 `PercentThreshold` | 控制单 CPU irq+softirq 持续高利用率规则的连续采样次数和利用率阈值。 |
| `KernelLineMode` | 主内核默认只查符号（`0`）。`1` 补充文件和行号。`2` 再展开可用的 DWARF 内联帧。 |

#### 7.8 SchedBlame CPU 竞争归因

SchedBlame 估算所选容器 CPU cgroup 的外部 CPU 竞争。当当前一秒的竞争比例
超过该目标基于历史数据计算的自适应阈值时，生成
`sched-blame-external` 事件。

要同时关闭事件追踪和指标采集，将 `sched_blame` 加入 `BlackList` 后重启
`huatuo-bamai`，或在启动时传入 `--disable-tracing sched_blame`。

```toml
[AutoTracing.SchedBlame]
    # PriorityContainer = ""
    # SliceDropPercent = 0
    # ExternalContentionP99Factor = 1.0
    # SliceBatchMaxSize = 128
    # PerfPerCPUBufferBytes = 524288
    # PerfWakeupWatermarkBytes = 8192
    # PerfQueueMaxRecords = 8192
    # PerfQueueDrainIntervalMs = 100
```

- **PriorityContainer** 为指定容器预留一个独立于候选过滤规则的槽位。可填写 hostname、完整容器 ID 或唯一 ID 前缀，默认为空。
- **SliceDropPercent**：传输前随机丢弃的已完成调度时间片百分比。有效范围
  `0..99`，默认 `0`。
- **ExternalContentionP99Factor**：应用于目标历史 P99 外部竞争比例的非负倍数。默认
  `1.0`。
- **SliceBatchMaxSize**：每个 perf 记录最多包含的时间片数。有效范围 `1..128`，
  默认 `128`。
- **PerfPerCPUBufferBytes**：每个 CPU 请求的 perf ring 数据容量。默认
  `524288`。
- **PerfWakeupWatermarkBytes**：reader 唤醒水位，必须为正数且小于实际每 CPU
  ring 容量。默认 `8192`。
- **PerfQueueMaxRecords**：共享的已解码记录队列容量。默认 `8192`。
- **PerfQueueDrainIntervalMs**：执行有界队列排空和评估检查的间隔。有效范围
  `1..1000`，默认 `100`。

SchedBlame 对自动选择的候选容器应用 `Filter.Included` 和 `Filter.Excluded`。省略 `container_type` 规则时只选普通业务容器，单独配置 QoS 也遵循此范围。省略 QoS 规则时接受全部 QoS 类别。

要选择**任意类型**（包括 sidecar）的 Guaranteed 或 Burstable 容器，请同时配置以下两条规则。所有 Included 条件都要满足。第一条允许所有容器类型，第二条精确匹配两种 QoS 中的任一种，因此 BestEffort 容器不会入选。

```toml
[[AutoTracing.SchedBlame.Filter.Included]]
    Field = "container_type"
    Pattern = ".*"

[[AutoTracing.SchedBlame.Filter.Included]]
    Field = "container_qos"
    Pattern = "^(guaranteed|burstable)$"
```

如需逐窗口 CSV，运行 `sched-blame --output-format csv --output-path contention.csv`。[SchedBlame 分析说明](../best-practice/sched-blame-analysis_en.md)

#### 7.9 已知问题标记

```toml
# Autotracing configuration.
#
# - IssuesList
# Known issue filters for autotracing.
#
[AutoTracing]
    IssuesList = []
```

| 字段 | 说明 |
| --- | --- |
| `IssuesList` | 已知问题过滤器。格式 `[["问题名称", "正则"], ...]`。采集到的堆栈匹配正则时标记为对应问题名称，默认 `[]`。当前用于 dload 追踪。示例：`IssuesList = [["known_issue1", "softlockup"], ["known_issue2", "alloc_pages.*failed"]]` |

### 8. 事件追踪

本节配置调度、内存回收、网络和硬件事件的采集条件。

#### 8.1 调度 tick 间隔

```toml
# scheduler tick interval
#
# Trace long scheduler tick intervals.
#
# - IntervalThreshold
# When the scheduler tick interval reaches the threshold, huatuo-bamai
# will collect kernel context.
# Default: 10000000 in nanoseconds, 10ms
#
[EventTracing.SchedTick]
    # IntervalThreshold = 10000000
```

| 字段 | 说明 |
| --- | --- |
| `IntervalThreshold` | 调度 tick 间隔阈值，单位纳秒，默认 `10000000`（10 ms）。达到阈值时采集事件。过长的 tick 间隔可用于推断 CPU 异常停顿，但不能单独证明软中断被禁用。 |

#### 8.2 内存回收阻塞

```toml
# memreclaim
#
# The memory reclaim may block the process, if one process is blocked
# for a long time, reporting the events to userspace.
#
# - BlockedThreshold
# The blocked time when memory reclaiming.
# Default: 900000000ns, 900ms
#
[EventTracing.MemoryReclaim]
    # BlockedThreshold = 900000000
```

| 字段 | 说明 |
| --- | --- |
| `BlockedThreshold` | 内存回收阻塞时间阈值，单位纳秒，默认 `900000000`（900 ms）。进程因内存回收阻塞超过该时间时，上报事件并采集上下文。 |

#### 8.3 网络接收延迟

```toml
# networking rx latency
#
# linux net stack rx latency for every tcp skbs.
#
# - Driver2NetRx
# The latency from driver to net rx, e.g., netif_receive_skb.
# Default: 5ms
#
# - Driver2TCP
# The latency from driver to tcp rx, e.g., tcp_v4_rcv.
# Default: 10ms
#
# - Driver2Userspace
# The latency from driver to userspace copy data, e.g., skb_copy_datagram_iovec.
# Default: 115ms
#
# - ExcludedHostNetnamespace
# Don't care the skbs, packets in the host net namespace.
# Default: true
#
[EventTracing.NetRxLatency]
    # Driver2NetRx = 5
    # Driver2TCP = 10
    # Driver2Userspace = 115
    # ExcludedHostNetnamespace = true

[[EventTracing.NetRxLatency.Filter.Excluded]]
    Field = "container_qos"
    Pattern = "(?i)^besteffort$"
```

| 字段 | 说明 |
| --- | --- |
| `Driver2NetRx` | 从驱动到网络层接收的延迟阈值，单位毫秒，默认 `5`，例如到达 `netif_receive_skb` 的延迟。 |
| `Driver2TCP` | 从驱动到 TCP 协议栈接收的延迟阈值，单位毫秒，默认 `10`，例如到达 `tcp_v4_rcv` 的延迟。 |
| `Driver2Userspace` | 从驱动到用户态数据拷贝的延迟阈值，单位毫秒，默认 `115`，例如到达 `skb_copy_datagram_iovec` 的延迟。 |
| `Filter.Excluded` | 对已解析的容器应用正则排除规则。随附配置排除 BestEffort 容器，无法解析到容器的事件通过此过滤。 |
| `ExcludedHostNetnamespace` | 是否排除宿主机网络命名空间中的数据包延迟，默认 `true`。 |

#### 8.4 网卡事件

```toml
# netdev events
#
# monitor the net device events.
#
# - DeviceList
# Full-match regex patterns for the net devices we take care of.
# Literal names such as "eth0" keep exact-match behavior.
# Default: [] is empty, meaning no devices.
#
[EventTracing.Netdev]
    DeviceList = ["eth0", "eth1", "bond4", "lo"]
```

| 字段 | 说明 |
| --- | --- |
| `DeviceList` | 监控网卡事件的完整匹配正则列表，内置默认值为 `[]`，即不监控设备。配置文件显式设置为 `["eth0", "eth1", "bond4", "lo"]`。`"eth0"` 等字面量精确匹配，`"bond[0-9]+"` 等模式可匹配多块网卡。 |

#### 8.5 丢包

```toml
# dropwatch
#
# monitor packets dropped events in the Linux kernel.
#

# NOT supported (go-pcap limitation):
# icmp, icmp6, igmp, vrrp, ah, esp, pim and other raw IP protocol keywords
# CIDR prefix length notation (e.g. /24) is not supported for subnet masks;
# use dotted-decimal notation instead (e.g. mask 255.255.255.0)
[EventTracing.Dropwatch]
    # KernelLineMode = 0
    Filter = "tcp"
```

| 字段 | 说明 |
| --- | --- |
| `Filter` | 独立 `dropwatch` 追踪器使用的 tcpdump 风格过滤表达式，默认 `"tcp"`。TCP 重传关联使用 `TCPRetransmit.Filter`。 |
| `MaxEventsPerSecond` | BPF 每秒最多输出的 dropwatch 事件数，默认 `100`，设为 `0` 表示不限速。 |
| `ExcludeContainers` | 预留的容器排除列表，默认 `[]`，当前配置后不生效。按调用栈抑制丢包事件应使用 `EventTracing.IssuesList`。 |
| `KernelLineMode` | 主内核栈默认只查符号（`0`）。`1` 补充文件和行号，`2` 再展开可用的内联帧。 |

#### 8.6 TCP 重传

```toml
# TCP retransmission tracing through tcpshark --mode retransmit. When local
# dropwatch correlation is enabled, the embedded collector uses the exact
# EventTracing.TCPRetransmit.Filter expression and does not emit raw drops.
# Tail Loss Probe collection is disabled by default.
# MaxEventsPerSecond limits events emitted by the BPF program; 0 disables
# rate limiting.
[EventTracing.TCPRetransmit]
    # Retransmission filter. Local correlation applies the same expression
    # to both inputs. Empty defaults to "tcp" in local mode and passes no
    # --filter flag when correlation is disabled.
    # Filter = ""
    # EnableTLP = false
    # EnableDropwatch = false
    # MaxEventsPerSecond = 100
```

| 字段 | 说明 |
| --- | --- |
| `EnableTLP` | 是否采集 `tcp_send_loss_probe` 事件，默认 `false`。 |
| `Filter` | TCP 重传过滤表达式。开启本地丢包关联时，两个输入使用相同的规范化表达式，空值回退为 `tcp`；关闭关联时，空值不传入 `--filter`。`Dropwatch.Filter` 仅控制独立的 dropwatch 追踪器。 |
| `EnableDropwatch` | 是否在 tcpshark 内关联重传与丢包，默认 `false`。需从 `BlackList` 移除 `tcp_retransmit`；独立的 `dropwatch` 追踪器可保持禁用。关联使用同一个 `Filter`，不单独输出原始丢包事件。 |
| `MaxEventsPerSecond` | BPF 每秒最多输出的 TCP 重传事件数，默认 `100`，设为 `0` 表示不限速。关联模式下，内嵌 dropwatch 使用同值但独立限速，默认两条输入各自最多 `100` 条/秒。超限时输出 `rate limit hit` 日志。 |

#### 8.7 硬件错误（RAS）

```toml
# ras
#
# Hardware error event tracing (RAS: Reliability, Availability, Serviceability).
# Captures MCE, EDAC, ACPI/GHES, PCIe AER, and MCE threshold (THR) events via eBPF.
#
# - MceThrBackoff
# Minimum interval in seconds between consecutive MCE threshold (THR) event saves.
# THR events are fired by the local-APIC threshold interrupt and can storm at high
# frequency; this cooldown prevents flooding storage with redundant records.
# Default: 1800s (30 minutes)
#
[EventTracing.Ras]
    # MceThrBackoff = 1800
```

| 字段 | 说明 |
| --- | --- |
| `MceThrBackoff` | MCE 阈值中断（THR）事件的最小存储间隔，单位秒，默认 `1800`（30 分钟）。THR 由 CPU 本地 APIC 阈值中断触发，纠正性硬件错误可能产生大量事件；缩短间隔会增加记录量和存储压力。 |

#### 8.8 摩尔线程 GPU XID 事件

```toml
# Mthreads GPU event tracing
#
# Groups all event-tracing knobs that target the Mthreads / MUSA
# GPU stack. New GPU-side tracers should be added under this
# section.
#
# - MthreadsXidLevel
# Minimum XID severity level that the mthreads_xid tracer will
# report. Anything strictly below this threshold is silently
# dropped. The tracer polls /proc/driver/musa/gpu<idx>/event_report
# every 1s. Valid values:
#   ""        — disabled; no event_report polling is processed
#   "notify"  — report all severities (most verbose)
#   "warning" — drop notify-level events
#   "fatal"   — only report fatal events (quietest)
# Default: "" (disabled)
#
[EventTracing.MthreadsGPU]
    # Example severity; leaving it commented keeps XID reporting disabled.
    # MthreadsXidLevel = "warning"
```

| 字段 | 说明 |
| --- | --- |
| `MthreadsXidLevel` | XID 事件报告的最低严重级别，可选 `""`（禁用）、`"notify"`、`"warning"`、`"fatal"`，低于所选级别的事件会被过滤。内置默认值为 `""`；注释中的 `"warning"` 仅为示例。 |

启用时需安装 MUSA 驱动，从全局 `BlackList` 移除 `mthreads_xid`，并将 `MthreadsXidLevel` 设为非空的有效级别。追踪器每秒轮询 `/proc/driver/musa/gpu*/event_report`，事件包含 UUID、XID ID、严重级别、作用域、PCI BDF、进程 ID 和附加上下文。

#### 8.9 已知问题抑制

```toml
# Linux kernel event tracing configuration.
#
# - IssuesList
# Known issue filters for event tracing.
#
[EventTracing]
    IssuesList = []
```

| 字段 | 说明 |
| --- | --- |
| `IssuesList` | 已知问题抑制规则，格式为 `[["名称", "正则"], ...]`，默认值为 `[]`。对 `net_rx_latency`，正则匹配生成的事件标题；对 `dropwatch`，正则匹配以换行符连接的内核调用栈。匹配后事件会被丢弃；配置的名称只用于标识规则，不会写入已保存事件。示例：`IssuesList = [["ignored_process", "comm=ignored_process"], ["neighbor_cleanup", "neigh_invalidate/"]]` |

### 9. 指标采集

本节配置系统、网络和设备指标的采集。`Included` 和 `Excluded` 使用正则表达式，过滤规则如下：

- 未配置规则：全部采集。
- 仅配置 `Excluded`：排除匹配项。
- 仅配置 `Included`：仅采集匹配项。
- 同时配置两者：采集匹配 `Included` 且不匹配 `Excluded` 的项。

#### 9.1 网卡基础统计

```toml
# Netdev statistic
#
# - EnableNetlink
# Use netlink instead of procfs net/dev to get netdev statistic.
# Query the target host or container network namespace.
# Default is "false".
#
# - DeviceIncluded
# Accept special devices in netdev statistic.
# Default: "" (empty), meaning include all.
#
# - DeviceExcluded
# Exclude special devices in netdev statistic.
# Default: "" (empty), meaning exclude nothing.
#
# Filter logic (applies to all Included/Excluded below):
# - No rules: all items are collected
# - Excluded only: blacklist, matched items are skipped
# - Included only: whitelist, only matched items are collected
# - Both: items must match Included AND not match Excluded
#
[MetricCollector.NetdevStats]
    # EnableNetlink = false
    # DeviceIncluded = ""
    DeviceExcluded = "^(lo)|(docker\\w*)|(veth\\w*)$"
```

| 字段 | 说明 |
| --- | --- |
| `EnableNetlink` | 是否使用 Netlink 替代 procfs 读取网卡统计，默认 `false`。Netlink 查询目标宿主机或容器的网络命名空间，需有权限访问该命名空间。 |
| `DeviceIncluded` | 纳入统计的网卡名称正则，默认 `""`（不限制纳入范围）。 |
| `DeviceExcluded` | 排除网卡的正则，内置默认值为 `""`（不排除）。配置文件显式设置上方正则，排除匹配的 lo、docker 和 veth 接口。 |

#### 9.2 网卡优先级流控（PFC）

```toml
# netdev dcb, DCB (Data Center Bridging)
#
# Collecting the DCB PFC (Priority-based Flow Control).
#
# - DeviceList
# Full-match regex patterns for the net devices we take care of.
# Literal names such as "eth0" keep exact-match behavior.
# Default: [] is empty, meaning no devices.
#
[MetricCollector.NetdevDCB]
    DeviceList = ["eth0", "eth1"]
```

| 字段 | 说明 |
| --- | --- |
| `DeviceList` | 采集 DCB PFC 信息的网卡完整匹配正则列表。内置默认值为 `[]`（不采集设备）；配置文件显式设置为 `["eth0", "eth1"]`。 |

#### 9.3 网卡硬件统计

```toml
# netdev hardware statistic
#
# Collecting the hardware statistic of net devices, e.g, rx_dropped.
#
# - DeviceList
# Full-match regex patterns for the net devices we take care of.
# Literal names such as "eth0" keep exact-match behavior.
# Default: [] is empty, meaning no devices.
#
[MetricCollector.NetdevHW]
    DeviceList = ["eth0", "eth1"]
```

| 字段 | 说明 |
| --- | --- |
| `DeviceList` | 采集硬件层统计（如 rx_dropped）的网卡完整匹配正则列表。内置默认值为 `[]`（不采集设备）；配置文件显式设置为 `["eth0", "eth1"]`。 |

#### 9.4 网卡队列统计（Qdisc）

```toml
# Qdisc
#
# - DeviceIncluded / DeviceExcluded
# Same as above.
#
[MetricCollector.Qdisc]
    # DeviceIncluded = ""
    DeviceExcluded = "^(lo)|(docker\\w*)|(veth\\w*)$"
```

| 字段 | 说明 |
| --- | --- |
| `DeviceIncluded` / `DeviceExcluded` | 网卡过滤正则，内置默认值均为 `""`，即不限制范围。配置文件显式设置 `DeviceExcluded` 为上方正则；过滤逻辑见本节开头。 |

#### 9.5 虚拟内存统计（vmstat）

```toml
# vmstat
#
# This metric supports host vmstat and cgroup vmstat.
# - IncludedOnHost / ExcludedOnHost: same as above, for host /proc/vmstat.
# - IncludedOnContainer / ExcludedOnContainer: same, for cgroup containers memory.stat.
#
[MetricCollector.Vmstat]
    IncludedOnHost = "allocstall|nr_active_anon|nr_active_file|nr_boost_pages|nr_dirty|nr_free_pages|nr_inactive_anon|nr_inactive_file|nr_kswapd_boost|nr_mlock|nr_shmem|nr_slab_reclaimable|nr_slab_unreclaimable|nr_unevictable|nr_writeback|numa_pages_migrated|pgdeactivate|pgrefill|pgscan_direct|pgscan_kswapd|pgsteal_direct|pgsteal_kswapd"
    ExcludedOnHost = "total"
    IncludedOnContainer = "active_anon|active_file|dirty|inactive_anon|inactive_file|pgdeactivate|pgrefill|pgscan_direct|pgscan_kswapd|pgsteal_direct|pgsteal_kswapd|shmem|unevictable|writeback|pgscan_globaldirect|pgscan_globalkswapd|pgscan_cswapd|pgsteal_cswapd|pgsteal_globaldirect|pgsteal_globalkswapd"
    ExcludedOnContainer = "total"
```

| 字段 | 说明 |
| --- | --- |
| `IncludedOnHost` / `ExcludedOnHost` | 宿主机 `/proc/vmstat` 的字段过滤正则，内置默认值均为 `""`。配置文件显式指定上方纳入列表，并排除匹配 `total` 的字段。 |
| `IncludedOnContainer` / `ExcludedOnContainer` | 容器 cgroup `memory.stat` 的字段过滤正则，内置默认值均为 `""`。配置文件显式指定上方纳入列表，并排除匹配 `total` 的字段。 |

#### 9.6 内存事件

```toml
# MemoryEvents/Netstat/MountPointStat
#
# - Included / Excluded: Same as above.
# - MountPointsIncluded: whitelist only (no Excluded), same logic.
#
[MetricCollector.MemoryEvents]
    Included = "watermark_inc|watermark_dec"
    # Excluded = ""
```

| 字段 | 说明 |
| --- | --- |
| `Included` / `Excluded` | 内存事件字段过滤正则，内置默认值均为 `""`。配置文件显式设置 `Included`，纳入匹配 `watermark_inc` 或 `watermark_dec` 的字段。 |

#### 9.7 网络协议统计

```toml
[MetricCollector.Netstat]
    # Excluded = ""
    # Included = ""
```

| 字段 | 说明 |
| --- | --- |
| `Included` / `Excluded` | 网络协议统计字段的过滤正则，内置默认值均为 `""`，即不限制范围；配置文件未显式设置。 |

#### 9.8 挂载点统计

```toml
# MountPointStat
[MetricCollector.MountPointStat]
    MountPointsIncluded = "(^/home$)|(^/$)|(^/boot$)"
```

| 字段 | 说明 |
| --- | --- |
| `MountPointsIncluded` | 挂载点路径过滤正则，内置默认值为 `""`（不限制范围）。配置文件显式设置为上方正则，仅采集 `/`、`/home`、`/boot`。 |

#### 9.9 摩尔线程 GPU

```toml
# Moore Threads (MTT) GPU fine-grained toggles
#
# - EnableHealth
# Enable health metrics: temperature, power, voltage, utilization, memory,
# clocks, fans, pstate, VPU. Default: true
#
# - EnablePCIe
# Enable PCIe link metrics: current/max speed and width, replay counter.
# Default: false
#
# - EnableMTLink
# Enable MtLink interconnect metrics: per-link state and bandwidth.
# Default: false
#
[MetricCollector.Mthreads]
    # EnableHealth = true
    # EnablePCIe = false
    # EnableMTLink = false
```

| 字段 | 说明 |
| --- | --- |
| `EnableHealth` | 健康指标采集开关，默认 `true`。包括温度、功耗、电压、利用率、内存容量、时钟、风扇、性能状态及 VPU 指标。 |
| `EnablePCIe` | PCIe 链路指标采集开关，默认 `false`。包括当前与最大链路速率、宽度及重放计数器。 |
| `EnableMTLink` | MtLink 互连指标采集开关，默认 `false`。包括每链路带宽、链路数及链路状态。 |

**启用条件**：从全局 `BlackList` 移除 `mthreads_gpu`，安装可由系统动态链接器找到的 `libmtml.so.2` 或 `libmtml.so`，然后重启 `huatuo-bamai` 服务。启动时缺少库会禁用采集器；补装库或修改 `LD_LIBRARY_PATH` 后需重启 `huatuo-bamai` 服务。

**配置更新**：三个指标开关在每次采集时读取最新配置，使用 Node API 更新后，下次采集生效。

#### 9.10 Ascend NPU

从全局 `BlackList` 移除 `ascend_npu` 并重启 `huatuo-bamai` 服务后启用采集器。节点需有可用的 Ascend NPU 和 `/usr/local/dcmi/libdcmi.so`；即使关闭 `EnableDCMI`，设备发现仍依赖 DCMI 初始化。

```toml
# Ascend NPU fine-grained toggles
# Remove ascend_npu from BlackList and restart to enable the collector.
# DCMI initialization is required even when EnableDCMI is false.
#
# - EnableDCMI
# Enable DCMI metrics: health, power, temp, voltage, util, freq,
# network health, HBM, and ECC info. Default: true
#
# - EnablePCIe
# Enable PCIe link metrics: capability and status (speed/width).
# Default: false
#
# - EnableHCCN
# Enable HCCN network metrics via hccn_tool subprocesses.
# Default: false
#
[MetricCollector.AscendNPU]
    # EnableDCMI = true
    # EnablePCIe = false
    # EnableHCCN = false
```

| 字段 | 说明 |
| --- | --- |
| `EnableDCMI` | 布尔值，默认 `true`。采集健康状态、功耗、温度、电压、利用率、频率、网络健康、HBM 和 ECC 指标。 |
| `EnablePCIe` | 布尔值，默认 `false`。采集 PCIe 最大及当前链路速率、宽度。 |
| `EnableHCCN` | 布尔值，默认 `false`。通过 `/usr/local/Ascend/driver/tools/hccn_tool` 子进程采集网络链路、流量、计数器和光模块指标，启用前需确保工具可用。 |

以上开关在每次指标采集时读取最新配置；使用 Node API 更新后，下次采集生效。

### 10. Pod 容器信息

在本节选择华佗如何从 kubelet 获取 Pod 元数据，并将其与容器关联。

```toml
[Pod.KubeletSync]
    Mode = "ClientCertificate"
    CredentialFile = "/etc/kubernetes/pki/apiserver-kubelet-client.crt,/etc/kubernetes/pki/apiserver-kubelet-client.key"
```

| 字段 | 说明 |
| --- | --- |
| `Mode` | `ReadOnly` 通过 HTTP 读取 Pod 列表，从节点文件读取 kubelet 配置。 `ClientCertificate` 和 `ServiceAccount` 使用 HTTPS。 `Disabled` 关闭同步，也是内置默认值。随附配置显式选择 `ClientCertificate`。 |
| `KubeletAddress` | kubelet 的 `host:port` 地址。主机可用域名或 IP，IPv6 地址用方括号包裹，端口范围为 `1–65535`。显式地址优先于 `KUBELET_HOST` 和默认值。留空时，`ReadOnly` 使用 `127.0.0.1:10255`，`ClientCertificate` 使用 `127.0.0.1:10250`，`ServiceAccount` 使用 `KUBELET_HOST` 或 `127.0.0.1`，端口为 `10250`。 |
| `CredentialFile` | `ClientCertificate` 模式下指定包含证书和私钥的 PEM，或用逗号分隔证书和私钥路径。此模式跳过服务端证书校验。 `ServiceAccount` 模式下指定 kubelet 服务端 CA，默认使用 Pod 挂载的 `/var/run/secrets/kubernetes.io/serviceaccount/ca.crt`。每次请求都从 `/var/run/secrets/kubernetes.io/serviceaccount/token` 读取 Token。 `ReadOnly` 和 `Disabled` 模式留空。 |

Docker 运行时 API 版本在 `[Pod]` 下通过 `DockerAPIVersion` 配置，默认值为 `1.24`。修改 kubelet 同步配置后需重启采集器。

### 11. 命令行参数

`huatuo-bamai` 支持以下命令行参数：

```bash
huatuo-bamai --region <region> [选项]
```

| 参数 | 说明 | 默认值 |
|------|------|--------|
| `--config` | 配置文件名 | `huatuo-bamai.conf` |
| `--config-dir` | 配置文件目录 | `conf` |
| `--bpf-dir` | BPF 对象文件目录 | `bpf` |
| `--tools-bin-dir` | 追踪工具二进制目录 | `bin` |
| `--region` | 部署区域（必填） | - |
| `--disable-kubelet` | 禁用 kubelet Pod 获取 | `false` |
| `--disable-storage` | 禁用存储后端 | `false` |
| `--enable-cgroup` | 启用自身 cgroup 资源限制（默认关闭） | `false` |
| `--disable-tracing` | 禁用指定追踪模块（可多次指定） | - |
| `--log-level LEVEL` | 覆盖 Log.Level，可选 trace、debug、info、warn 或 error | 未设置 |
| `--log-file PATH` | 覆盖 Log.File | 未设置 |
| `--log-size MiB` | 覆盖 Log.RotationSizeMiB | 未设置 |
| `--dry-run` | 仅加载测试，启动后优雅退出 | `false` |
| `--procfs-prefix` | procfs 挂载点前缀 | - |

### 12. 覆盖规则

配置文件中的显式赋值覆盖内置默认值，注释不参与加载。命令行参数按各自语义生效，不统一覆盖配置文件。

- **日志级别**：`--log-level debug` 强制使用 `Debug`；否则读取 `Log.Level`，未配置时使用 `Info`。
- **追踪黑名单**：`--disable-tracing` 与配置文件 `BlackList` 合并。
- **独立开关**：`--disable-kubelet` 和 `--disable-storage` 分别关闭 Pod 同步和存储后端，没有同名 TOML 字段；启用这些开关仍需通过配置文件校验。

### 13. 配置建议

- **资源控制**：Kubernetes 使用 Pod 资源限制，systemd 使用服务资源限制。直接运行且没有外部管理器时，可使用 `--enable-cgroup` 和 `[Runtime]`。
- **存储选择**：小规模部署可优先使用 LocalFile 进行本地排查；大规模集群推荐配置 Elasticsearch 实现集中存储与查询。
- **自动追踪调优**：根据业务负载特征调整阈值，过低阈值会导致频繁触发，过高则可能遗漏问题。建议在测试环境逐步验证。
- **安全性**：ES 配置中请使用强密码，并考虑启用 HTTPS；避免在配置文件中硬编码敏感信息。
- **兼容性**：启用功能前，核对所需的内核能力、硬件和运行时依赖。
