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
Elasticsearch。Node 和 Apiserver 必须使用同一索引。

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
HTTP 方法前缀，例如 `GET /v1/profiling/**`。成功响应仅包含 `data`：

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
| `flamegraph_view_url` | 结果发布后，任务详情和 raw 采样窗口可返回的火焰图链接 |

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

每个 raw 条目（`data.items[]`）的 `tracer_task_id` 等于创建 Job 时返回的 `data.request_id`，`tracer_id` 标识该窗口。查询先按 `tracer_task_id = Job.ID` 和 `tracer_type = profiling` 筛选，再分页。窗口按上传时间从新到旧返回。任务火焰图按相同的 tracer_task_id 选窗，单次观测链接按 tracer_id 筛选。每个窗口在首次发送前分配独立的 `tracer_id`，重发时沿用该 ID。

Job、采集任务和窗口均使用非零的 20 位 XID。Elasticsearch 以 `tracer_id` 为窗口记录键，以 `profiling-publication:<tracer_task_id>` 为成功任务的发布标记键。成功的空任务也会写入发布标记。

同一 `tracer_id` 以首次写入的窗口、所属任务和上传时间为准。再次写入时，即使内容或任务不同，采集端也会跳过该窗口并限频记录警告。此路径无需回查原记录，后续窗口和任务发布可继续。

`GET /v1/profiling/:request_id/raw` 仅在持久发布标记仍存在时返回
`terminal.outcome` 为 `completed` 或 `unknown` 的 Job 原始剖析窗口。发布标记
不存在或已经过期时返回 `result_not_found`。活动状态返回 `result_not_ready`；
`failed` 和 `stopped` 返回
`result_unavailable`。

每次通过 API 新建 Job 都会分配独立的任务 ID。手动运行 CLI 时，如果 `--tracer-task-id` 复用了已发布 Job 的 ID，两次采集共享该任务的发布标记。手动采集的新窗口可能在本次提交前就出现在原 Job 的 raw 响应中。如需分别查询两次采集，请使用新的任务 ID。

数据量可能较大，可以直接保存到文件：

```bash
curl -sS \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -o profile-raw.json \
  "${API_BASE}/v1/profiling/${JOB_ID}/raw?limit=100&offset=0"
```

剖析窗口位于响应体的 `data.items` 字段；`data.limit`、`data.offset`
和 `data.has_more` 描述分页。每条记录包含 `uploaded_timestamp`、`started_timestamp`、
`observed_timestamp`、`profile_type` 和兼容 pprof 的 `profile` 数据。同一次执行的窗口共享开始时间，观察时间为该窗口的 pprof 时间；physical usage 使用实时快照时刻。

内存 profile 使用 `memory:<mode>:bytes:space:bytes`。其中 `<mode>` 为
`virtual_alloc`、`physical_alloc`、`physical_usage`、`object_alloc` 或 `object_usage`，
同时也是 pprof 样本名。
可选 `dropped_samples` 按原因记录丢样数，零值可省略。`collection` 非零表示
限速或采集容量不足导致结果不完整。Grafana 时间线右轴显示该计数，标签筛选只作用于火焰图。
已持久发布但内容为空的结果仍返回成功，`items` 为空数组。显式 `limit=0` 返回参数
错误；只有未传 limit 才使用默认值。`limit` 默认值为 20，
最大值为 100。完整 raw JSON 响应超过 64 MiB 时返回
`413 result_too_large`，调用方应减小 `limit` 后重试。

火焰图每次请求最多查询 100000 个窗口、1000000 个样本和
10000000 个标签，按样本过滤前计数。超限需缩小时间范围或增加文档过滤条件；查询或
合并失败不返回部分结果。原始 Profile 的分页上限不限制火焰图聚合数量。

按任务或窗口 ID 查询原生 OnCPU 时，火焰图按命中时刻选择左闭右开区间，标签查询包含结束毫秒。没有逐样本时间戳的 Java 和 Python CPU 窗口仍按上传时间筛选，包含结束毫秒。已有窗口在选区内没有命中时返回空图，窗口不存在或与任务不匹配时返回 404。

可用忙碌逻辑 CPU 数 × 采样频率 × 秒数估算样本数。48 个忙碌 CPU 以 99 Hz 采集 60 秒约有 28.5 万个样本，连续 211 秒可能超过单次查询的 100 万样本上限。请缩小时间范围分段查看。按 PID 过滤不会减少计入上限的样本数。

## 停止任务

停止是异步意图，`pending`、`running` 或已经处于 `stopping` 的 Job 均可接收：

```bash
curl -sS \
  -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}/stop"
```

成功返回 `200 OK` 和当前 Job 快照。终态 Job 返回 `409 Conflict`。由于结果可能
不完整，`stopped` Job 不提供结果查询。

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
| 文件 IO（字节数、调用次数、耗时） | `["comm","pid","sample_container_id","container_hostname","direction"]` |
| 其他类型 | `[]` |

火焰图根节点 `total` 表示当前查询的总权重。标签分组使用 `[key=value,...]`，如
`[comm=worker,pid=123]`。样本有 `java_entry` 或 `offcpu_reason` 时，在对应 CPU
分组中显示该字段。Java 样本有多个 `java_entry` 值时，按值排序并逐个显示。

Dload profile 使用 `scope="container"`。`stack_scope` 可选容器侧或宿主机侧的栈，
`comm` 为采样任务名称，`pid` 为十进制字符串形式的宿主机进程 ID（TGID）。
三者可单独或组合筛选。

- 从 Dload 触发事件查配套窗口，使用事件的 `tracer_task_id`，例如 `{scope="container",tracer_task_id="d5v5b8m4r3c2f1a0k010"}`。
- 查单个窗口，使用该 profiling 窗口自身的 `tracer_id`（在 Job raw 响应中取自对应的 `data.items[]` 条目），例如 `{scope="container",tracer_id="d5v5b8m4r3c2f1a0k01g",stack_scope="host",comm="worker",pid="1234"}`。

升级后采集的 profile 才有新增标签，已有 `stack_scope` 的历史 profile 仍支持按采集范围查询。

Grafana 通过 `huatuo-apiserver` 数据源调用 `GET /v1/profiling/flamegraph/autotracing-views` 批量获取已发布的自动追踪火焰图链接。
请求需管理员权限，并提供 `tracer_name`（`cpuidle`、`cpusys`、`dload`、`irqtracing` 或 `iotracing`）、
Unix 毫秒 `from` 和 `to`。可重复传入 `var-region` 和 `var-hostname` 限定范围。
响应的 `rows` 最多包含 500 条记录，每行提供事件文档 `_id` 和相对 Grafana 基础路径的 `view_url`。
链接时间由事件的 `started_timestamp` 和 `uploaded_timestamp` 计算。
响应跳过未发布或时间无效的事件，返回其余可用链接。存储查询失败时返回 `502`。

Grafana 使用 `/v1/profiling/flamegraph/querier.v1.QuerierService/` 下的 Pyroscope 兼容接口。
请求与成功响应使用二进制 `application/proto`，由管理员访问，选择器用于筛选数据。

错误响应使用 JSON。参数错误或分页结果窗口超限返回 `400/invalid_request`；
`SelectMergeStacktraces` 没有匹配的 Profile 时返回 `404/result_not_found`。
后端查询超时、分片失败、访问被拒绝、不支持该查询或读取处理失败，返回
`503/service_unavailable`，不返回后端原始诊断。持续失败时检查服务日志和存储配置。

`SelectMergeStacktraces` 的标签选择器必须指定 `scope="host"` 或 `scope="container"`。
`region` 是 Agent 配置的区域，`hostname` 仅表示采集节点，不隐含宿主机范围。
`tracer_task_id` 选择整个任务的窗口，`tracer_id`选择一次观测，同时指定时取交集。容器查询可使用容器 ID、任务 ID 或观测 ID 定位目标。宿主机查询不能携带容器条件。
例如 `{region="example",hostname="node-01",scope="container",container_id="…",tracer_task_id="…"}`。

文档标签（节点、容器、任务等）只接受一个等值条件。在本接口上，通配值 `*`、`all`、`All` 和空字符串只表示取消该标签
的限制，因此 `{scope="host",hostname="*",tracer_task_id="d5v5b8m4r3c2f1a0k010"}` 仍只选中一个任务，`scope` 依旧必填。
容器筛选还支持 `container_name`、`container_hostname`、`container_namespace`、`container_type` 和 `container_qos`，均匹配完整字段值；名称和命名空间不能代替容器 ID。
重复同一个等值条件会被接受，而 `{hostname="host-a",hostname="host-b"}` 这类互相矛盾的
同名条件会返回 `400`，错误信息同时给出两个值，因为一次查询无法同时选中两台主机。
文档标签使用 `=` 以外运算符的条件（包括 `hostname!="*"`）同样会被拒绝。

文件 IO 使用 `scope="host"`。pprof 和 MCP 中的 `duration` 是累计耗时（纳秒）。`SelectMergeStacktraces` 按相同调用栈和标签合并后，用累计耗时除以调用次数，图宽表示平均延时。在同一类型内按 `direction="read"` 或 `direction="write"` 筛选读写，也可按 `sample_container_id`、`container_namespace`、`container_hostname`、`container_type` 和 `container_qos` 筛选样本。

样本标签 `pid`、`comm`、`cpu` 及扩展标签支持 `=`、`=~`，多个条件取 AND。
例如 `{scope="host",tracer_task_id="d5v5b8m4r3c2f1a0k010",pid="1234",cpu="0"}` 按宿主机 PID 和 CPU 0 过滤。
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

例如 `{scope="host",tracer_task_id="d5v5b8m4r3c2f1a0k010",offcpu_reason="blocked"}` 仅选择阻塞等待；
`offcpu_reason=~"runqueue.*"` 选择所有 `runqueue` 前缀的归因，其中
`runqueue_missed_wakeup` 不能视为已确认的运行队列等待。样本权重单位为纳秒。

标签查询方法为 `LabelNames`、`LabelValues`：

| 字段 | 约束 |
| --- | --- |
| `matchers` | 一个选择器字符串。`LabelValues` 必须包含 `__profile_type__`；查询 `physical_usage` 样本标签时，两者均须指定类型和单个 `tracer_task_id` 或 `tracer_id`。 |
| `name` | `LabelValues` 必填的标签名称，如 `pid`。 |
| `start`、`end` | Unix 毫秒时间戳，`end >= start`；省略为 `0`，不是无限范围。 |

请求字段示例（须编码为 Protobuf 后发送）：

```json
{
  "name": "pid",
  "matchers": ["{__profile_type__=\"process_cpu:cpu:nanoseconds:cpu:nanoseconds\",tracer_task_id=\"d5v5b8m4r3c2f1a0k010\"}"],
  "start": "1787565600000",
  "end": "1787565660000"
}
```

响应为 `names` 列表，如 `{"names":["1234","5678"]}`。样本标签结果去重排序，未知样本标签为空。
`LabelNames` 省略 `matchers` 时返回文档标签清单；带条件时返回该清单与实际样本标签的并集。
样本标签名称或单标签取值超过 1000 个时报错；文档标签值最多返回 100 个，
不接受样本过滤条件。`scope` 固定返回 `host`、`container`；未知的 `__` 前缀标签会被拒绝。

`flamegraph_view_url` 包含从已存储窗口取得的 Region 和实际指标；没有窗口的结果不返回该链接。

Grafana 标签过滤的操作说明见[查看火焰图](/docs/best-practice/continuous-profiling_zh.md#5-查看火焰图)。

flamegraph_view_url 使用业务观测的 hostname，不直接把任务的节点寻址 IP 作为数据标签。

profiler、irqtracing 选择 stream 输出时均等待存储确认，手动调用与 API 任务沿用相同语义。
