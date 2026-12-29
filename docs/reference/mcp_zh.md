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
| `query_profiles` | ES。通过 `selector.object / window / profile_type_id / filters` 查询样本统计和函数热点。`top_n` 默认 10、最大 1000。`sort_by` 支持 `self` 和 `total`，默认 `total`。 |
| `compare_profiles` | ES；两个显式 Profile 范围，`match_by=stack`，`normalization=none / total`，`method=absolute / relative / both`。使用完整输入比较后返回前 `top_n` 项（默认 10、最大 1000）。 |

`search_objects.fields` 当前只支持 `region / hostname`，其他字段返回 `unsupported` 工具错误。

事件、自动追踪和按需追踪均支持读取所有已存储的非 `null` JSON 载荷。`search_observations` 声明现有追踪器及其类型，不表示实际采集覆盖；目录之外的历史名称也可通过 `tracer_names` 查询。载荷字段及类型由生产者定义，查询保留扩展字段和整数精度；缺失或为 `null` 的载荷返回错误。`search_relations`、Pod 身份、生命周期和状态历史、分布式请求 Trace、原始 Profile 产物精确引用及容器 Profile 选择尚不支持。

`query_events/query_traces` 返回 `documents[]`，每条保留原始主机、容器元数据、追踪器标识和已存储的时间字段 `uploaded_timestamp`、`started_timestamp`、`observed_timestamp`、`kernel_observed_timestamp`。两个工具都可通过 `"tracer_types": ["tracing"]` 查询按需追踪。在所选节点和时间窗口内，用 `tracer_task_ids` 按采集任务的 `tracer_task_id` 筛选，用 `tracer_ids` 按单条记录的 `tracer_id` 筛选。查询问题通过 `query_status.issues` 表达。`tracer_data` 的业务字段由生产者定义。独立指标时序和统计通过 `query_metrics` 查询。

`query_traces` 默认返回已存储的自动追踪记录。对于工具为 `perf` 或 `profiler` 的 `cpuidle` 和 `cpusys` 记录，响应始终保留触发指标并省略 `tracer_data.flamedata`。配置了 `Grafana.DashboardBaseURL` 且能够构造链接时，响应包含 `flamegraph_view_url`。已发布的 Dload 快照也会提供这个链接。链接使用记录的 `started_timestamp` 和 `uploaded_timestamp` 确定看板时间范围。链接构造报错记录在 `query_status.issues` 中。CPU 缺少工具名或工具名未知的历史记录保留原始载荷。

两种链接共用 Grafana 基址。仅配置主机时自动补上 `/d`，也可指定 `/grafana/d` 等面板前缀。`perf` 面板的数据源须能读取触发记录所在的 Elasticsearch 索引，`profiler` 面板的数据源须能读取关联的 Profile 窗口。

所有查询的标签条件统一使用 `filters`，例如：

```json
{"filters":[{"name":"hostname","operator":"eq","values":[{"kind":"string","string":"node-a"}]}]}
```

使用目录项 `labels` 中声明的名称，操作符必须显式填写 `eq`；`values` 必须恰好包含一个非空字符串（`kind=string`，仅设置 `string` 字段）。字符串按原值匹配，不去除空白、不转换大小写，正则形状的字符串也按字面量匹配。多个条件取 AND；省略 `filters` 表示不增加用户条件。其他操作符、空值、多值和非字符串值均被拒绝。指标基线和 Profile 比较两侧使用相同约束。Profile 文档标签拒绝保留值 `*`、`all`、`All`；只有匹配样本参与计算。对象、region 与标签条件必须一致。

`query_profiles` 在 `profile` 下直接返回 `sample_type`、`sample_unit`、`sample_count`、`total_sample_weight`、`hotspots` 和 `objects`。可以确定采集模式时返回 `sample_mode`。`total_sample_weight` 是所有匹配样本的权重之和，也是热点占比的分母。样本总权重和热点权重均使用 `sample_unit`。热点按函数、模块和源文件归并不同代码行。自身权重是叶节点权重，每个热点的 `total_weight` 对同一条栈只计一次。按请求选择 Top N 属于正常结果，不产生完整性问题。

`flamegraph_view_url` 使用 `Grafana.DashboardBaseURL` 生成，指向同一选择条件的火焰图页面；未配置、无匹配样本或页面无法表达全部条件时省略。当前 Grafana 页面使用上传时间和包含结束时刻的范围，无法准确表示 MCP 的半开观测窗口，因此暂不返回该链接。MCP 不返回完整调用栈、调用图或火焰图；原有 Pyroscope 接口继续可用。

`query_metrics` 的结果按 `series[]` 组织。所有模式都返回主查询 `window`、`definitions`、`series` 和 `query_status`。`time_series` 和 `changes` 还返回实际生效的 `step_seconds`。

| `mode` | `series[]` 中的数据 |
| --- | --- |
| `time_series` | `points[]`，按步长求值。 |
| `summary` | `statistics[]`，窗口内的原始样本统计。 |
| `changes` | `points[]`、`statistics[]`、`statistic_changes[]`。每条变化时序返回一条变化检测记录，包含幅度、模式、区间和判定策略。Counter 累加和重置均保留。Histogram 变化分析不受支持。 |
| `comparison` | `statistics[]`、`comparisons[]`。每条比较包含一个基线窗口及该窗口的 `statistic_changes[]`。该模式需要请求提供 `baselines`。 |

`series[].name` 关联 `definitions[].name`，定义提供 `name`、`help`、`type` 和 `unit`。`series[].id` 将指标名和完整标签编码成 JSON，经 SHA-256 取前 16 字节，再用无填充 Base64URL 编码为 22 个字符。哈希输入键为 `metric_id` 和 `labels`，标签按名称排序。同一时序跨模式、窗口和步长使用同一个 ID。

`points[].time` 是求值时间。`statistics[]` 对 `[start, end)` 内的原始样本计算 `min`、`max`、`count`、`avg` 和 `stddev`。`count` 是原始样本数，可能与绘图点数不同。无法计算的统计项携带 `missing_reason`。

`comparisons[]` 通过 `baseline_id` 和从 0 开始的 `baseline_window_index` 定位请求中的窗口，并返回 `baseline_window`。唯一匹配时，`baseline_series_id` 引用响应中的时序，仅作为基线被引用的时序只包含 `id`、`name` 和 `labels`。每个 `statistic_changes[]` 条目按 `function` 提供 `primary_value`、`baseline_value`、`value_change` 和 `value_change_ratio`。差值为主窗口值减基线值，比例为差值除以基线值。

确认指标定义且两侧数值有效时，基线为 0 会保留差值、标记 `missing_reason` 为 `zero_baseline` 并省略比例。指标定义不可用时，保留两侧数值并标记 `comparison_incompatible`。主时序无法唯一匹配时，`query_status.issues[]` 通过 `request_path` 标明对应的基线窗口。

配置 `Grafana.DashboardBaseURL` 和 Infinity 数据源后，`metrics_view_url` 打开 **MCP** 仪表板并预选对应的 **Mode**。链接保存原始请求，超过 8,000 字节或响应预算时省略。**Region** 继承链接的查询范围。**Node** 按节点名筛选，**Scope** 可选 **All**、**Host** 或 **Container**。选择 **Container** 后，可按 **Container hostname** 缩小范围。同名容器主机名按 namespace 区分。右上角控制主窗口，**Step (seconds)** 显示绘图的步长，可以输入整数覆盖。**Aggregation** 使用原始样本统计绘制参考线，**Trends & Fluctuations** 标注检测到的区间。**Period-over-Period** 自动使用当前主窗口之前的等长窗口作为基线，按各自起点对齐曲线。横轴显示主窗口时间，悬停显示两侧数值和差值。Counter 默认显示累计值。**Time Series** 和 **Period-over-Period** 在选中至少一个可计算速率的 Counter 且已配置抓取间隔时提供 **Rate · per second**，Gauge 保留原值。Histogram 样本显示为缺口。Grafana 数据源需要 `POST /v1/grafana/metrics` 权限。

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

对象查询返回的 `objects[].object.ref` 可直接用于后续事件、追踪、目录或 Profile 查询。窗口使用绝对时间和 `[start,end)`。事件和按需 tracing 样本按 `observed_timestamp` 筛选，AutoTracing 记录按 `started_timestamp` 筛选。`query_profiles` 使用请求的 `selector.window` 按每个 Profile 窗口的 `observed_timestamp` 筛选。

### 结果解释与限制

成功查询的数据仅在 `result.structuredContent`，`result.content` 为 `[]`。客户端须支持结构化结果。`query_status` 包含返回数据的状态 `status`、服务端生成状态的时间 `queried_at` 和可选的查询问题 `issues`。

- `status=ok`：正常结果、成功空读、正常分页或按请求返回 Top N；只有 `limitation` 时仍为 `ok`。
- `status=partial`：至少有一个 `impact=incomplete` 的问题，已取得的数据继续返回；不表示被查询对象异常。
- 无问题时省略 `issues`。没有问题不能据此推断历史采集覆盖完整。

每个问题的 `path` 是相对于 `structuredContent` 的 JSON Pointer。有具体结果时，优先指向结果。指标级问题可带 `name`，时序级问题可用 `series_id` 关联返回的时序或变化项。两者都未返回时，问题通过 `name` 和完整 `labels` 标识具体时序。`function` 可标明受影响的统计函数。`request_path` 是相对于原始工具参数的 JSON Pointer，例如 `/baselines/0/windows/1`，用于区分失败的基线窗口。相同问题去重。`retryable=true` 表示该问题适合重试，false 时省略。后端原始错误只保留在服务内部。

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

Grafana 的 **Trends & Fluctuations** 会在首尾分段完全缺样且无法定位变化时，按实际采样覆盖范围重试检测。色带仍显示在主窗口中，注释标明检测范围受限。

指标定义不可用时，以 `definition_unavailable` 标明，类型保留未知。指标比较按 region、指标名、统计函数及两侧请求指定标签名称的实际值配对。多候选、缺样、定义未知或零基线等原因记录在对应的比较项中。Profile 比较要求双方有完整样本和可识别的调用栈帧；`total` 将各侧权重归一化为总量占比。

集合分页将响应中的 `next_cursor` 传入相同工具和查询的 `page.cursor`。游标有效期为 15 分钟，服务重启后失效；查询期间数据更新可能影响后续页。查询中断时可返回部分结果，但不提供继续游标。收到 `result_window_exceeded` 时，缩小窗口或增加筛选条件后再查。

参数不符合工具输入 Schema 时，错误文本可能为普通文本。整次查询失败时不返回成功数据。工具执行错误通过 `result.isError=true` 和 `result.content[0].text` 中的 JSON 错误 `reason / retryable / message` 表达，不返回 `structuredContent`。HTTP 请求超过速率限制时返回 429，可稍后重试；输出超限应缩小范围，支持分页的工具也可减小 `page.limit`。

整次指标查询因序列数、数据点或计算预算超限而失败时，使用 `evaluation_limit_exceeded`；多个指标或窗口合并后超限也使用该原因码。缩小查询范围或增加筛选条件后再查。
