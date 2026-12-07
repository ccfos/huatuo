---
title: MCP 请求与响应示例
type: docs
description: 运行 MCP 验证脚本并查看指标、追踪和 Profile 的结果
author: HUATUO Team
date: 2026-11-30
weight: 6
---

## 测试命令

1. 在仓库根目录启动开发栈，并保持终端运行。

   ```bash
   make compose-dev-up
   ```

2. 服务就绪后，等待 Prometheus 完成一次采集（默认间隔 15 秒），再另开终端运行测试。

   ```bash
   bash build/docker/run_test_mcp_cpuidle.sh
   ```

终端的 `Requests and responses` 行给出输出目录，默认为 `/tmp/huatuo-mcp.*`。`workload.json` 记录 PostgreSQL 容器 ID、查询时间窗口和压测日志路径。查询结果位于各 `*.response.json` 的 `result.structuredContent` 中。

## 测试结果

以下为一次 PostgreSQL 压测的实际结果摘录。

### query_metrics

指标为节点 CPU 利用率 `huatuo_bamai_cpu_util_total`。结果中的 `metrics_view_url` 可打开对应的 Grafana 视图。

| 响应文件 | 状态 | 结果 |
| --- | --- | --- |
| `query_metrics_time_series.response.json` | `ok` | `step_seconds` 为 30，`points` 返回 3 个点。 |
| `query_metrics_summary.response.json` | `ok` | `statistics` 汇总了窗口内 4 个原始样本，最小值 6.79%，最大值 17.79%，平均值 14.08%。 |
| `query_metrics_changes.response.json` | `partial` | 变化幅度为 11.00 个百分点，模式和区间均因 `sample_count_insufficient` 缺失。 |
| `query_metrics_comparison.response.json` | `ok` | `comparisons` 以窗口前半段为基线、后半段为目标，平均值从 11.68% 升至 16.48%，相对增幅为 41.10%。 |

### query_traces

`query_traces.response.json` 返回本次 PostgreSQL 容器的 `cpuidle` 记录。容器 ID 和火焰图链接以响应文件为准。

```json
{
  "query_status": {"status": "ok"},
  "documents": [{
    "container_id": "<workload.json 中的 container_id>",
    "tracer_name": "cpuidle",
    "tracer_type": "autotracing",
    "tracer_id": "jPPugHBZexM8ftOi",
    "tracer_data": {
      "profile_tool": "profiler",
      "total_percent": 100,
      "total_percent_delta": 68
    },
    "flamegraph_view_url": "<Grafana 火焰图链接>"
  }]
}
```

### Profiling

| 响应文件 | 状态 | 结果 |
| --- | --- | --- |
| `query_profiles.response.json` | `ok` | `profile.sample_count` 为 0，`profile.hotspots` 为 `[]`。 |
| `compare_profiles.response.json` | `ok` | 基线和目标均无 Profile 样本，`comparable` 为 `false`，`differences` 为 `[]`。 |
