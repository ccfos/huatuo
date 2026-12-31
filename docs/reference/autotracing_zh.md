---
title: 自动追踪字段
type: docs
description:
author: HUATUO Team
date: 2026-01-11
weight: 2
---

本文说明自动追踪记录的字段、单位和示例。适用场景见[自动追踪](/docs/key-feature/autotracing_zh.md)，配置节和参数见[节点配置](/docs/configuration/huatuo-bamai-configuration_zh.md)。下文阈值为内置默认值，配置文件可覆盖。

## 结果

自动追踪事件按已启用的存储配置写入 Elasticsearch 或本地文件。可通过 `tracer_type=autotracing`、`tracer_name`、主机或容器标识及时间范围筛选。下列 JSON 为说明字段结构的示例，并非实测结果。

CPU 示例使用 `perf`。使用 `profiler` 时，事件保留触发指标，profile 独立存入 Elasticsearch，并与事件共用 `tracer_task_id`。存储要求与查看方式见[节点配置](/docs/configuration/huatuo-bamai-configuration_zh.md#7-自动追踪)。

### 公共字段

记录包含以下公共字段；容器字段仅在关联到容器时提供。

| 字段 | 说明 |
| --- | --- |
| `hostname` | 节点主机名 |
| `region` | 节点所属区域 |
| `uploaded_timestamp` | 数据上传时间 |
| `container_id` | 容器 ID |
| `container_hostname` | 容器主机名 |
| `container_namespace` | 容器的 Kubernetes 命名空间 |
| `container_type` | 容器类型 |
| `container_qos` | 容器 QoS 级别 |
| `tracer_name` | 事件名称（如 `cpusys`、`memburst` 等） |
| `tracer_task_id` | 触发记录及其所有 profile 窗口共用的采集任务 ID |
| `tracer_id` | 记录 ID。主触发记录取任务 ID，每个 profile 窗口单独生成 |
| `started_timestamp` | 开始追踪的时间 |
| `tracer_type` | 观测类型，自动追踪记录固定为 `autotracing` |
| `tracer_data` | 特定事件私有数据（详见各事件说明） |

### 宿主机 CPU

追踪器：`cpusys`。通过 `AutoTracing.CPUSys.ToolName` 选择 `perf`（默认）或 `profiler`。

周期性读取 `/proc/stat`，检测宿主机 system、user（`user + nice`）和总执行 CPU（`user + nice + system + irq + softirq`）突增，包含容器工作。任一组使用率及其增量同时严格超过阈值时触发采样。默认使用率／增量阈值分别为 system 45%／20 个百分点、user 75%／45 个百分点、total 90%／55 个百分点。

三组共用一次采集和默认 30 分钟冷却。阈值在 CPUSys 下独立配置，不与 CPUIdle 共用，见[配置参考](../configuration/huatuo-bamai-configuration_zh.md)。事件保留原 system 字段，并增加对应的 `user_percent*`、`total_percent*` 字段；零值新增字段省略。

示例（省略部分公共字段）：

```json
{
    "tracer_name": "cpusys",
    "tracer_data": {
        "system_percent": 52,
        "system_percent_threshold": 45,
        "system_percent_delta": 25,
        "system_percent_delta_threshold": 20,
        "flamedata": [
            {"level": 0, "value": 1000, "self": 0, "label": "all"},
            {"level": 1, "value": 350, "self": 350, "label": "do_syscall_64"}
        ]
    }
}
```

| 字段 | 说明 |
| --- | --- |
| `system_percent` | 触发时宿主机 CPU 系统态占用率（%） |
| `system_percent_threshold` | 系统态占用率触发阈值（%） |
| `system_percent_delta` | 相邻两次采样的系统态占用率增量（百分点） |
| `system_percent_delta_threshold` | 系统态增量触发阈值（百分点） |
| `profile_tool` | 本次采集工具，取值为 `perf` 或 `profiler`。历史记录可能省略该字段。 |
| `flamedata` | `perf`：火焰图帧列表，帧字段见下文；`profiler`：`null`，通过事件的 `tracer_task_id` 查询独立存储的 profile |
| `flamedata.level` | 调用栈层级深度 |
| `flamedata.value` | 该帧（含子帧）的采样计数 |
| `flamedata.self` | 该帧自身（不含子帧）的采样计数 |
| `flamedata.label` | 函数或进程名称标签 |

### 容器 CPU

追踪器：`cpuidle`。通过 `AutoTracing.CPUIdle.ToolName` 选择 `perf`（默认）或 `profiler`。

周期性读取容器 cgroup CPU 统计。用户态、系统态或总占用率中的任一项同时超过占用率阈值和相邻采样增量阈值时，触发容器级 CPU 采样。

同一容器默认冷却 30 分钟，目标范围由 `AutoTracing.CPUIdle.Filter` 控制。内置默认阈值如下：

| 指标 | 占用率阈值 | 增量阈值 |
| --- | --- | --- |
| 用户态 | 75% | 45 个百分点 |
| 系统态 | 45% | 20 个百分点 |
| 总占用率 | 90% | 55 个百分点 |

示例（省略部分公共字段）：

```json
{
    "tracer_name": "cpuidle",
    "tracer_data": {
        "user_percent": 80,
        "user_percent_threshold": 75,
        "user_percent_delta": 48,
        "user_percent_delta_threshold": 45,
        "system_percent": 12,
        "system_percent_threshold": 45,
        "system_percent_delta": 5,
        "system_percent_delta_threshold": 20,
        "total_percent": 92,
        "total_percent_threshold": 90,
        "total_percent_delta": 53,
        "total_percent_delta_threshold": 55,
        "flamedata": [
            {"level": 0, "value": 1000, "self": 0, "label": "all"},
            {"level": 1, "value": 800, "self": 800, "label": "java/com.example.App.main"}
        ]
    }
}
```

| 字段 | 说明 |
| --- | --- |
| `user_percent` / `user_percent_threshold` | 触发时容器 CPU 用户态占用率（%）及其阈值 |
| `user_percent_delta` / `user_percent_delta_threshold` | 用户态占用率增量（百分点）及其阈值 |
| `system_percent` / `system_percent_threshold` | 触发时容器 CPU 系统态占用率（%）及其阈值 |
| `system_percent_delta` / `system_percent_delta_threshold` | 系统态占用率增量（百分点）及其阈值 |
| `total_percent` / `total_percent_threshold` | 触发时容器 CPU 总占用率（%）及其阈值 |
| `total_percent_delta` / `total_percent_delta_threshold` | 总占用率增量（百分点）及其阈值 |
| `profile_tool` | 本次采集工具，取值为 `perf` 或 `profiler`。历史记录可能省略该字段。 |
| `flamedata` | `perf`：容器火焰图帧列表，帧字段同 `cpusys`；`profiler`：`null`，通过事件的 `tracer_task_id` 查询独立存储的 profile |

### 容器 D 状态负载

追踪器：`dload`。

常规模式通过 cgroup v1 的 netlink 接口读取容器内进程状态，计算不可中断（D 状态）进程负载的指数加权移动平均值（EMA）。EMA 超过阈值（默认 5）时触发，同一容器默认冷却 30 分钟。

结果包含容器及宿主机 D 状态进程的内核栈，通过 `AutoTracing.IssuesList` 标记已知问题。

在 cgroup v2 上开启 `EnableDebug` 后，dload 按 `Interval` 尝试采集一个容器及宿主机各状态任务的栈。调试事件省略 `nr_sleeping`、`nr_running`、`nr_stopped`、`nr_uninterruptible`、`nr_iowait`、`load_avg` 和 `dload_avg`。

cgroup v1 事件示例（省略部分公共字段）：

```json
{
    "tracer_name": "dload",
    "tracer_type": "autotracing",
    "tracer_task_id": "d5v5b8m4r3c2f1a0k010",
    "tracer_id": "d5v5b8m4r3c2f1a0k010",
    "tracer_data": {
        "threshold": 5,
        "nr_sleeping": 120,
        "nr_running": 4,
        "nr_stopped": 0,
        "nr_uninterruptible": 8,
        "nr_iowait": 3,
        "load_avg": 7.23,
        "dload_avg": 6.81,
        "known_issue": "",
        "profile_type": "dload:tasks:count:tasks:count",
        "profile_status": "ready",
        "task_stacks": [{
            "scope": "container",
            "tid": 12345,
            "comm": "java",
            "stack": [
                [{"name": "[<0>] io_schedule+0x18/0x40"}],
                [{"name": "[<0>] ext4_file_write_iter+0x22/0x90"}]
            ]
        }]
    }
}
```

| 字段 | 说明 |
| --- | --- |
| `threshold` | D 状态负载 EMA 触发阈值 |
| `nr_sleeping` | 容器内睡眠状态进程数 |
| `nr_running` | 容器内运行状态进程数 |
| `nr_stopped` | 容器内停止状态进程数 |
| `nr_uninterruptible` | 容器内不可中断（D 状态）进程数 |
| `nr_iowait` | 容器内 I/O 等待状态进程数 |
| `load_avg` | 触发时容器负载均值 |
| `dload_avg` | 触发时容器 D 状态负载 EMA 值 |
| `known_issue` | 命中的已知问题描述（为空表示未命中） |
| `task_stacks` | 按线程记录采集范围（`container` 或 `host`）、TID、名称和叶帧在前的内核栈。每个非空栈行对应一个单帧组。超出解析限制时用 `raw_stack` 保留原文。旧事件使用文本字段 `stack`。 |

dload 事件和火焰图使用同一次采集的调用栈，并共享事件的 `tracer_task_id`。分组中的 `container` 使用容器主机名，依次回退到容器名和容器 ID。名为 `host` 的容器显示为 `host (container)`。

设置 `AutoTracing.Dload.EnableProfiling = true` 并配置 Elasticsearch 后，dload 可以发布火焰图快照。在 **HuaTuo AutoTracing Event** 大盘中，找到 **CPU → loadavg → details**，点击第一列 **Flame graph** 的链接可打开 **HuaTuo Continuous Profiling**。只有成功发布快照的事件才有链接。Grafana 通过 huatuo-apiserver 使用事件的 `started_timestamp` 和 `uploaded_timestamp` 生成链接，链接使用 `huatuo-apiserver` 数据源，火焰图使用 Pyroscope 数据源。

| 字段 | 说明 |
| --- | --- |
| `profile_type` | `dload:tasks:count:tasks:count` |
| `profile_status` | `ready` 已确认发布，`empty` 无可用栈，`disabled` 未开启快照发布或未启用 profiling 存储，`failed` 未确认发布 |
| `profile_error` | `failed` 时提供失败阶段和排查方向 |

火焰图在 `total` 下按采集范围分组，例如 `[stack_scope=container,container=redis-cache-0]` 和
`[stack_scope=host]`。各范围下的 `[comm=worker,pid=1234]` 表示采样任务的名称和宿主机进程 ID（TGID）。
标签 `comm` 取自 `/proc/<tid>/comm`，同一进程的线程可以有不同的名称。事件详情中的 `tid` 表示读取栈时使用的任务 ID，`comm` 可能显示更长的可执行文件名。

顶部 **Scope** 保持为 `container`，在 **Labels** 中可单独或组合筛选 `stack_scope`、`comm` 和 `pid`。
`stack_scope` 选 **all** 可同时查看两个采集范围。升级后采集的 profile 才有进程标签。
未筛选 `pid` 时，缺少 `pid` 的样本也可计入总数。选择具体 PID 后，总数仅包含匹配的样本。`comm` 同理。
仅有 `stack_scope` 的历史样本保留采集范围分支，缺少该标签的样本保留原始路径。

火焰图宽度按有效栈记录计数。容器侧从 cgroup 的任务列表读取，宿主机侧遍历进程，可能遗漏非主线程。宿主机侧也可能采到目标容器的进程，因此合并计数是两组栈记录数之和。

### 宿主机 IRQ

追踪器 `irqtracing` 从 `/proc/stat` 检测宿主机 CPU 的硬中断与软中断占用率突增或持续高位。事件记录触发原因，独立的 profile 记录栈样本，两者共用 `tracer_task_id`。在 **HuaTuo AutoTracing Event** 大盘中，找到 **CPU → irqtracing → IRQ autotracing details**，查看触发 CPU 的占用率。采集结果发布后可点击火焰图链接。

| `tracer_data` 字段 | 说明 |
| --- | --- |
| `mode` | 本次触发类型。`spike` 表示突增，`sustained` 表示持续高位 |
| `profile_cpu` | 选中剖析的 CPU 编号。突增取占用率增量最大的 CPU，持续高位取当前占用率最高的 CPU |
| `profile_should_cpus` | 命中规则的 CPU 及其占用率。`previous_usage` 在突增模式下取上一次采样，在持续高位模式下取窗口首个采样。`current_usage` 取当前采样，两者单位均为百分比。`delta_usage` 为两者的差值，单位为百分点 |
| `irq_percent` | 触发时选中 CPU 的硬中断与软中断占用率，单位为百分比 |
| `irq_sample_interval_secs` | 配置的占用率采样间隔，单位为秒 |
| `irq_percent_delta`、`irq_percent_delta_threshold` | 突增规则的实际增量和增量阈值，单位为百分点 |
| `irq_cpus_threshold` | 突增规则要求同时达标的最少 CPU 数 |
| `irq_percent_threshold`、`irq_sample_threshold` | 持续高位规则的占用率阈值（百分比）及连续达标的最少样本数 |
| `profile_status` | `ready` 表示已确认发布，`failed` 表示采集未确认发布 |

规则专属字段仅在该规则命中时写入。

### 磁盘 I/O

追踪器：`iotracing`。

每 5 秒读取 `/proc/diskstats`。触发条件需连续两个采样周期成立：非 NVMe 设备检查利用率；NVMe 设备要求利用率和读、写吞吐率之一同时超阈值；各设备也会独立检查读、写平均等待时间。采集结果包含进程及文件 I/O 速率、I/O 调度等待栈。

自动 I/O 诊断至少需要一个可写的追踪存储后端。节点收到本次快照且所有已配置的后端确认写入后，采集才算成功。使用 Elasticsearch 时，写入确认还会等待快照可查询。

文件 IO 剖析与原诊断一起启动。BPF 加载或挂载失败时，本次追踪终止。采集范围为 ext4 和 XFS 的同步文件读写。每个线程按 CPU cgroup 和读写方向独立采栈。首次成功调用时采栈，默认每隔 100 次成功调用刷新一次。读到文件末尾返回 0 也计一次，读取量为 0 字节。两次采样之间复用该线程上次采到的栈，火焰图仍按进程展示。各栈的读写量和平均延时为近似值。

直接运行 `iotracing` 时，可通过 `--enable-pprof`（默认关闭）在 `http://127.0.0.1:6000/debug/pprof/` 提供 profile；若地址已被占用，命令启动失败。这些 profile 仅反映 `iotracing` 进程自身的 Go runtime，不包含 `huatuo-bamai` 或执行磁盘 I/O 的业务进程。自动追踪不会开启此选项。

内核栈默认使用 `--file-name-line-with-kernel 0`，保留符号名。`iotracing` 的文本输出在所有模式下都只显示进程和文件 I/O 表格。使用 `--output-format json` 查看等待栈。通过 toolstream 上报的事件也包含等待栈。使用 `--file-name-line-with-kernel 1` 查询主内核的源码文件和行号，使用 `--file-name-line-with-kernel 2` 同时展开可用的内联帧。自动采集时将 `AutoTracing.IOTracing.KernelLineMode` 设置为对应数值。主内核源码查询仅支持 x86-64 内核，且需要 GNU Build ID 匹配的本地 `vmlinux`。其他架构或查不到源码时保留符号名或原始地址。

独立运行时，首次按 Ctrl+C 可提前结束采集并输出结果。收到 `SIGTERM` 时取消采集。默认在当前目录生成 `flamegraph_*.svg`，字节数和平均延时各一张图，图内按 `direction` 区分读写。仅导出有正值的图。仅读到 EOF 时保留延时图，跳过字节图。`--output-format json` 仅输出原诊断，剖析告警写入标准错误。使用 `--no-io-profile-svg` 仅采集原诊断，关闭文件 IO 剖析及 SVG 导出。可加 `--io-stack-mode io_count --io-stack-period 200` 按次数采栈，或加 `--io-stack-mode io_time --io-stack-period 0.001` 按时间采栈（单位为秒）。

示例（省略部分公共字段）：

```json
{
    "tracer_name": "iotracing",
    "tracer_data": {
        "reason_snapshot": {
            "type": "ioutil",
            "device": "sda",
            "major_num": 8,
            "minor_num": 0,
            "iostatus": {
                "read_bps": 125829120,
                "read_iops": 450,
                "read_await": 12,
                "write_bps": 2202009600,
                "write_iops": 890,
                "write_await": 145,
                "io_util": 95,
                "queue_size": 32
            }
        },
        "process_file_io_stats": [
            {
                "pid": 12345,
                "comm": "java",
                "container_hostname": "app-pod-xxx",
                "total_fs_read_bps": 0,
                "total_fs_write_bps": 52428800,
                "total_disk_read_bps": 0,
                "total_disk_write_bps": 49152000,
                "total_files": [
                    {
                        "path": "/data/logs/app.log",
                        "dev_name": "sda",
                        "fs_write_bps": 52428800,
                        "disk_write_bps": 49152000
                    }
                ],
                "total_file_count": 1
            }
        ],
        "io_schedule_timeout_stacks": [
            {
                "pid": 12345,
                "tid": 12346,
                "cpu": 2,
                "comm": "java",
                "container_hostname": "app-pod-xxx",
                "schedule_latency_us": 250000,
                "stack": [
                    [{"name": "io_schedule/+24 [kernel]"}],
                    [{"name": "ext4_file_write_iter/+672 [kernel]"}]
                ]
            }
        ]
    }
}
```

| 字段 | 说明 |
| --- | --- |
| `reason_snapshot` | 触发原因、设备及当时的磁盘指标；`type` 为 `ioutil`、`read_bps`、`write_bps`、`read_await` 或 `write_await` |
| `reason_snapshot.iostatus` | `*_bps` 为字节/秒，`*_iops` 为次/秒，`*_await` 为毫秒，`io_util` 为百分比，`queue_size` 为平均队列深度 |
| `process_file_io_stats` | 按进程汇总采集窗口内的文件 I/O，包含 PID、进程名和容器主机名 |
| `total_fs_read_bps` / `total_fs_write_bps` | 文件系统读、写速率（字节/秒） |
| `total_disk_read_bps` / `total_disk_write_bps` | 磁盘读、写速率（字节/秒） |
| `total_files` / `total_file_count` | 采集窗口内访问的文件明细子集及未截断的文件总数；文件明细中的 `*_bps` 为字节/秒，`*_us` 为微秒 |
| `io_schedule_timeout_stacks` | I/O 调度等待事件，包含 PID、TID、CPU、进程名和容器主机名 |
| `schedule_latency_us` | I/O 调度等待时长（微秒） |
| `stack` | 每个采样地址对应一组帧，内联帧从内向外排列，最后一帧的 `name` 为物理函数名或地址。无源码时只保留 `name`，无采样地址时省略整个字段。 |
| `profile_status` | `ready` 表示文件 IO 剖析结果已发布，可通过同一 `tracer_task_id` 查询。没有样本时只保存原诊断。 |
| `io_profile_error` | 采集或发布告警。栈表冲突、栈表或线程采样表满时，受影响的 IO 仍计入未知栈。聚合表满后，已有分组继续累计，无法新建分组的调用只记录丢失次数。 |

在持续剖析大盘选择 `bytes` 查看读写量、`operations` 查看调用次数、`duration` 查看平均延时（纳秒/次）。相同栈和标签的样本先合并累计耗时和次数，再相除。父节点宽度为各栈均值之和。整机视图包含容器和其他进程，可用 `direction` 筛选读（`read`）或写（`write`）。

无法匹配容器的样本归入 `other`。容器元数据或 cgroup 标识查询失败时，记录调试日志。

`stack` 的类型从字符串数组改为按采样地址分组的二维帧数组。请同步升级 `iotracing` 和 `huatuo-bamai`。历史事件仍使用原来的类型。若旧 Elasticsearch 索引将栈映射为文本，请将所有写入方同时切换到新索引。

### 宿主机匿名内存

追踪器：`memburst`。

默认每 10 秒采样一次宿主机匿名内存，填满 60 个采样点的滑动窗口后开始判断。当前匿名内存达到窗口最早值的 2 倍，且占宿主机总内存至少 70% 时触发；默认冷却时间为 30 分钟。

结果按 RSS 降序记录前 N 个进程（默认 10 个），并依次尝试为排名前 `min(N, 3)` 个进程采集运行时快照。Go、HotSpot 和 CPython 使用对应采集器；不支持的运行时返回 `unavailable`，并在可用时保留进程内存计数。采集失败不代表内存使用为零。

每个进程的采集预算为 2 秒，每份快照最多保留 10 条内存对象记录，JSON 上限为 512 KiB。超时为协作式，不能中断正在执行的同步系统调用，因此不保证在 2 秒内返回。

整个 `tracer_data` 上限为 2 MiB，落盘排名最多 1,000 条。超限时先移除排名靠后的快照，再按需裁剪基础排名尾部，并设置 `snapshot_reason`；取消或降级记录也遵循这些限制。

示例（省略部分公共字段）：

```json
{
    "tracer_name": "memburst",
    "tracer_data": {
        "top_memory_usage": [
            {
                "PID": 3456,
                "ProcessName": "go-service",
                "MemSize": 268435456
            }
        ],
        "process_snapshots": [
            {
                "pid": 3456,
                "process_name": "go-service",
                "language": "go",
                "snapshot": {
                    "runtime_version": "go1.24.0",
                    "status": "complete",
                    "duration_ms": 25,
                    "entries": [
                        {
                            "kind": "inuse_space_objects",
                            "name": "main.allocate",
                            "bytes": 1048576,
                            "objects": 16,
                            "stack": [
                                "main.allocate fixture.go:42"
                            ]
                        }
                    ]
                },
                "process_memory": {
                    "status": "complete",
                    "rss_bytes": 268435456,
                    "rss_anon_bytes": 260046848
                }
            }
        ]
    }
}
```

| 字段 | 说明 |
| --- | --- |
| `top_memory_usage` | 按 RSS 降序排列的进程列表 |
| `top_memory_usage.PID` | 进程 PID |
| `top_memory_usage.ProcessName` | 进程名称 |
| `top_memory_usage.MemSize` | 进程 RSS（字节） |
| `process_snapshots` | 可选，按排名顺序记录进程快照；每项包含 `pid`、`process_name`、`language`、`snapshot` 和可选的 `process_memory` |
| `snapshot_reason` | 可选，说明取消、队列满或整体事件裁剪；单进程失败原因见 `snapshot.status_reason` |

`snapshot` 字段：

| 字段 | 说明 |
| --- | --- |
| `runtime_version` | 可选，目标运行时版本 |
| `status` / `status_reason` | 状态及可选的原因说明；状态为 `complete`、`partial`、`unavailable` 或 `failed` |
| `duration_ms` | 采集耗时（毫秒） |
| `output_truncated` | 可选，表示快照输出被裁剪 |
| `entries` | 可选，内存对象排序条目列表 |
| `entries.kind` / `entries.name` | 条目类型和名称，含义取决于运行时 |
| `entries.bytes` / `entries.objects` | 条目内存量（字节）和对象数 |
| `entries.average_bytes` / `entries.stack` | 可选，平均对象大小（字节）和调用栈 |

`process_memory` 是与语言无关的进程内存计数，使用 `status` 和可选的 `status_reason` 表示可用性。以下字段均为可选，缺失表示不可用，不表示零：

| 字段 | 含义（单位：字节） |
| --- | --- |
| `virtual_bytes` / `rss_bytes` | 虚拟内存 / RSS |
| `rss_anon_bytes` / `rss_file_bytes` / `rss_shmem_bytes` | RSS 中的匿名页 / 文件页 / 共享内存 |
| `swap_bytes` / `page_table_bytes` | 交换空间 / 页表内存 |
