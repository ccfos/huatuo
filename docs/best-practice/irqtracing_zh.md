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

`--file-name-line-with-kernel` 只控制主内核。默认值 `0` 只查符号。`1` 补充文件和行号。`2` 再展开可用的 DWARF 内联帧。查询主内核行号需要与运行内核 GNU Build ID 匹配的本地 `vmlinux`。内核模块只查符号。

所有模式下，用户态 C/C++ 都会查询 DWARF 源码行和内联帧。Go 通过 `pclntab` 查询，每个地址最多返回一个源码位置。同一个 ELF 中同时包含 Go 和 C/C++ 代码时，只有超出 Go 函数表范围的地址才查询 DWARF。DWARF 解析仅支持 x86-64 ELF。其他架构仍可查询 Go 源码，其他栈帧保留符号名或地址。用户态缺少函数名时，`ELF` 表示文件中的虚拟地址，`PC` 表示运行时地址。

每个任务最多同时打开 16 个行号读取器。地址解析结果最多缓存 32,768 项，估算上限为 16 MiB。模式 `0` 全部用于用户态。模式 `1` 和 `2` 从中划出 8,192 项和 4 MiB 给主内核。达到对应上限后，新地址仍会解析。

工具按 PID 缓存进程映射。栈中有地址不在任何已缓存映射内时，工具可为该栈补读一次 `/proc/<pid>/maps`。进程启动时间和可执行文件均匹配且缓存有余量时，工具只补充与旧映射不重叠的代码映射。补查若确认进程启动时间或可执行文件已变，本次用户栈只显示原始地址。已有映射在采集期间不刷新。PID 复用、进程执行新程序或地址重映射可能导致用户态符号和行号缺失或指向旧代码。重新采集会读取当前映射。

## 输出

`--output-format` 支持 `collapsed`（默认）、`flamegraph`、`svg`、`tui`、`json`、`stream`。本地输出默认写 stdout；stream 需要 Unix socket 并等待存储确认。本地结果写入指定文件、目录或 `stdout`。使用 `stdout` 时，终端、重定向或日志系统可能保留采集数据。不存在的路径默认作为新文件，以 `/` 结尾则创建目录。`collapsed`
输出可供火焰图工具使用的 folded stack：

标准流别名及 `./stderr` 等同名文件的写法见[观测输出路径](/docs/reference/profiler-cli_zh.md#观测输出路径)。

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

公共采集框架在窗口存在丢样时统一记录警告，包含任务 ID 和各类丢样数量。IRQ 默认将 info 及以上级别的日志写入 stderr。使用 `--log-file` 指定诊断日志文件，`--log-size` 设置轮转阈值，单位为 MiB。日志文件打开失败时，命令在采集开始前报错。

### 远端存储

需要上传标准 profile 和丢样计数时，使用 `stream`，指定 toolstream Unix socket 和唯一任务 ID：

```bash
sudo ./_output/bin/irqtracing \
  --bpf-path ./_output/bpf/irqtracing.o \
  --duration 5 \
  --output-format stream --output-path /var/run/huatuo-toolstream.sock \
  --tracer-task-id d5v5b8m4r3c2f1a0k010
```

### JSON

使用 `--output-format json --output-path irqtracing.json` 可将窗口保存到本地。以下示例节选了一个窗口的字段。`started_unix_nano` 是本次采集的执行开始时间，各窗口共用。`profile.time_nanos` 是当前 IRQ 窗口的开始时间。两者均为 Unix 纳秒时间戳。

```json
{
  "started_unix_nano": 1789999999000000000,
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

配置 Elasticsearch 后可保存 IRQ profile。仅配置 tracing 本地文件存储时，仍可查看
自动追踪事件中的命中规则、选中 CPU、占用率和发布状态。

### 结果与兼容性

自动追踪事件使用 `tracer_name=irqtracing` 和 `tracer_type=autotracing`。
独立 profile 使用 `tracer_type=profiling`，并与事件共用 `tracer_task_id`。
通过 profiling API 按 `irqtracing:irq:count:irq:count` 查询 profile。
[宿主机 IRQ 事件字段](../reference/autotracing_zh.md#宿主机-irq)描述事件内容。
节点与 CLI 的配套升级步骤见[升级远端采集](continuous-profiling_zh.md#升级远端采集)。

### Grafana

在 **HuaTuo AutoTracing Event** 的 **CPU → irqtracing** 分组查看所选区域、节点和时间范围内的
IRQ 自动追踪事件数量（**count**）和趋势（**trend**）。统计包含 profile 发布失败的事件。
通过 API 或命令行手动采集的 profile 可在 profiling API 中查询。

在 **events** 表中，`profile_status` 为 `ready` 时，点击 **Flame graph**
列中的 **Open flame graph**。链接使用事件的 `started_timestamp` 和
`uploaded_timestamp` 打开宿主机火焰图。火焰图权重为栈样本数，profile 中的
`dropped_samples` 非零表示采集存在丢样。

火焰图按 `irq_context` 分为 `[irq_context=source]` 和 `[irq_context=victim]` 两类分组，
分别汇总当前查询中触发来源和被直接抢占任务的栈样本。
两类明细节点使用同一格式，例如 `[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]` 和
`[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]`。
明细按 `comm`、`pid` 和 `irq_vector` 聚合。已知软中断向量显示为名称，未知向量保留编号。
缺少其中任一标签的样本直接归入所属分类根。原始栈帧完整保留，即使名称与分类根或明细组相同。

Grafana 的 **Labels** 栏默认展开可用的 `irq_context`、`comm`、`pid` 和 `irq_vector`，初始值为 **all**。
按 `NET_RX` 筛选时，选择 `irq_vector` 的值 `3`。

### 完成条件

只有 profile 已可查询、发布成功且工具收到守护进程的确认，采集任务才成功。仅结束数据传输、采集失败或断连均不发布任务完成标记。确认响应丢失时结果可能已发布，应按任务 ID 查询确认。实现细节见[Profiling 窗口提交](/docs/development/storage_zh.md#profiling-窗口提交)。

## 通过 API 手动采集

通过 [Profiling API](../reference/profiling-api_zh.md#创建任务) 可手动采集全部 CPU 的 softirq 调用栈，并查询任务和结果。
