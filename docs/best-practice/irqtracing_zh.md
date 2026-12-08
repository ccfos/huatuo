---
title: IRQ 追踪
type: docs
description: ""
author: HUATUO Team
date: 2026-09-24
weight: 6
---

`irqtracing` 采集全部或指定 CPU 上的 softirq 调用栈并生成火焰图。`source` 表示触发 softirq 的来源，`victim` 表示被 softirq 直接抢占的任务；由 ksoftirqd 处理时，ksoftirqd 是执行者，不记录为 victim。

工具可独立输出本地结果，也由 `huatuo-bamai` 的 `AutoTracing.IRQTracing` 调用。本地输出无需存储后端或配置文件。

## 构建

常规项目构建会自动发现 `cmd/irqtracing` 并编译 `bpf/irqtracing.c`：

```bash
make build
```

命令输出到 `_output/bin/irqtracing`，BPF 对象输出到 `_output/bpf/irqtracing.o`；运行时通过 `--bpf-path` 指定普通文件形式的 BPF 对象。

## 运行

```bash
sudo ./_output/bin/irqtracing \
  --bpf-path ./_output/bpf/irqtracing.o \
  --duration 5 \
  --output-format collapsed --output-path irqtracing.folded
```

`--cpu-list` 可选，省略或为空时跟踪全部 CPU。当前只支持单个 CPU，例如 `--cpu-list 1`；列表或范围解析后包含多个 CPU 时返回不支持错误。工具只挂载 `irq/softirq_raise` / `irq/softirq_entry` tracepoint；全量模式聚合所有 CPU 的 source 和直接被抢占的 victim，指定单个 CPU 时只保留该 CPU 的数据。两种模式都采集 `--duration` 秒（默认 3）。

`--max-events-per-second-per-cpu N` 可选，用于限制每个被跟踪 CPU 每秒采集的 source 和 victim 栈样本总数。省略该参数或设置为 `0` 时不限速；启用时 `N` 必须在 2 到 8589934590 之间。每 CPU 额度在 `softirq_raise` 和 `softirq_entry` 之间尽量均分；奇数额度多出的一个样本分给 raise。全 CPU 模式下，系统总额度随被跟踪 CPU 数量增长。

## 输出

必须显式指定 `--output-format`，支持 `collapsed`（帮助中显示的默认值）、`flamegraph`、`svg`、`tui`、`json`、`remote-store`。只有 `tui` 可省略 `--output-path`。本地结果写入指定文件、目录或 `stdout`。使用 `stdout` 时，终端、重定向或日志系统可能保留采集数据。不存在的路径默认作为新文件，以 `/` 结尾则创建目录。`collapsed`
输出可供火焰图工具使用的 folded stack：

```text
source;source[raiser,NET_RX];raise_softirq_[k] 12
victim;victim[worker(123),NET_RX];work 4
```

在交互终端使用 `--output-format tui`，可在采集结束后浏览所有采集到的调用栈。默认合并相同调用栈的权重。按 `g` 可按 `irq_context`、`irq_type` 或 `irq_vector` 分组。实时查看和报告回看均会提示已知的丢样原因和数量。省略 `--output-path` 时仅在终端查看，指定本地文件或目录会在打开查看器前保存 gob 报告并显示路径，可在交互终端用 `irqtracing --tui-open FILE` 或 `profiler --tui-open FILE` 回看。 如果采集没有可显示的样本，命令会提示并成功退出，查看器不会打开，已有报告会保留。

使用 `--output-format flamegraph` 或 `--output-format svg` 可直接输出 SVG 火焰图：

```bash
sudo ./_output/bin/irqtracing \
  --bpf-path ./_output/bpf/irqtracing.o \
  --duration 5 \
  --output-format flamegraph --output-path irqtracing.svg
```

公共采集框架在窗口存在丢样时统一记录警告，包含任务 ID 和各类丢样数量。IRQ 的 warning 及以上日志写入 stderr，采集结果写入指定目标；诊断日志写入失败不会阻止数据导出。

### 远端存储

需要上传标准 profile 和丢样计数时，使用 `remote-store`，指定 toolstream Unix socket 和唯一任务 ID：

```bash
sudo ./_output/bin/irqtracing \
  --bpf-path ./_output/bpf/irqtracing.o \
  --duration 5 \
  --output-format remote-store --output-path /var/run/huatuo-toolstream.sock \
  --task-id irq-demo-1
```

### JSON

使用 `--output-format json --output-path irqtracing.json` 可将相同的窗口数据保存到本地。JSON 内容：

```json
{
  "profile_type": "irqtracing:irq:count:irq:count",
  "profile": {
    "time_nanos": 1790000000000000000,
    "duration_nanos": 3000000000,
    "sample_type": [{"type": 1, "unit": 2}],
    "string_table": ["", "irq", "count"]
  },
  "dropped_samples": {"collection": 1234}
}
```

`profile` 为 pprof 格式，样本包含以下标签：

| 标签 | 含义 |
| --- | --- |
| `irq_type` | 当前为 `softirq`；`hardirq` 保留用于未来硬件中断采集 |
| `irq_vector` | 当前为 softirq 向量编号，使用无前导零的十进制字符串 |
| `irq_context` | `source` 为 raise 时的上下文；`victim` 为直接被抢占任务的上下文 |
| `cpu` | 采样所在宿主机逻辑 CPU 编号 |
| `pid`、`comm` | 采样时的进程 ID（TGID）和当前任务名；source 不代表业务来源进程归属 |

展示时仅对 `irq_type=softirq` 将 `irq_vector` 映射为 NET_RX 等名称；存储和查询仍使用编号。
内核栈帧带 `_[k]` 后缀。

`dropped_samples.collection` 合计限速和 counts map 写入失败的丢样数，不区分原因。
非零表示结果不完整；读取计数器失败则采集失败。零值可省略。
`aggregation_queue` 仅用于兼容历史数据。

## 工具自身的 Go runtime profile

`--enable-pprof` 默认 false，表示关闭。启用后监听 `127.0.0.1:6000`，端口被占用时启动失败。这里采集的是 irqtracing 进程自身，不是 IRQ/softIRQ 栈，也不是 huatuo-bamai。采集期间须保持工具运行。

## 由 huatuo-bamai 调用

守护进程的 `AutoTracing.IRQTracing` tracer 在其规则检测到某个 CPU 出现 irq/softirq 突增或持续高利用率时，会调用守护进程可执行文件旁的 `irqtracing` 二进制（`CoreBinDir` 由守护进程自身路径推导；源码构建树中即 `_output/bin/irqtracing`）。

调用时传入 `--bpf-path <CoreBpfDir>/irqtracing.o`、`--cpu-list <cpu>`、`--duration <RunTracingToolTimeout>` 和 `--max-events-per-second-per-cpu <MaxEventsPerSecond>`。`MaxEventsPerSecond` 默认是 1000，因此 raise 和 entry 默认各限制为 500/s。

该路径要求配置 Elasticsearch，仅配置 tracing 本地文件存储不足以保存 IRQ profile。触发规则及命中 CPU 利用率保留在守护进程日志中。

### 结果与兼容性

IRQ 结果写入 profiling 存储的 `profile_data`，`tracer_name=irqtracing`、`tracer_type=profiling`，可通过 profiling API 按 `irqtracing:irq:count:irq:count` 查询。历史 tracing 文档继续通过原 tracing 查询读取，不改写历史数据。旧 `flamedata`/`nmissed` 传输格式已移除，协议版本 3 要求 CLI 与守护进程同时升级。

### Grafana

在自动追踪仪表盘的 **CPU → irqtracing** 区域，可查看所选 Region、节点和时间范围内的
采集数量、趋势与明细。这里统计的是已存储的 profiling 窗口，不是中断次数或触发尝试次数；
通过 API 或命令行上传到同一存储的 IRQ profile 也会显示。

点击明细中的 **profile_id**，打开该任务的宿主机火焰图。链接固定当前记录的 Region、
节点、任务 ID、profile 类型和上传时刻附近的时间范围，并清除上次使用的样本过滤条件。
火焰图权重为栈样本数，不表示中断耗时。**dropped_samples** 非零时表示采集存在丢样；
可在 **_source** 中检查原始记录。

火焰图按 `irq_context` 分为 **source (total)** 和 **victim (total)** 两类根节点，
分别汇总当前查询中触发来源和被直接抢占任务的栈样本。历史 profile 的 `irq` 标签也支持此分组。
两类明细节点分别显示为 `source[comm(pid),NET_RX]` 和 `victim[comm(pid),NET_RX]`。
两类样本均按各自的 PID 分开聚合。已知软中断向量显示为名称，未知向量保留编号。
历史 `softirq_vector` 标签同样支持。缺少 PID 的历史 source 样本按进程名和向量聚合，显示为 `source[comm(?),NET_RX]`。
缺少进程名、向量或 victim PID 时保留分类根。原始栈帧完整保留，即使名称与分类根或明细组相同。
历史 profile 若已包含展示节点，这些节点也会保留在新增分组下方。

Grafana 的 **Labels** 栏默认展开可用的 `irq_context`、`comm`、`irq_vector` 和 `pid`，初始值为 **all**。
按 `NET_RX` 筛选时，选择 `irq_vector` 的值 `3`。若旧数据只有 `softirq_vector`，通过 **+** 选择 `softirq_vector=3`。
旧数据中的 `irq` 也可通过 **+** 筛选。

### 完成条件

只有 profile 已可查询、发布成功且工具收到守护进程的确认，采集任务才成功。仅结束数据传输、采集失败或断连均不发布任务完成标记。确认响应丢失时结果可能已发布，应按任务 ID 查询确认。实现细节见[Profiling 窗口提交](/docs/development/storage_zh.md#profiling-窗口提交)。

## 通过 API 手动采集

通过 [Profiling API](../reference/profiling-api_zh.md#创建任务) 可手动采集全部 CPU 的 softirq 调用栈，并查询任务和结果。
