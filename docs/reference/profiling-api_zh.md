---
title: Profiling API
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 5
---

本文列出性能剖析任务的请求、响应和状态约定。首次采集见[性能剖析实践](/docs/best-practice/continuous-profiling_zh.md#快速开始)。

huatuo-apiserver 通过 `/v1/profiling` 创建、监督和停止 Profiling Job。每次 HTTP
创建请求都是一次独立执行。Job 持久化在 huatuo-apiserver，Node 只维护内存中的
Operation 和采集工具进程。

Job 控制不依赖 Elasticsearch；查询原始结果和生成 Dashboard 链接时才要求配置
Elasticsearch。Node 和 Apiserver 对每类结果都需配置相同的索引名。

## 请求约定

huatuo-apiserver 默认监听 `:12740`。以下示例使用环境变量统一设置服务地址和 Bearer token：

```bash
API_BASE="http://127.0.0.1:12740"
API_TOKEN="REPLACE_WITH_RANDOM_HEX"
```

每个请求必须在 `Authorization` 请求头中传入配置的 Bearer token：

```text
Authorization: Bearer REPLACE_WITH_RANDOM_HEX
```

非管理员用户需要配置 `/v1/profiling` 和 `/v1/profiling/**` 权限。权限可带
HTTP 方法前缀，例如 `GET /v1/profiling/**`。JSON 成功响应仅包含 `data`：

```json
{
  "data": {}
}
```

错误响应包含稳定错误码和可读消息：

```json
{
  "error": {
    "code": "result_unavailable",
    "message": "Job state does not provide a complete Profiling result"
  }
}
```

客户端应根据 `error.code` 分支处理，不应解析 `error.message`。

## 查询能力

创建任务前，建议先查询服务端支持的剖析类型、语言、CPU 模式、内存模式和运行参数：

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/capabilities"
```

`data.items` 是随版本发布的静态能力表，每项包含：

| 字段 | 说明 |
| --- | --- |
| `type` | 剖析类型：`cpu`、`memory` 或 `irq` |
| `language` | CPU、Memory 的目标语言；IRQ 不返回此字段 |
| `modes` | 此类型与语言组合允许的 `mode` |
| `supports_binary_match` | 是否允许 `binary_match_path` |
| `supported_scopes` | 允许的 `scope` |

当前 `c`、`c++` 和 `go` CPU 剖析支持 `oncpu`、`offcpu`，`java` 和
`python` 仅支持 `oncpu`。内存剖析支持以下组合：

| 语言 | `mode` | 说明 |
| --- | --- | --- |
| `c`、`c++`、`go` | `virtual_alloc` | 虚拟地址空间分配 |
| `c`、`c++`、`go` | `physical_alloc` | 物理页分配 |
| `c`、`c++`、`go` | `physical_usage` | 本次采样跟踪的物理页存活字节数 |
| `java` | `object_alloc` | JVM 对象分配 |
| `java` | `object_usage` | JVM 存活对象 |

## 创建任务

`POST /v1/profiling` 的 JSON 参数如下：

| 参数 | 是否必需 | 说明 |
| --- | --- | --- |
| `type` | 是 | 剖析类型：`cpu`、`memory` 或 `irq` |
| `language` | CPU、Memory 必需 | 目标进程语言；IRQ 不得传入 |
| `mode` | 是 | 能力表为对应类型和语言声明的模式 |
| `duration_seconds` | 是 | 采集时长，单位为秒 |
| `hostname` | 是 | 运行目标进程的节点主机名，用于任务调度 |
| `scope` | 是 | 能力表允许的 `host` 或 `container` |
| `container_id` | container 范围必需 | 目标容器 ID |
| `result_kind` | 否 | `summary`（默认，窗口汇总）或 `recording`（仅原生 OnCPU 支持，逐次录制） |
| `binary_match_path` | 否 | 能力表允许时使用的可执行文件路径匹配条件 |
| `host_cpu_list` | 否 | 目标宿主机的逻辑 CPU 列表，如 `"1,3-10"`；省略或空字符串表示全部 CPU |

`host_cpu_list` 使用目标宿主机的逻辑 CPU 编号，同时适用于 `host` 和 `container` scope。容器条件与 CPU 条件取交集，不改变容器 cpuset 或进程亲和性。支持单个编号、逗号列表及包含两端的范围；去重、排序并合并相邻编号后保存。允许首尾空白，不允许内部空白、负数、倒序范围或空片段。输入最多 65536 字节，各片段展开后的条目累计最多 65536 个（去重前），编号为 0～2147483647；目标节点启动时检查指定 CPU 是否在线。

原生 CPU 的 oncpu/offcpu 支持多个 CPU；offcpu 按线程切出 CPU 归属。IRQ 当前仅支持单 CPU，等价单元素写法 `"1,1"`、`"1-1"` 也允许。Java、Python 和 memory 暂不支持指定 CPU。合法集合不因后端限制而在创建时拒绝；底层不支持时任务进入失败终态，通过 `terminal.message` 返回具体原因。

即使请求内容相同，每次请求也会创建一个新 Job。超过每节点或进程级活动 Job
配额时返回 HTTP 429。

创建宿主机 Go CPU 剖析任务：

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "type": "cpu",
    "language": "go",
    "mode": "oncpu",
    "scope": "host",
    "duration_seconds": 60,
    "hostname": "node-01"
  }' \
  "${API_BASE}/v1/profiling"
```

创建容器内 Java 存活对象剖析任务：

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "type": "memory",
    "language": "java",
    "mode": "object_usage",
    "scope": "container",
    "duration_seconds": 60,
    "container_id": "9f4c2f1a8b7d",
    "hostname": "node-01"
  }' \
  "${API_BASE}/v1/profiling"
```

创建宿主机 softirq 剖析任务：

```bash
curl -sS -i \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"hostname":"node-01","duration_seconds":10,"scope":"host","type":"irq","mode":"softirq"}' \
  "${API_BASE}/v1/profiling"
```

IRQ 仅支持 `scope=host`、`mode=softirq`，不传 `language`、`container_id`
或 `binary_match_path`。默认采集全部 CPU，可用 `host_cpu_list` 指定单个 CPU；source、victim 各限 500 样本/CPU/秒，
不提供限速参数。结果在结束后一次发布，profile type 为
`irqtracing:irq:count:irq:count`，单位为次数；不采集硬中断调用栈。

创建成功返回 `201 Created`，`Location` 响应头指向新任务，响应体包含后续查询所需的任务 ID：

```json
{
  "data": {
    "request_id": "<profile-job-id>",
    "hostname": "node-01",
    "duration_seconds": 60,
    "scope": "host",
    "type": "cpu",
    "language": "go",
    "mode": "oncpu",
    "status": "pending",
    "created_at": "2026-08-24T10:00:00Z",
    "updated_at": "2026-08-24T10:00:00Z"
  }
}
```

```bash
JOB_ID="<profile-job-id>"
```

## 查询任务

**任务列表**

`GET /v1/profiling` 支持以下查询参数：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `limit` | `100` | 每页数量，取值范围为 1 到 1000 |
| `offset` | `0` | 起始偏移量，必须大于或等于 0 |

查询最新的 20 个 Profiling Job：

```bash
curl -sS -G \
  -H "Authorization: Bearer ${API_TOKEN}" \
  --data-urlencode "limit=20" \
  --data-urlencode "offset=0" \
  "${API_BASE}/v1/profiling"
```

服务端固定只返回 Profiling Job，并按 `created_at` 倒序排列。`data.items`
是任务数组，`data.limit` 和 `data.offset` 是实际使用的分页参数；
`data.has_more` 表示是否还有下一页。非管理员只能查看自己创建的任务。

**任务详情**

`GET /v1/profiling/:request_id` 返回单个任务：

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}"
```

任务信息位于 `data` 字段：

| 字段 | 说明 |
| --- | --- |
| `request_id` | 后续所有请求使用的 Profiling Job ID |
| `container_id` | 目标容器 ID；宿主机任务不返回该字段 |
| `hostname` | 目标节点主机名 |
| `duration_seconds` | 请求的剖析时长，单位为秒 |
| `scope` | `host` 或 `container` |
| `type` | `cpu`、`memory` 或 `irq` |
| `language` | 目标进程语言；IRQ 不返回此字段 |
| `mode` | 从能力表中选择的剖析模式 |
| `binary_match_path` | 可执行文件匹配路径；未使用时不返回该字段 |
| `host_cpu_list` | 规范化后的 CPU 选择条件；未限制时不返回该字段 |
| `status` | 当前任务状态 |
| `terminal` | 终态详情 `{outcome, reason, message}`；非终态不返回 |
| `created_at` | 任务创建时间 |
| `updated_at` | Job 状态最后更新时间 |
| `started_at` | 实际开始执行时间；尚未观察到运行时不返回 |
| `ended_at` | 进入终态的时间；运行期间不返回 |
| `result_kind` | 请求交付的结果，旧任务返回 `summary`。是否已发布需另行核对 |
| `result_url` | 完整结果可用时，由单任务详情接口返回的 Dashboard 链接 |

任务状态如下：

| 状态 | 说明 |
| --- | --- |
| `pending` | 任务已创建，正在等待 Agent 执行 |
| `running` | Agent 正在采集剖析数据 |
| `stopping` | 停止意图已持久化，正在异步执行停止操作 |
| `terminal` | 任务已结束，具体结果见 `terminal.outcome` |

`terminal.outcome` 可取 `completed`、`failed`、`stopped` 或
`unknown`。`failed` 时通过 `terminal.reason` 和 `terminal.message` 定位原因；
`stopped` 表示主动停止，结果可能不完整；`unknown` 表示 Apiserver 无法确认
Operation 最终状态，但持久发布的结果仍可能可用。

`operation_lost` 和 `execution_timed_out` 是 `terminal.reason` 的原因码，不是 Job
状态。其他失败原因包括等待启动或停止超时、Node 不可用、执行容量超过上限、
启动或执行失败、表示 Apiserver 构造的 Node 请求无效的
`invalid_node_request`，以及协议错误。

## 获取结果

`GET /v1/profiling/:request_id/raw` 仅在汇总任务的持久发布标记仍存在时返回
`terminal.outcome` 为 `completed` 或 `unknown` 的 Job 原始剖析窗口。发布标记
不存在或已经过期时返回 `result_not_found`。活动状态返回 `result_not_ready`；
`failed` 和 `stopped` 返回
`result_unavailable`。

数据量可能较大，可以直接保存到文件：

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -o profile-raw.json \
  "${API_BASE}/v1/profiling/${JOB_ID}/raw?limit=100&offset=0"
```

剖析窗口位于响应体的 `data.items` 字段；`data.limit`、`data.offset`
和 `data.has_more` 描述分页。每条记录包含 `uploaded_timestamp`、`started_timestamp`、
`profile_type` 和兼容 pprof 的 `profile` 数据。

内存 profile 使用 `memory:<mode>:bytes:space:bytes`。其中 `<mode>` 为
`virtual_alloc`、`physical_alloc`、`physical_usage`、`object_alloc` 或 `object_usage`，
同时也是 pprof 样本名。
可选 `dropped_samples` 按原因记录丢样数，零值可省略。`collection` 非零表示
限速或采集容量不足导致结果不完整。Grafana 汇总趋势图的右轴显示该计数，样本标签不改变窗口数和丢样数。
已持久发布但内容为空的结果仍返回成功，`items` 为空数组。显式 `limit=0` 返回参数
错误；只有未传 limit 才使用默认值。`limit` 默认值为 20，
最大值为 100。编码后的 Profile 数据超过 64 MiB 时返回
`413 result_too_large`，调用方应减小 `limit` 后重试。

火焰图每次请求最多查询 100000 个窗口、1000000 个样本和
10000000 个标签，按样本过滤前计数。超限需缩小时间范围或增加文档过滤条件；查询或
合并失败不返回部分结果。原始 Profile 的分页上限不限制火焰图聚合数量。

### 从平台发起原生 OnCPU 录制

先按 `docs/configuration/fine-grained-recordings.json` 创建独立索引，在 Agent 的
`[Storage.Elasticsearch]` 与 apiserver 的 `[Elasticsearch]` 配置相同的
`FineGrainedRecordingIndex`。先更新 profiler、Agent 和读取服务，再显式请求明细。
支持 `c`、`c++`、`go` 的 `cpu` / `oncpu` 组合。其他组合请求明细会被拒绝。
省略字段或传 `"summary"` 时，Node 请求与 profiler 命令均不带新选项。

```http
POST /v1/profiling
Authorization: Bearer <owner-token>
Content-Type: application/json

{"hostname":"node-1","scope":"host","duration_seconds":10,"type":"cpu","language":"c","mode":"oncpu","result_kind":"recording"}
```

apiserver 未启用录制读取时，创建录制任务直接返回 503。此检查不探测 Agent 或其 ES 写权限。
用返回的 `data.request_id` 查任务。Agent 只发布录制，apiserver 按需从同一份录制生成整段和选区火焰图。
交付明确失败时任务失败，不回退到汇总。超过 64 MiB 或 100 万条命中时，采集端在发布前拒绝交付。

### 读取录制

`GET /v1/profiling/:request_id/results/recording` 以 `application/octet-stream` 返回原生 Perfetto 字节。
调用方须有 GET 权限并拥有持久化的录制任务，管理员也可读取。
录制发布后，即使任务仍在运行、已经停止、失败或结果未知，校验通过后仍可读取。
例如，Agent 已发布但应答丢失时，采集进程会报告失败。

- 缺少发布记录时，活动任务返回 409，终态任务返回 404。汇总任务和已清理的 Job 返回 404。录制任务访问 `/raw` 返回 404。
- 读取明细时校验分块、长度、SHA-256、编码和内嵌任务 ID。
  校验失败、存储不可用或读取超时返回 503，响应不包含部分明细。
- 明细上限为 64 MiB 和 100 万次命中，超过任一上限返回 413。
  每个服务实例同时最多加载并校验两份明细。原文下载在名额已满时立即返回 503，读取和解码共用 30 秒超时。

### 按实际命中时间查询火焰图

`GET /v1/profiling/:request_id/results/recording/flamegraph` 使用上述任务权限和
明细读取上限。成功时返回 `application/proto` 编码的 Pyroscope
`querier.v1.SelectMergeStacktracesResponse`。此入口只查该任务已发布的明细，
不查询汇总，也不会改变管理员火焰图接口。调用方无需先下载录制文件。

| 参数 | 约定 |
| --- | --- |
| `time_basis` | 必填。`elapsed_ns` 表示从本次采集起点经过的单调时间，单位为纳秒。`unix_ms` 表示 Unix 时间，单位为毫秒 |
| `start`、`end` | 必填。使用上面选择的同一种单位，要求 `0 <= start < end`。包含起点，不含终点 |
| `max_nodes` | 可选。沿用 Pyroscope 的节点裁剪规则，省略或传 0 时不裁剪 |

例如，查询从采集开始算起的第 120 到 140 毫秒。

```http
GET /v1/profiling/{request_id}/results/recording/flamegraph?time_basis=elapsed_ns&start=120000000&end=140000000
```

恰好位于第 140 毫秒的命中只计入下一段。部分重叠时只计算已采集的命中。
权重为采样估计的 CPU 纳秒数。即使把选区缩小到 1 纳秒，命中仍保留完整权重，
不能据此推断函数持续时间。无可解析栈帧的命中显示为 `[stack unavailable]`。
覆盖内无命中返回总权重为零的图，整份记录的丢样数不能分摊给选区。

- 选区与采集范围完全不相交时返回 `400 selection_outside_recording`。
- Unix 时间查询要求首尾有时钟快照，且全部读数允许一个共同的时钟偏移。
  缺少依据、时钟回拨、偏移不一致或边界归属不确定时返回
  `409 recording_clock_uncertain`，仍可用 `elapsed_ns`。
- 每个请求等待加载、读取、解码、等待计算和选区计算共用 30 秒超时。
  缩小选区仍需整份明细通过校验。

### 在 Grafana 拖选时间范围

1. 在 Grafana 12 中安装 Infinity 3.4.1 和 Business Charts 7.2.2，加载 Continuous Profiling 看板和
   `build/docker/grafana/datasources/` 内的数据源。新增的 Infinity 数据源
   `huatuo-profile-options` 需要 `GET /v1/grafana/profiling/options` 权限。
   这项权限允许列举集群的汇总元数据，覆盖自动触发的汇总。保留原有汇总与自动追踪的管理员数据源。
2. 启用录制时，额外加载 `build/docker/grafana/recording/datasource.yaml`。
   `huatuo-profile-options` 和 `huatuo-oncpu-recordings` 使用**同一普通任务所有者**。
   在 `pyroscope.yaml` 中填写前者的令牌，后者通过 `HUATUO_RECORDING_TOKEN` 读取。
   另授予 `GET /v1/profiling/recordings/labels` 和 `POST /v1/profiling/recordings/**`。
   仅在所有查看者均可共用这一身份时共享凭据。按部署调整 apiserver 地址和 `Grafana.DashboardBaseURL`。
3. 启动 Agent 前应用[明细索引映射](../configuration/fine-grained-recordings.json)。
   已有严格映射需增加 `region`、`hostname` 两个 keyword 字段。Agent 只在发布记录写入这两个字段。
   范围、容器和归属取自持久化任务。ES 刷新后即可列举有主机身份和可靠绝对时间的已发布录制。
   无法对齐绝对时间的录制仍可下载和用相对时间查询。
4. 依次选时间、**Region**、**Node**、**Scope**、**Container ID**、**Profile type**、**Task ID**，
   或打开任务详情的 `result_url`。**OnCPU · Recording** 列出与时间范围相交的可读录制，趋势显示每桶的采样 CPU 时间。
   **OnCPU · Summary** 和 **OffCPU · Summary** 显示汇总窗口数和采集丢样数。其他类型保留原 ID。
   `native.oncpu` 是看板的录制选项值，底层仍使用原 CPU 类型 ID。
   选项接口接收 `field`（region、hostname、container_id、profile_type、id）、Unix 毫秒 `from` 和 `to`
   及上级条件 `region`、`hostname`、`scope`、`container_id`、`type`，返回 text/value 列表。
   录制任务按采集开始时间从新到旧排列，时间完全相同时按任务 ID 升序排列。显示时只保留到秒。
   某个来源查询失败时，丢弃该来源已返回的所有页，其他来源的选项仍可用。
   查询出错且没有可用选项时返回 HTTP 502，查询成功但没有匹配项时返回空数组。
   一次最多获取 5,000 个不同的汇总字段值和最近 5,000 条匹配的发布记录，再按任务归属和范围筛选录制。
   旧任务未列出时可缩小时间范围。
5. 在趋势图横向拖选，火焰图随选区更新。录制的 **Labels** 同时筛选采样 CPU 时间趋势和火焰图。汇总的标签只筛选火焰图。
   录制数据源通过 `/v1/profiling/recordings/querier.v1.QuerierService/` 下的
   `SelectSeries` 与 `SelectMergeStacktraces` 查询单个精确任务 UUID。
   两者均接受 `comm`、`pid`、`cpu` 精确匹配，多项条件取交集。标签接口用 `query` 传选择器，
   `start` 和 `end` 传毫秒范围，指定 `label` 时返回该标签的可选值。每次读取都核对任务访问权。

选区为 Unix 毫秒半开区间。上图将每个非空桶的采样 CPU 纳秒数相加，横坐标为桶起点。
步长按请求的秒数向上取整到毫秒，每次至多一万个桶。空白无法证明 CPU 空闲。
下图始终重新筛选原始命中。对时存在误差时，中点仅用于放置已选中的点。
选区边界无法确定时两图都报错，可用上述 `elapsed_ns` 接口验证。

同一服务实例上，同一任务同时进行的选区查询共享一份校验、解码后的明细。
每个请求独立检查权限和计算结果。取消一幅图不会中断其他请求的加载。
最后一个请求结束时释放明细，后续查询重新加载。原文下载单独读取，也占用上述两个加载名额之一。

每个服务实例同时最多执行两次选区计算。每份明细最多由八个请求共享，包含等待加载或计算的请求。
两个加载名额用满时，最多再允许两个任务各等 500 毫秒。同一任务的面板共用一个等待位置，
后来的请求不延长等待时间。最后一个请求取消时停止等待。
等待位置已满、等待超时或同一份明细的第九个请求会收到 503。建议使用短时采集来控制查询成本。

## 停止任务

停止是异步意图，`pending`、`running` 或已经处于 `stopping` 的 Job 均可接收：

```bash
curl -sS \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}/stop"
```

成功返回 `200 OK` 和当前 Job 快照。终态 Job 返回 `409 Conflict`。`stopped` Job 的 `/raw` 仍不可用。已发布的录制仍可读取。

## 统一火焰图查询

管理员可通过 `GET /v1/profiling/flamegraph/metadata` 查询默认分组标签。
必填的 `profile_type` 查询参数为 Pyroscope profile type ID，例如 `irqtracing:irq:count:irq:count`。
成功响应为 JSON，其中 `default_grouping_label_keys` 按展示优先级排列。

| Profile 类型 | `default_grouping_label_keys` |
|---|---|
| IRQ | `["irq_context","comm","pid","irq_vector"]` |
| CPU on，含 Java CPU | `["comm","pid","java_entry"]` |
| CPU off | `["comm","pid","offcpu_reason"]` |
| Dload | `["stack_scope","comm","pid"]` |
| 其他类型 | `[]` |

火焰图根节点 `total` 表示当前查询的总权重。标签分组使用 `[key=value,...]`，如
`[comm=worker,pid=123]`。样本有 `java_entry` 或 `offcpu_reason` 时，在对应 CPU
分组中显示该字段。Java 样本有多个 `java_entry` 值时，按值排序并逐个显示。

Dload profile 使用 `scope="container"`。`stack_scope` 可选容器侧或宿主机侧的栈，
`comm` 为采样任务名称，`pid` 为十进制字符串形式的宿主机进程 ID（TGID）。
三者可单独或组合筛选，例如 `{scope="container",id="job-1",stack_scope="host",comm="worker",pid="1234"}`。
升级后采集的 profile 才有新增标签，已有 `stack_scope` 的历史 profile 仍支持按采集范围查询。

Grafana 通过 `huatuo-apiserver` 数据源调用 `GET /v1/profiling/flamegraph/autotracing-views` 批量获取已发布的自动追踪火焰图链接。
请求需管理员权限，并提供 `tracer_name`（`cpuidle`、`cpusys`、`dload` 或 `irqtracing`）、
Unix 毫秒 `from` 和 `to`。可重复传入 `var-region` 和 `var-hostname` 限定范围。
响应的 `rows` 最多包含 500 条记录，每行提供事件文档 `_id` 和相对 Grafana 基础路径的 `view_url`。
链接时间由事件的 `started_timestamp` 和 `uploaded_timestamp` 计算。
响应跳过未发布或时间无效的事件，返回其余可用链接。存储查询失败时返回 `502`。

Grafana 使用 `/v1/profiling/flamegraph/querier.v1.QuerierService/` 下的 Pyroscope 兼容接口。
请求与成功响应使用二进制 `application/proto`，需管理员权限；`id` 仅作过滤，不执行任务所有者授权。

错误响应使用 JSON。参数错误或分页结果窗口超限返回 `400/invalid_request`；
`SelectMergeStacktraces` 没有匹配的 Profile 时返回 `404/result_not_found`。
后端查询超时、分片失败、访问被拒绝、不支持该查询或读取处理失败，返回
`503/service_unavailable`，不返回后端原始诊断。持续失败时检查服务日志和存储配置。

`SelectMergeStacktraces` 的标签选择器必须指定 `scope="host"` 或 `scope="container"`。
`region` 是 Agent 配置的区域，`hostname` 仅表示采集节点，不隐含宿主机范围。
容器查询使用 `container_id` 或单个任务 `id` 定位目标；宿主机查询不能携带容器条件。
例如 `{region="example",hostname="node-01",scope="container",container_id="…",id="…"}`。

文档标签（节点、容器、任务等）只接受一个等值条件。在本接口上，通配值 `*`、`all` 和空字符串只表示取消该标签
的限制，因此 `{scope="host",hostname="*",id="job-1"}` 仍只选中一个任务，`scope` 依旧必填。
容器筛选还支持 `container_name`、`container_hostname`、`container_namespace`、`container_type` 和 `container_qos`，均匹配完整字段值；名称和命名空间不能代替容器 ID。
重复同一个等值条件会被接受，而 `{hostname="host-a",hostname="host-b"}` 这类互相矛盾的
同名条件会返回 `400`，错误信息同时给出两个值，因为一次查询无法同时选中两台主机。
文档标签使用 `=` 以外运算符的条件（包括 `hostname!="*"`）同样会被拒绝。

样本标签 `pid`、`comm`、`cpu` 及扩展标签支持 `=`、`=~`，多个条件取 AND。
例如 `{scope="host",id="job-1",pid="1234",cpu="0"}` 按宿主机 PID 和 CPU 0 过滤。
native on-CPU 的 `cpu` 表示采样时所在 CPU；native off-CPU 的 `cpu` 表示最初切出时的 CPU，
blocked/runqueue 各阶段均保留该值，即使唤醒或恢复运行时已迁移 CPU。`pid` 为宿主机 TGID，
`comm` 为采集线程名称；off-CPU 使用切出时的名称。历史样本缺失 `cpu` 时不会补为 CPU 0。
不限制时省略条件或用 `=~".*"`，后者包含缺失标签；
`all`、`*`、空字符串均为真实值。多值标签按值集合匹配，数值标签格式如 `4096 bytes`。
`physical_usage` 先选最新快照再过滤，不回退到旧快照。

原生 off-CPU 样本使用 `offcpu_reason` 表示离开 CPU 后的时间归因，取值为：

| 值 | 含义 |
| --- | --- |
| `blocked` | 切出至唤醒的阻塞等待 |
| `runqueue` | 唤醒后等待 CPU |
| `runqueue_preempted` | 被抢占后等待 CPU |
| `runqueue_yielded` | 可运行任务非抢占切出后等待 CPU |
| `runqueue_missed_wakeup` | 未观察到唤醒，无法区分阻塞与运行队列等待的区间 |
| `unknown` | 未识别的事件种类 |

例如 `{scope="host",id="job-1",offcpu_reason="blocked"}` 仅选择阻塞等待；
`offcpu_reason=~"runqueue.*"` 选择所有 `runqueue` 前缀的归因，其中
`runqueue_missed_wakeup` 不能视为已确认的运行队列等待。样本权重单位为纳秒。

标签查询方法为 `LabelNames`、`LabelValues`：

| 字段 | 约束 |
| --- | --- |
| `matchers` | 一个选择器字符串。`LabelValues` 必须包含 `__profile_type__`；查询 `physical_usage` 样本标签时，两者均须指定类型和单个任务 `id`。 |
| `name` | `LabelValues` 必填的标签名称，如 `pid`。 |
| `start`、`end` | Unix 毫秒时间戳，`end >= start`；省略为 `0`，不是无限范围。 |

请求字段示例（须编码为 Protobuf 后发送）：

```json
{
  "name": "pid",
  "matchers": ["{__profile_type__=\"process_cpu:cpu:nanoseconds:cpu:nanoseconds\",id=\"job-1\"}"],
  "start": "1787565600000",
  "end": "1787565660000"
}
```

响应为 `names` 列表，如 `{"names":["1234","5678"]}`。样本标签结果去重排序，未知样本标签为空。
`LabelNames` 省略 `matchers` 时返回文档标签清单；带条件时返回该清单与实际样本标签的并集。
样本标签名称或单标签取值超过 1000 个时报错；文档标签值最多返回 100 个，
不接受样本过滤条件。`scope` 固定返回 `host`、`container`；未知的 `__` 前缀标签会被拒绝。

汇总任务的 `result_url` 包含已存储窗口的 Region 和实际指标，没有窗口时省略该链接。录制任务的 `result_url` 使用任务 ID 和采集时间范围。

Grafana 标签过滤的操作说明见[查看火焰图](/docs/best-practice/continuous-profiling_zh.md#5-查看火焰图)。
