---
title: MCP 请求与响应示例
type: docs
description: 在开发环境运行 MCP 查询并查看请求与响应
author: HUATUO Team
date: 2026-11-30
weight: 6
---

使用开发栈运行 MCP 查询，查看七个工具的请求、响应和结果文件。接口能力、参数约束和结果语义见 [MCP 查询接口](/docs/reference/mcp_zh.md)。

## 运行示例

需要 Bash、curl、jq、tee、kubectl、ip 和 crictl，以及本机可用的 Kubernetes 节点。先按[全组件联调](/docs/development/debugging_zh.md#全组件联调)准备 Linux 开发环境。以下命令均在仓库根目录执行。

运行 `make compose-dev-up` 启动开发栈。首次启动后，等待 Prometheus 完成一次采集（间隔 15 秒），再另开终端执行：

```bash
bash build/docker/run_test_mcp_cpuidle.sh
```

脚本启动临时 Elasticsearch 和 Rally 负载。Elasticsearch 容器保持低 CPU 占用 30 秒后，Rally 开始施压。脚本用本次负载的时间窗、节点和 Elasticsearch 容器 ID 查询 `cpuidle`，并检查返回记录的火焰图链接。

脚本还运行其余 MCP 工具的查询，覆盖指标的四种模式。运行时实时打印日志，并在同一个 `/tmp/huatuo-mcp.*` 目录保存 `mcp.log`、请求和响应 JSON。`workload.json` 指向负载日志，`query_traces.response.json` 保存最近一次查询的响应。如果该次请求未收到响应体，文件为空。若负载失败或未查到有效的 `cpuidle` 记录，脚本退出非零，保留已产生的文件。

打开指标响应中的 `metrics_view_url` 可查看 Grafana 的 **MCP** 仪表板。用 **Mode** 切换视图，右上角选择主窗口。**Step (seconds)** 显示链接指定的步长或当前默认值，可以输入正整数覆盖。**Period-over-Period** 自动使用主窗口之前的等长时间段作为基线，悬停曲线可查看差值。未指定步长的短对比窗口优先使用已配置的抓取间隔。开发栈已为 `pre-test` 配好数据源，并使用开发配置中预设的 `grafana-mcp` 账号。

其他部署需安装 Infinity 插件，预置 `mcp-metrics.json` 和 Infinity 数据源。为 Grafana 设置 `HUATUO_GRAFANA_MCP_URL` 和 `HUATUO_GRAFANA_MCP_TOKEN`，并在 apiserver 配置用户可访问的 `Grafana.DashboardBaseURL`。该令牌对应的 `Auth.Users` 账号需要 `POST /v1/grafana/metrics` 权限。

为其他 region 启用 Counter 速率视图时，用该 region 的实际 Prometheus 抓取间隔生成仪表板。例如，将以下内容保存到 `rate-sources.json`。

```json
{"production":{"scrapeIntervalSeconds":30}}
```

将 `./grafana-dashboards` 换成 Grafana Dashboard provisioning 使用的输出目录。

```bash
mkdir -p ./grafana-dashboards
bash build/docker/grafana/generate_mcp_metrics_dashboards.sh \
  --rate-sources rate-sources.json --output-dir ./grafana-dashboards
```

浏览器集成测试需要 Docker、Node.js 和 Chromium。若 Chromium 不在 `PATH`，用 `HUATUO_GRAFANA_CHROMIUM` 指定其路径。测试默认在线安装 Grafana 插件，也可通过 `HUATUO_GRAFANA_PLUGIN_VOLUME` 复用含有所需插件的 Docker 卷。

```bash
make build
bash integration/run.sh test_apiserver_mcp_grafana.sh
```

开发配置已声明 MCP 的 Prometheus 和 Elasticsearch 来源。修改存储配置后，重启 apiserver：

```bash
docker compose --project-directory build/docker \
  -f build/docker/docker-compose.yml \
  -f build/docker/docker-compose.dev.yml restart huatuo-apiserver
```

可单独运行负载。若要在负载期间主动采集 JVM profile，先运行 `make install-tools`。

```bash
bash build/docker/run_test_elasticsearch_profiling.sh --load-only --with-idle-time 30
bash build/docker/run_test_elasticsearch_profiling.sh --profiling-mode oncpu
```

`--profiling-mode` 可以重复指定，支持 `oncpu`、`object-alloc` 和 `object-usage`。
`MCP_API_URL` 和 `MCP_API_TOKEN` 可覆盖 MCP 连接设置。通过 `MCP_METRIC_NAME` 选择节点上只有一条时序的指标，默认 `huatuo_bamai_cpu_util_total`。

## HTTP 调用

所有请求发送到同一个入口。例如获取工具列表：

```bash
curl -sS --connect-timeout 2 --max-time 40 http://127.0.0.1:12740/v1/mcp \
  -H 'Authorization: Bearer huatuo-dev-api-token' \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'MCP-Protocol-Version: 2025-11-25' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}' | jq .
```

工具调用的请求格式：

```json
{
  "jsonrpc": "2.0",
  "id": 1,
  "method": "tools/call",
  "params": {"name": "工具名", "arguments": {}}
}
```

下面的请求示例为 `params`，响应为 `result.structuredContent` 的字段示意及摘录。时间、节点引用和数值以实际输出为准；将 `<node-id>` 替换为 `search_objects` 返回的 ID。

## 工具示例

### 查找节点：search_objects

请求：

```json
{
  "name": "search_objects",
  "arguments": {
    "regions": ["pre-test"],
    "scope": {"hostname": "huatuo-dev-node"},
    "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:10:00Z"},
    "page": {"limit": 1}
  }
}
```

响应摘录：

```json
{
  "objects": [{
    "object": {
      "ref": {"kind": "node", "id": "<node-id>"},
      "scope": {"region": "pre-test", "hostname": "huatuo-dev-node"}
    }
  }]
}
```

后续工具复用 `objects[0].object.ref`；脚本会自动提取。

### 查询目录与标签：search_observations

请求：

```json
{
  "name": "search_observations",
  "arguments": {
    "object": {"kind": "node", "id": "<node-id>"},
    "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:10:00Z"},
    "forms": ["event", "autotracing", "profile"],
    "page": {"limit": 20}
  }
}
```

响应摘录：

```json
{
  "observations": [{
    "id": "huatuo.tracing.event.dropwatch.v1",
    "form": "event",
    "query_tool": "query_events",
    "labels": [{
      "name": "hostname",
      "value_kind": "string",
      "operators": ["eq"]
    }]
  }]
}
```

`forms:["metric"]` 返回指标目录；`ids` 可筛选指定目录项。节点的指标名称超过 128 个时，指标目录查询会返回 `evaluation_limit_exceeded`，缩小 `page.limit` 无效；可改用明确的指标名称查询，脚本采用此方式。

目录中的 `labels` 声明可用的查询条件，不枚举候选值。使用 `filters` 时，显式填写 `operator:"eq"`，每个条件只接受一个非空字符串；多个条件取 AND。目录声明不代表当前已有对应数据。

### 查询指标：query_metrics

请求：

```json
{
  "name": "query_metrics",
  "arguments": {
    "regions": ["pre-test"],
    "names": ["huatuo_bamai_cpu_util_total"],
    "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:10:00Z"},
    "filters": [{"name": "hostname", "operator": "eq", "values": [{"kind": "string", "string": "huatuo-dev-node"}]}],
    "mode": "time_series",
    "step_seconds": 30,
    "max_series": 1
  }
}
```

响应摘录：

```json
{
  "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:10:00Z"},
  "step_seconds": 30,
  "definitions": [{
    "name": "huatuo_bamai_cpu_util_total",
    "help": "host total CPU utilization over the sampling interval, normalized by host CPU capacity; percent (0-100).",
    "type": "gauge",
    "unit": ""
  }],
  "series": [{
    "id": "u6VKGFVXNASASORxNsE2qw",
    "name": "huatuo_bamai_cpu_util_total",
    "labels": {"region": "pre-test", "hostname": "huatuo-dev-node"},
    "points": [
      {"time": "2026-11-27T09:00:30Z", "value": 12.5},
      {"time": "2026-11-27T09:01:00Z", "value": 18.2}
    ]
  }],
  "query_status": {
    "status": "ok",
    "queried_at": "2026-11-28T00:00:00Z",
    "issues": [{"path": "/series", "reason": "sample_timestamp_unavailable", "impact": "limitation"}]
  }
}
```

| `mode` | 主要结果 |
| --- | --- |
| `time_series` | `series[].points[]`，`time` 是求值时间。 |
| `summary` | `series[].statistics[]`，按 `function` 返回窗口内原始样本的统计值。 |
| `changes` | `series[].points[]`、`series[].statistics[]` 和 `series[].statistic_changes[]`。 |
| `comparison` | `series[].statistics[]` 和 `series[].comparisons[].statistic_changes[]`。每个比较条目对应一个基线窗口。 |

用 `points[]` 绘制窗口内时序曲线。窗口对比图可直接读取比较项的 `baseline_value`、`primary_value` 或 `value_change_ratio`，横轴可使用同一比较条目中的 `baseline_window`。比例 `1.25` 显示为 `125%`。缺失字段在图中留空。

脚本使用 `MCP_METRIC_NAME` 指定的指标，依次运行四种模式。比较使用所选窗口的前半段作为基线、后半段作为目标。脚本随后沿用比较请求的指标和筛选条件，分别以 15 秒步长查询这两个窗口的时序。基线和目标的请求与响应分别以 `query_metrics_comparison_baseline_time_series` 和 `query_metrics_comparison_target_time_series` 为文件名前缀。

示例设置 `max_series:1`，所选指标匹配多条时序时会报错。通过 `query_status.issues` 检查已报告的查询问题。时序点的 `time` 是求值时间，不能据此断言与事件的先后。

### 查询事件：query_events

请求：

```json
{
  "name": "query_events",
  "arguments": {
    "object": {"kind": "node", "id": "<node-id>"},
    "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:10:00Z"},
    "tracer_names": ["dropwatch", "tcp_retransmit", "blk_device_health"],
    "page": {"limit": 2}
  }
}
```

没有已存储事件时：

```json
{"documents": [], "query_status": {"status": "ok", "queried_at": "2026-11-27T09:11:00Z"}}
```

有数据时，`documents[]` 包含 `tracer_name`、`tracer_type`、观测时间 `observed_timestamp` 和事件内容 `tracer_data`。可通过 `tracer_names:["dropwatch"]` 选择追踪器；目录之外的历史名称，只要已存储的载荷是非 `null` JSON，也可查询。

继续分页时，将响应中的 `next_cursor` 传入相同查询的 `page.cursor`。

块设备事件的响应示意：

```json
{
  "documents": [{
    "hostname": "huatuo-dev-node",
    "tracer_name": "blk_device_health",
    "tracer_type": "event",
    "observed_timestamp": "2026-11-27T09:02:00.000000000Z",
    "tracer_data": {"type": "block_error", "device": "nvme0n1", "operation": "read", "io_error_status": "IOERR", "sector": 1024}
  }]
}
```

### 查询自动追踪：query_traces

请求：

```json
{
  "name": "query_traces",
  "arguments": {
    "object": {"kind": "node", "id": "<node-id>"},
    "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:10:00Z"},
    "tracer_names": ["iotracing"],
    "page": {"limit": 2}
  }
}
```

没有已存储记录时：

```json
{"documents": [], "query_status": {"status": "ok", "queried_at": "2026-11-27T09:11:00Z"}}
```

`tracer_data` 包含已存储的触发信息和现场数据。对 `profile_tool` 为 `perf` 或 `profiler` 的 `cpuidle`、`cpusys` 记录，响应省略 `tracer_data.flamedata`，可用的火焰图链接通过 `flamegraph_view_url` 返回。窗口内未存储相应记录时返回空结果。

IO 追踪的响应示意（延迟单位为微秒）：

```json
{
  "documents": [{
    "tracer_name": "iotracing",
    "tracer_type": "autotracing",
    "started_timestamp": "2026-11-27T09:03:00.000000000Z",
    "tracer_data": {
      "process_file_io_stats": [{"pid": 1234, "comm": "worker", "total_disk_read_bps": 1048576}],
      "io_schedule_timeout_stacks": [{"pid": 1234, "schedule_latency_us": 250000, "stack": ["io_schedule", "wait_on_page_bit_common"]}]
    }
  }]
}
```

### 查询 Profile 热点：query_profiles

请求：

```json
{
  "name": "query_profiles",
  "arguments": {
    "selector": {
      "object": {"kind": "node", "id": "<node-id>"},
      "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:10:00Z"},
      "profile_type_id": "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
    },
    "top_n": 5,
    "sort_by": "total"
  }
}
```

有样本时的响应摘录：

```json
{
  "profile": {
    "sample_type": "cpu",
    "sample_mode": "oncpu",
    "sample_unit": "nanoseconds",
    "sample_count": 100,
    "total_sample_weight": 1000000000,
    "hotspots": [{
      "frame": {"id": "<frame-id>", "function": "work", "module": "example@build-id", "file": "main.c"},
      "self_weight": 400000000,
      "total_weight": 600000000,
      "self_ratio": 0.4,
      "total_ratio": 0.6
    }],
    "objects": [{"object": {"kind": "node", "id": "<node-id>"}, "role": "target"}]
  }
}
```

没有样本时，`sample_count` 和 `total_sample_weight` 为 `0`，`hotspots` 为 `[]`。需要非空结果时，先通过 [Profiling API](/docs/reference/profiling-api_zh.md) 采集宿主机 CPU Profile，再查询包含采集时间的窗口。当前 MCP 不支持容器 Profile 选择。

`selector.filters` 可添加目录声明的样本条件，例如 `{"name":"comm","operator":"eq","values":[{"kind":"string","string":"worker"}]}`。只有匹配样本参与热点计算。

`sort_by` 支持 `self/total`。当前 Grafana 页面与 MCP 的时间语义不同，响应省略 `flamegraph_view_url`。

### 比较 Profile：compare_profiles

请求：

```json
{
  "name": "compare_profiles",
  "arguments": {
    "baseline": {
      "object": {"kind": "node", "id": "<node-id>"},
      "window": {"start": "2026-11-27T09:00:00Z", "end": "2026-11-27T09:05:00Z"},
      "profile_type_id": "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
    },
    "target": {
      "object": {"kind": "node", "id": "<node-id>"},
      "window": {"start": "2026-11-27T09:05:00Z", "end": "2026-11-27T09:10:00Z"},
      "profile_type_id": "process_cpu:cpu:nanoseconds:cpu:nanoseconds"
    },
    "method": "both",
    "normalization": "none",
    "match_by": "stack",
    "top_n": 5
  }
}
```

双方均无样本时的响应摘录：

```json
{
  "comparable": false,
  "reason": "invalid profile query: Profile comparison requires samples on both sides",
  "differences": []
}
```

双方有可比较数据时，`comparable:true`，`differences[]` 返回调用栈、两侧权重、`delta` 和 `change_ratio`。比较使用完整输入，再截取前五项。

## 检查与重放结果

将下面的目录路径替换为脚本实际打印的目录，再查看结果或重放请求：

```bash
mcp_result_dir=/tmp/huatuo-mcp.XXXXXX
jq '.result.structuredContent' "$mcp_result_dir/query_profiles.response.json"

curl -sS --connect-timeout 2 --max-time 40 http://127.0.0.1:12740/v1/mcp \
  -H 'Authorization: Bearer huatuo-dev-api-token' \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -H 'MCP-Protocol-Version: 2025-11-25' \
  --data-binary "@$mcp_result_dir/query_profiles.request.json" | jq .
```

`HTTP 200` 不保证工具成功。按以下字段检查结果：

| 字段 | 检查内容 |
| --- | --- |
| `result.isError` | 为 `true` 时工具执行失败，查看 `result.content[0].text`。执行错误文本为 JSON；输入不符合 Schema 时可能为普通文本。 |
| `result.structuredContent` | 成功查询的数据。此时 `result.content` 为 `[]`；工具执行失败时不返回此字段。 |
| `result.structuredContent.query_status.issues` | 查询问题及其影响。`status=partial` 表示至少有一个 `incomplete` 问题，不表示对象异常。仅有 `limitation`、正常分页或按请求返回 Top N 时仍为 `ok`。 |

空结果不一定表示调用失败。需要验证非空数据时，应选择已有观测记录的时间窗口；Profile 查询需先完成采集。完整错误码和结果语义见 [MCP 查询接口](/docs/reference/mcp_zh.md#结果解释与限制)。
