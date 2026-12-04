---
title: MCP 查询接口
type: docs
description: 通过 MCP 查询已有指标、事件、追踪和 Profile
author: HUATUO Team
date: 2026-11-25
weight: 8
---

MCP 在 `huatuo-apiserver` 的 `/v1/mcp` 提供只读查询，采用 Streamable HTTP。先配置 [MCP 存储来源](/docs/configuration/huatuo-apiserver-configuration_zh.md)，再以现有 Bearer Token 连接。该接口用于查询已有数据，不启动采集或执行宿主机命令。

### 工具

`tools/list` 只返回已配置来源支持的工具。

| 工具 | 来源及当前能力 |
| --- | --- |
| `search_objects` | Prometheus 或 ES；按 region 和 hostname 发现已有观测的节点。`at` 与 `window` 二选一；ES 来源支持窗口查询。引用表示 region 内的观测主机，不承诺机器重启身份或 Kubernetes Node UID。 |
| `search_observations` | 返回指标、事件、AutoTracing、Profile 目录及固定查询标签 `labels`；`ids` 可选择目录项。不执行数据查询或枚举标签值，目录声明不证明采集覆盖。 |
| `query_metrics` | Prometheus；`time_series / summary / changes / comparison` 四种模式。名称为原生精确指标名；空名称列表表示所选 region、标签和窗口内的全量指标，仍受预算约束。标签仅支持 `eq` 单值精确匹配。 |
| `query_events` | ES；默认查询 `event` 类型。通过 `tracer_names` 精确选择追踪器；省略时查询所有名称。 |
| `query_traces` | ES；默认 `autotracing`，读取已有 Huatuo 自动追踪记录。 |
| `query_profiles` | ES；通过 `selector.object / window / profile_type_id / filters` 查询摘要和函数热点。`top_n` 默认 10、最大 1000；`sort_by=self / total`，默认 `total`。 |
| `compare_profiles` | ES；两个显式 Profile 范围，`match_by=stack`，`normalization=none / total`，`method=absolute / relative / both`。使用完整输入比较后返回前 `top_n` 项（默认 10、最大 1000）。 |

`search_objects.fields` 当前只支持 `region / hostname`，其他字段返回 `unsupported` 工具错误。

事件和 AutoTracing 支持读取所有已存储的非 `null` JSON 载荷。`search_observations` 声明现有追踪器及其类型，不表示实际采集覆盖；目录之外的历史名称也可通过 `tracer_names` 查询。载荷字段及类型由生产者定义，查询保留扩展字段和整数精度；缺失或为 `null` 的载荷返回错误。`search_relations`、Pod 身份、生命周期和状态历史、分布式请求 Trace、原始 Profile 产物精确引用及容器 Profile 选择尚不支持。

`query_events/query_traces` 返回 `documents[]`，每条保留原始主机、容器元数据、追踪器标识及上传、开始、事件观测和内核观测时间（存在时），并提供统一观测时间 `timestamp`。`ref.region / ref.id` 标识原始记录。MCP 元信息不包含 `sources`、记录级或目录项级 `completeness`；查询问题统一通过 `meta.issues` 表达。这些名称不限制 `tracer_data` 中由生产者定义的业务字段。独立指标时序和统计通过 `query_metrics` 查询。

`query_traces` 每次 CPU 自动追踪触发返回一条记录。对于工具为 `perf` 或 `profiler` 的 `cpuidle` 和 `cpusys` 记录，响应始终保留触发指标并省略 `tracer_data.flamedata`。配置了 `Profiling.DashboardBaseURL` 且能够构造链接时，响应包含 `view_url`。链接构造报错记录在 `meta.issues` 中。缺少工具名或工具名未知的历史记录保留原始载荷。

两种链接共用 Grafana 基址。仅配置主机时自动补上 `/d`，也可指定 `/grafana/d` 等面板前缀。`perf` 面板的数据源须能读取触发记录所在的 Elasticsearch 索引，`profiler` 面板的数据源须能读取关联的 Profile 窗口。

所有查询的标签条件统一使用 `filters`，例如：

```json
{"filters":[{"name":"hostname","operator":"eq","values":[{"kind":"string","string":"node-a"}]}]}
```

使用目录项 `labels` 中声明的名称，操作符必须显式填写 `eq`；`values` 必须恰好包含一个非空字符串（`kind=string`，仅设置 `string` 字段）。字符串按原值匹配，不去除空白、不转换大小写，正则形状的字符串也按字面量匹配。多个条件取 AND；省略 `filters` 表示不增加用户条件。其他操作符、空值、多值和非字符串值均被拒绝。指标基线和 Profile 比较两侧使用相同约束。Profile 文档标签拒绝保留值 `*`、`all`、`All`；只有匹配样本参与计算。对象、region 与标签条件必须一致。

`query_profiles` 返回 `profile.summary`、`profile.hotspots` 和可选的 `profile.view_url`。摘要包含类型、能够确定的采集模式、生效条件、样本数、单位、总权重。热点按函数、模块和源文件归并不同代码行；自身权重是叶节点权重，总权重在每条栈内去重，占比使用截取前的完整总权重。按请求选择 Top N 属于正常结果，不产生完整性问题。

`view_url` 使用 `Profiling.DashboardBaseURL` 生成，指向同一选择条件的分析页面；未配置、无匹配样本或页面无法表达全部条件时省略。当前 Grafana 页面使用上传时间和包含结束时刻的范围，无法准确表示 MCP 的半开观测窗口，因此暂不返回该链接。MCP 不返回完整调用栈、调用图或火焰图；原有 Pyroscope 接口继续可用。

`query_metrics` 的模式决定返回内容：

| `mode` | 功能 |
| --- | --- |
| `time_series` | 返回所选指标的时序。 |
| `summary` | 返回所选指标的窗口统计摘要。 |
| `changes` | 返回窗口内变化指标的时序和变化描述。Counter 累加和重置均保留，不支持 Histogram 变化分析。变化描述不表示异常判定。 |
| `comparison` | 与 `baselines` 指定的窗口逐一比较，返回统计、差值、变化率和可比性。必须提供基线；其他模式不接受基线。 |

### 调用示例

在开发环境运行七个查询工具并查看请求与响应，见 [MCP 请求与响应示例](/docs/development/mcp-examples_zh.md)。

以下请求读取一个 region 中指定指标的统计。将地址、Token、region、指标名和窗口替换为部署中的真实值。客户端通常先协商 MCP 协议，再通过 `tools/list` 发现工具。

```bash
curl -sS --max-time 40 http://localhost:12740/v1/mcp \
  -H 'Authorization: Bearer <token>' \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'MCP-Protocol-Version: 2025-11-25' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{
    "name":"query_metrics","arguments":{
      "regions":["cn-example"],"names":["<metric_name>"],
      "window":{"start":"2026-11-25T00:00:00Z","end":"2026-11-25T01:00:00Z"},
      "mode":"summary"
    }
  }}'
```

对象查询返回的 `objects[].object.ref` 可直接用于后续事件、追踪、目录或 Profile 查询。窗口使用绝对时间和 `[start,end)`。`query_events` 按事件观测时间筛选，`query_traces` 的 AutoTracing 按采集开始时间筛选，Profile 范围也按采集开始时间筛选；上传时间不替代观测时间。

### 结果解释与限制

成功查询的数据仅在 `result.structuredContent`，`result.content` 为 `[]`。客户端须支持结构化结果。`meta` 只返回 `status`、`queried_at` 和可选的 `issues`：

- `status=ok`：正常结果、成功空读、正常分页或按请求返回 Top N；只有 `limitation` 时仍为 `ok`。
- `status=partial`：至少有一个 `impact=incomplete` 的问题，已取得的数据继续返回；不表示被查询对象异常。
- 无问题时省略 `issues`。没有问题不能据此推断历史采集覆盖完整。

每个问题的 `path` 是相对于 `structuredContent` 的 JSON Pointer。优先指向具体结果或集合；缺失结果不能按下标定位时，按需提供 `metric_id / series_id / function`。`request_path` 是相对于原始工具参数的 JSON Pointer，例如 `/baselines/0/windows/1`，用于区分失败的基线窗口。问题不重复对象、region、标签或时间窗口；相同问题去重。`retryable=true` 表示该问题适合重试，false 时省略。后端原始错误只保留在服务内部。

`reason` 和 `impact` 为固定枚举，映射由服务统一定义，调用点不能自行组合：

| `reason` | `impact` | 含义 |
| --- | --- | --- |
| `execution_timed_out` | `incomplete` | 子查询执行超时 |
| `execution_failed` | `incomplete` | 子查询失败，且没有更具体的原因码 |
| `budget_exceeded` | `incomplete` | 内部查询次数、数据点或结果预算耗尽 |
| `shard_failed` | `incomplete` | 部分存储分片查询失败 |
| `result_window_exceeded` | `incomplete` | 存储查询结果窗口超限 |
| `sample_count_insufficient` | `incomplete` | 有效样本数量不足以完成计算 |
| `statistics_invalid` | `incomplete` | 必要统计缺失、非有限或相互矛盾；后端注释提示结果可能缺失或改变 |
| `sample_type_unsupported` | `incomplete` | 查询无法处理返回的样本类型 |
| `sample_loss_detected` | `incomplete` | 采集器明确报告样本丢失 |
| `sample_timestamp_unavailable` | `limitation` | 无法可靠确定求值结果对应的原始样本时间 |
| `definition_unavailable` | `limitation` | 定义元数据不可用或存在歧义 |
| `stack_frame_unresolved` | `limitation` | 部分调用栈帧无法解析为符号 |

例如，无法提供原始样本时间不改变返回的求值数据：

```json
{"status":"ok","queried_at":"2026-11-28T00:00:00Z","issues":[{"path":"/series","reason":"sample_timestamp_unavailable","impact":"limitation"}]}
```

时序点的 `time` 是求值时间，可能重复使用旧样本。`sample_time` 未知时，通过 `sample_timestamp_unavailable` 表达限制；这些点可用于趋势展示，不能据此断言与事件的先后。变化区间为近似范围。

指标定义不可用时，以 `definition_unavailable` 标明，类型保留未知。指标比较按 region、指标名及两侧请求指定标签名称的实际值配对；多候选、缺样、定义未知、单位不兼容和零基线等业务原因保留在比较项内，不提升到 `meta.issues`。Profile 比较要求双方有完整样本和可识别的调用栈帧；`total` 将各侧权重归一化为总量占比。

集合分页将响应中的 `next_cursor` 传入相同工具和查询的 `page.cursor`。游标有效期为 15 分钟，服务重启后失效；查询期间数据更新可能影响后续页。查询中断时可返回部分结果，但不提供继续游标。收到 `result_window_exceeded` 时，缩小窗口或增加筛选条件后再查。

参数不符合工具输入 Schema 时，错误文本可能为普通文本。整次查询失败时不返回成功数据。工具执行错误通过 `result.isError=true` 和 `result.content[0].text` 中的 JSON 错误 `reason / retryable / message` 表达，不返回 `structuredContent`。HTTP 请求超过速率限制时返回 429，可稍后重试；输出超限应缩小范围，支持分页的工具也可减小 `page.limit`。

整次指标查询因序列数、数据点或计算预算超限而失败时，使用 `evaluation_limit_exceeded`；多个指标或窗口合并后超限也使用该原因码。缩小查询范围或增加筛选条件后再查。
