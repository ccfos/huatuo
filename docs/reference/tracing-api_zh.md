---
title: CLI Tracing API
type: docs
author: HUATUO Team
date: 2026-12-18
weight: 6
---

在 apiserver 和节点的 `[Tracing].Tools` 中同时启用工具。两端默认均为 `[]`。apiserver 对未获准的工具在创建任务前返回 `400 invalid_request`。即使配置 `["*"]`，`profiler` 和 `irqtracing` 也只能通过 `/v1/profiling` 调用。见 [apiserver 配置](../configuration/huatuo-apiserver-configuration_zh.md#9-按需-tracing)和[节点配置](../configuration/huatuo-bamai-configuration_zh.md#54-按需-cli-tracing)。

## 接口

所有请求使用 `Authorization: Bearer <token>`。非管理员需要 `/v1/tracing` 和 `/v1/tracing/**` 权限，只能操作自己的任务。

| 方法和路径 | 返回 |
| --- | --- |
| `POST /v1/tracing` | 201，任务和 Location；创建成功不代表工具执行成功 |
| `GET /v1/tracing` | 200，任务分页 |
| `GET /v1/tracing/{request_id}` | 200，状态和终态 |
| `POST /v1/tracing/{request_id}/stop` | 200，停止意图；等待任务进入终态 |
| `GET /v1/tracing/{request_id}/raw` | 200，completed 或 unknown 任务的按需追踪观测分页 |

## 创建

```json
{
  "hostname": "node-01",
  "cli": "dropwatch",
  "args": ["--duration", "5", "--filter", "tcp"],
  "execution_timeout_seconds": 30,
  "scope": "host"
}
```

`hostname`、`cli`、`args`、`execution_timeout_seconds` 必填。`cli` 是工具名，不能包含路径。`args` 必须是数组，可以为空。最多接受 256 个参数，每个参数最多 4096 个 Unicode 码点，不接受 NUL。

服务端将 `cli` 和 `args` 编码为一个 JSON 对象。该对象最多占 1 MiB（1,048,576 字节），计入字段名、引号、分隔符和 JSON 转义。其他请求字段不计入此上限。超限时，API 在创建任务前返回 HTTP 400（`invalid_request`）。

查看帮助请在本机执行 `<工具> help`、`<工具> h`、`<工具> --help` 或 `<工具> -h`。若 `args` 以 `help` 或 `h` 开头，或含独立的帮助、版本选项，API 在创建任务前返回 HTTP 400（`invalid_request`）。工具参数仍可使用 `help` 作为选项值。若工具解析完采集选项后仍有位置参数，例如 `iotracing --duration 3 help`，已创建的任务进入 `failed`。

执行上限包括工具输出提交，与工具自己的采集时长不同。需要自然完成的连续工具应提供适当的 `--duration`，并为结果处理留出执行预算。

`scope` 默认 `host`，当前内置 tracing 工具仅支持该作用域。`container` 请求需要 `container_id`，不支持的工具由节点明确拒绝。host 请求禁止指定 container_id。

请求只接受业务长选项。节点注入 `--tracer-type tracing`、`--output-sync-mode sync`、`--output-format stream`、`--output-path` 和 `--tracer-task-id`。API 调用者不能覆盖这些选项，也不能指定可执行文件、BPF 和配置路径、作用域、交互或诊断服务选项。自定义 CLI 必须将原有 JSON 输出发送到 tracing_store_service，并在最终存储 ACK 失败时非零退出，不回退 stdout。旧 tracing `type`、`duration_seconds` 和 capabilities 接口已移除。

将工具安装在 `bin/` 下，在同级的 `bpf/` 放置对象文件或链接到实际对象目录。每个工具按自身可执行文件的位置查找对象。sched-blame 读取 `conf/huatuo-bamai.conf` 中的 `Pod.KubeletSync` 配置，在本机发现容器。使用远端输出时，sched-blame 和接收端 huatuo-bamai 都需要配置 kubelet 访问权限。接收端会从自己的容器缓存中补全事件信息。启动采集前，可通过接收端的 `GET /v1/containers/{container_id}` 确认它已发现目标容器。请在对象目录中放置 `sched_blame.o`、`cgroup_css_events.o` 和 `cgroup_css_sync.o`。手动执行时可用 `--bpf-path-dir` 指定目录，或用 `--bpf-path` 指定单个对象。

## 状态与结果

任务状态为 `pending`、`running`、`stopping`、`terminal`。终态在 `terminal.outcome` 表达：`completed`、`failed`、`stopped`、`unknown`；失败原因和消息同 profiling 约定。查询失败任务仍返回 HTTP 200。

raw 分页使用 `data.items/limit/offset/has_more`，默认 limit=20，最大100。事件和快照保留工具业务格式在 `tracer_data`。公共字段包括主机、区域、时间、容器和任务关联：

- 创建 Job 返回 `data.request_id`。用这个值查询、停止 Job 或读取 raw。每个 raw 条目（`data.items[]`）都以 `tracer_task_id` 返回该值，并用 `tracer_id` 标识这条观测。
- Job 的 `request_id`、采集任务的 `tracer_task_id` 和单条观测的 `tracer_id` 均为非零的 20 位 XID，使用小写 base32hex 编码，末位为 `0` 或 `g`。
- `tracer_task_id` 关联同一次采集的观测。API 使用 Job 的 ID，手动按需 CLI 在连接远端前确定一次 ID。显式传入的 `--tracer-task-id` 和 Node 的 `request_id` 同样须为规范 XID。
- `tracer_id` 标识一条观测并作为存储键。常驻 dropwatch 每次丢包的两个 ID 相等；用户启动的 dropwatch 任务共用任务 ID，每次丢包有独立的事件 ID。
- `tracer_name` 是业务来源，可能与 CLI 名称不同。

pending/running/stopping 的 raw 返回 `409 result_not_ready`；failed/stopped 返回 `409 result_unavailable`。completed 和 unknown 均可查询，按上传时间从新到旧返回当前可见事件，无匹配则返回空页。unknown 任务的数据完整性未知。

对于允许查询的 Job，apiserver 从配置的索引中同时筛选 `tracer_task_id = Job.ID` 和 `tracer_type = tracing` 后分页。手动 CLI 使用同一 ID 写入的 tracing 观测也可读。常驻事件、自动快照及 profiling 窗口沿用各自的分类。只有 CLI 数据、没有对应 API Job 时返回 404。

四个 tracing CLI 默认使用 `--tracer-type tracing`。节点为 API 任务固定此值，常驻网络工具使用 `event`，自动 iotracing 使用 `autotracing`。同一次执行的样本共享 `started_timestamp`，每条原生样本必须提供自己的 `observed_timestamp`。手动命令可通过 `--tracer-started-timestamp <RFC3339Nano>` 继承调用方的开始时间。API 任务取 CLI 开始时间，传入该参数会被拒绝。常驻事件省略开始时间，显式传入该参数会报错。dropwatch 和 tcpshark 的 JSON、文本及 ES 载荷移除了旧的调用来源字段。升级时配套部署工具、节点和 apiserver。

CLI 调用动作不另写 ES，任务元数据继续使用 SQLite。apiserver 的 raw 查询需要可查询的 ES 结果存储；节点仅本地保存不提供远程文件读取。Node 和 apiserver 应指向同一业务索引。MCP 通过 `query_traces` 查询按需结果时，传入 `tracer_types: ["tracing"]` 和 `tracer_task_ids: ["<tracer_task_id>"]`。`query_traces` 默认类型为 `autotracing`，`query_events` 默认为 `event`。

超出结果或响应预算明确返回失败，不把截断数据当作完整结果。节点白名单、环境或容量拒绝通过异步任务终态返回；执行超时由节点独立执行，apiserver 断开不延长采集。

完整请求、响应和错误定义见服务的 `/openapi.json`。

同步输出在业务格式转换后，单条完整文档最多 32 MiB；raw 完整响应最多 64 MiB，保证单条已接受结果可通过 limit=1 读取。

请求的 raw 页超过 64 MiB 时返回 `413 result_too_large`，可减小 `limit` 后重试。计数仅包含本页，跳过的事件和用于判断下一页的事件均不占用额度。旧 Job payload 不再读取；部署时使用新的 Jobs.StoreDSN，业务 ES 数据沿用原有保留策略。

dropwatch、tcpshark、iotracing 和 sched-blame 的远端输出支持 `--output-sync-mode async|sync`，CLI 默认使用 `sync`。手动调用可直接使用 `sync`。API 任务由节点指定 `--output-format stream`、`--output-path` 和 `--output-sync-mode sync`。两种模式共用 Unix socket 上的 `tracing_store_service`。toolstream v6 需要配套部署节点和工具二进制。

使用 `sync` 时，节点将每条有效事件写入配置的后端，CLI 在最后等待一次 ACK。回执只携带状态和失败数据帧数。中途写入失败后，后续有效事件继续保存。`incomplete` 和 `failed` 均使 CLI 非零退出。空输出成功提交需要已配置写后端。未收到有效回执时，远端提交状态待确认。使用 `async` 时，CLI 可能在后端完成存储前退出。

每条同步 ES 写入都等待搜索可见，因此刷新周期和事件速率会影响采集结束时的等待时间。dropwatch 和 tcpshark 等待最终确认的期限为 5 秒，超时则命令失败。可以用 `--max-events-per-second` 限制两者的采集速率。

本次按需接口不支持 perf。sched-blame 复用现有采集与事件构造逻辑，使用相同输出确认协议；实际采集仍要求其支持的内核版本。

列入 `Tracing.Tools` 的自定义 CLI 需要接收节点注入的参数。华佗源码树内的 Go 工具可以将 `tracing.StreamMetadata` 编码为 JSON，通过 `ClientOptions.Metadata` 传给 `toolstream.NewClient`。

独立构建的 CLI 可以使用节点对应版本源码中的 Cap’n Proto 协议定义 `internal/toolstream/transport/event.capnp`。每次执行连接一次 Unix socket，使用标准的非压缩（unpacked）Cap’n Proto 流格式。首帧发送 `Message.connect`，设置 `protoVersion=6`、`serviceName="tracing_store_service"`、工具的 `toolName` 和 `version`、选定的 `syncMode` 以及填写采集任务 XID 的 `id` 字段。event 流的 `id` 留空。`ConnectRequest.metadata` 填写 UTF-8 编码的 JSON。下面是一次按需 tracing 的连接元数据。

```json
{"tracer_type":"tracing","started_unix_nano":1797811200000000000}
```

`tracer_type` 接受 `event`、`tracing`、`autotracing`。tracing 和 autotracing 在命令启动时确定一次正数 `started_unix_nano`，同次执行共用；event 省略该字段。元数据在连接期间固定，空输出也必须提供合法元数据。

每条原生样本使用一个 `Message.chunk` 发送，`Chunk.data` 填写 UTF-8 编码的 JSON。下面是一条样本。

```json
{"sequence":1,"observed_timestamp":"2026-12-21T00:00:01Z"}
```

同步输出在最后一个 chunk 上同时设置 `end=true` 和 `commit=true`，可以携带最后一条样本，也可以留空 `data`。随后读取一个 `Message.ack`，仅当 `status=committed` 且 `failedDataFrames=0` 时提交成功。回执缺失、格式错误或提交失败时，CLI 以非零状态退出。异步输出在最后一个 chunk 上设置 `end=true` 和 `commit=false`，随后关闭连接。

接收器将原生样本写入 `tracer_data`，将连接声明的分类和执行开始时间写入文档顶层。

## 手动调用工具

在已构建的仓库根目录执行，节点须运行 huatuo-bamai 并启用相应的接收器和存储。以下为同步输出示例。要使用异步输出，换成 `--output-sync-mode async`。通过 API 创建任务时只传业务参数，节点会指定同步模式。

```bash
PATH="$PWD/_output/bin:$PATH"
socket=/var/run/huatuo-toolstream.sock

dropwatch --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
tcpshark --mode retransmit --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
iotracing --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
sched-blame --duration 5 \
  --output-format stream --output-path "$socket" --output-sync-mode sync
```
