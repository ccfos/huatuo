---
title: profiler 命令行参数
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 6
---

本文列出 `profiler` 的参数、默认值和适用范围。构建条件与采集示例见[命令行采集](/docs/best-practice/continuous-profiling_zh.md#命令行采集)，格式选择见[输出格式](/docs/best-practice/continuous-profiling_zh.md#输出格式)。

采集时必须显式传入 `--output-format`。使用 `--output-format=tui` 时可省略 `--output-path`，其余格式需要指定输出路径。

## 通用参数

| 参数 | 默认值 | 适用范围 | 说明 |
| --- | --- | --- | --- |
| `--type`, `-t` | 无 | 采集 | 观测类型：`cpu` 或 `memory`，必填 |
| `--language`, `-l` | 无 | 采集 | 目标语言：`c`、`c++`、`go`、`java` 或 `python`，必填 |
| `--pid`, `-p` | 无 | 采集 | 目标 PID；Java、Python 可使用逗号分隔多个 PID，原生采集最多一个 PID |
| `--container-id` | 无 | 采集 | 目标容器 ID；原生 CPU 采集可与 `--pid`（宿主机 PID）组合，两个过滤条件同时生效；其他采集类型与 `--pid` 互斥 |
| `--duration`, `-d` | `10` | 采集 | 总采集时长，单位为秒，最小为 1 |
| `--aggr-interval` | `10` | 汇总采集 | 聚合周期，单位为秒，不得大于采集时长 |
| `--freq`, `-F` | `99` | CPU | 每秒采样次数；Java 最大为 1000 |
| `--output-path` | TUI 可省略 | 采集 | 本地文件、目录或 `stdout`，`remote-store` 时为 Unix socket。新目录路径以 `/` 结尾。其他格式需显式指定路径 |
| `--output-format` | 必填 | 采集 | `collapsed`、`flamegraph`、`svg`、`tui`、`json`、`speedscope`、`chrometrace` 或 `remote-store`。`chrometrace` 需要带时间单位的采集 |
| `--tui-open FILE` | 无 | 报告回看 | 打开已保存的终端火焰图报告 |
| `--max-concurrent-procs` | `0` | Java、Python | 并发采集子进程上限；`0` 表示不限制 |
| `--tool-path` | 无 | Java、Python | 外部采集工具统一根目录，必填 |
| `--binary-match-path` | 无 | Java、Python | 按可执行文件路径匹配容器内目标进程 |
| `--task-id` | 空；本地输出时内部生成 | 采集（`remote-store` 必填） | toolstream 和远端存储共用的稳定采集任务 ID |
| `--enable-pprof` | `false` | 采集 | 在 `127.0.0.1:6000` 暴露工具自身的 Go runtime profile |
| `--version-format` | `text` | 版本查询 | `--version` 的输出格式：`text`、`json` 或 `short` |
| `--help`, `-h` | - | 全部 | 显示命令帮助 |
| `--version`, `-v` | - | 全部 | 显示版本与构建信息 |

这些 pprof 接口描述 profiler 进程自身的 Go runtime，不是 `--pid` 指定的目标或 Java/Python 采集子进程。监听范围由所有网卡收紧为 loopback；端口被占用时启动失败。

## 终端火焰图和回看

`--output-format=tui` 在采集完成后打开终端火焰图，需要交互终端。按 `v` 在火焰图、全部帧列表和 Top Table 之间循环。按 `r` 返回当前火焰图的根节点。Top Table 默认按 `Self` 降序，按 `s` 切换到 `Total` 降序。

火焰图默认直接显示调用栈。在火焰图或全部帧列表按 `g`（Group by）设置分组字段。可以从 `cpu`、`comm`、`pid` 中选择，用逗号分隔，Enter 应用。例如输入 `cpu,comm` 会先按 CPU 分组，再在各 CPU 内按任务名分组。回看 IRQ 报告时还可按 `irq_context`、`irq_type` 或 `irq_vector` 分组。缺少所选标签的样本归入对应的 `字段=?` 组。按 Ctrl+U 再按 Enter 可清空分组，按 Esc 可取消编辑。

Top Table 统计整次采集。`Self` 只累加栈叶的权重，`Total` 按函数在调用栈中的每次出现累加权重，包含递归调用。
选中函数后按 Enter，在全部帧列表中定位该函数的调用路径，按 `n` 跳到下一处匹配。

用 `--output-path` 指定保存位置。采集结束后先写入 gob 报告并显示保存路径，再打开查看器。指定文件时覆盖同一目标。符号链接须指向已存在的普通文件，保存时替换目标文件并保留链接。指定目录时自动生成 `profile_*.gob`。省略路径或使用 `stdout`、`-` 时只打开查看器。 如果采集没有可显示的样本，命令会提示并成功退出，查看器不会打开，已有报告会保留。

```sh
profiler --tui-open p.gob
```

在交互终端单独使用 `--tui-open p.gob`，可打开路径 `p.gob` 的报告。回看要求使用 HuaTuo gob 报告，按文件头识别，文件扩展名可任选。查看器会显示已知丢样的原因和数量。旧版报告的采集完整性显示为未知。请只打开来自可信来源的报告。

## 采集参数

原生 on-CPU 和内存采集要求内核支持 `MEMBARRIER_CMD_GLOBAL`（启用 `CONFIG_MEMBARRIER` 且未启用 full dynticks（`NO_HZ_FULL`）模式）。ring 切换依赖该命令在 Linux 4.18 中提供 sched-RCU grace period、在 Linux 5.0 及之后提供统一 RCU grace period；不能替换为 expedited membarrier 命令。RCU stall 可能延迟切换和采集结束。


| 参数 | 默认值 | 适用范围 | 说明 |
| --- | --- | --- | --- |
| `--memory-mode` | 无 | 原生内存、Java 内存 | 内存观测维度；使用 `--type memory` 时必填 |
| `--cpu-list` | 全部 CPU | 原生 CPU | CPU 列表或范围；off-CPU 样本按任务切出时所在 CPU 过滤 |
| `--cpu-mode` | `oncpu` | 原生 CPU | `oncpu` 按频率采样，`offcpu` 归因阻塞与可运行调度延迟 |
| `--result-kind` | `summary` | 原生 on-CPU 可选 `recording` | 选择汇总或录制。录制要求 `remote-store` 和规范的任务 UUID |
| `--with-hardware-pmu` | `false` | 原生 on-CPU | 强制使用硬件 PMU 采样；不可用时失败，不回退软件 CPU clock |
| `--offcpu-phase` | `all` | 原生 off-CPU | 累计 `all`、`blocked` 或 `runqueue` 时间 |
| `--offcpu-min-duration-us` | `1000` | 原生 off-CPU | 丢弃持续时间小于该微秒数的阶段 |
| `--offcpu-stats` | `false` | 原生 off-CPU | 收集 BPF 诊断统计；错误和清理路径会产生额外开销 |
| `--thread-group` | `false` | 原生 | 同时采集目标 PID 所在线程组中的其他线程 |
| `--physical-memory-probability` | `100` | 原生物理内存 | 物理内存事件采样概率，范围为 1～100 |
| `--log-bpf-debug` | `false` | 原生 | 输出 BPF 调试事件，常规采集不建议启用 |

硬件 PMU 事件或采样不受支持时，命令退出码为 `1`，标准错误以 `Error: hardware_pmu_unavailable:` 标识该错误；权限及其他启动错误不使用此标识。

`--cpu-list` 替代原 `--cpuid`，不保留旧入口。IRQ 工具同样改用 `--cpu-list`，原 `--target-cpu` 已移除；调用脚本与工具需配套升级。

## 原生 on-CPU 采样明细

先配置独立的 [Agent 明细索引](../configuration/huatuo-bamai-configuration_zh.md#61-elasticsearchopensearch)。
在 Agent 所在主机做短时采集时，将 `TASK_ID` 设为本次平台任务的新 UUID，使用带连字符的小写形式。

```sh
profiler --type cpu --language c --cpu-mode oncpu --freq 99 --duration 10 \
  --output-format remote-store --output-path /var/run/huatuo-toolstream.sock \
  --task-id "${TASK_ID}" --result-kind recording
```

录制任务通过一条连接交付带时间戳的命中，不能指定 `--aggr-interval`。省略 `--result-kind` 时沿用原有汇总行为。
队列装不下下一批、超过 64 MiB 或超过 100 万条命中时，录制失败，不发布残缺结果，也不回退到汇总。
采集、清理和发布确认都成功才返回 0。确认丢失时即使返回 1，明细也可能已经发布。
要在平台查看，请用[平台 API](profiling-api_zh.md#从平台发起原生-oncpu-录制)创建任务。单独运行 CLI 不会创建平台 Job。

## 日志参数

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `--log-level` | `error` | `trace`、`debug`、`info`、`warn` 或 `error` |
| `--log-file` | `stdout` | 日志文件路径，或 `stdout` |
| `--log-size` | `100` | 日志轮转大小，单位 MB；`0` 表示不轮转，仅用于文件输出 |
| `--verbose` | `false` | 等价于 `--log-level debug --log-file stdout`，并覆盖显式日志设置 |
