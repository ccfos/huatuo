---
title: 指标参考
type: docs
description:
author: HUATUO Team
date: 2026-01-11
weight: 1
---

本文列出指标名称、单位、标签、来源及统计口径。功能与排查场景见[内核全景观测](/docs/key-feature/kernel-wide-insight_zh.md)。

[完整 HELP 清单](metrics_help.csv)列出固定指标、已知动态字段和 Go/process 指标的英文 HELP、中文释义、单位、范围及内核参考链接。动态字段随内核和驱动变化；Go/process 条目对应 Linux、Go 1.26.4。单位标为 `kernel-defined`、`driver-defined` 或 `device-defined` 时，保留来源的原始数值，不推定换算关系。HELP 中的单位说明不会自动填充 Prometheus 元数据的独立 `unit` 字段。

## 阅读说明

本文按 CPU、内存、网络、I/O、系统事件和 GPU 分类说明常用指标，供查询和排障时参考。实际输出取决于内核接口、设备驱动、采集器开关和过滤配置，完整指标以节点的 `/metrics` 输出为准。启用方式见[节点配置](/docs/configuration/huatuo-bamai-configuration_zh.md)。

- **名称**：表格统一省略 `huatuo_bamai_` 前缀。例如，`cpu_util_total` 的完整名称为 `huatuo_bamai_cpu_util_total`。
- **标签**：业务采集器指标带有 `hostname`、`region`；容器指标另带 `container_id`、`container_hostname`、`container_namespace`、`container_qos`、`container_name`、`container_type`。表格仅列附加标签，`—` 表示无附加标签。
- **计数与单位**：计数值表示事件或对象数量，不等于延迟值。累计 Counter 可用 `rate()` 或 `increase()` 分析变化；部分内核累计统计以 Gauge 导出，需结合字段语义判断，不能仅凭类型或名称推断。
- **示例**：下列数值仅用于说明输出格式，不代表诊断阈值。未输出指标不等于指标值为零。

```text
# TYPE huatuo_bamai_runqlat_latency counter
huatuo_bamai_runqlat_latency{hostname="hostname",region="dev",zone="0"} 35100
# TYPE huatuo_bamai_runqlat_container_latency counter
huatuo_bamai_runqlat_container_latency{container_id="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",container_hostname="coredns-855c4dd65d-8v5kg",container_namespace="kube-system",container_qos="burstable",container_name="coredns",container_type="normal",hostname="hostname",region="dev",zone="0"} 226
```

此例分别展示宿主机和容器的调度延迟分桶计数，`zone` 的范围见下文。

## 公共标签

这些字段与 Elasticsearch 文档的公共字段使用相同名称和取值。节点观测提供 `region`、`hostname`；容器观测另外提供以下六个容器字段。

| 字段 | 含义 |
| --- | --- |
| `region` | Agent 配置的地域 |
| `hostname` | 采集节点的宿主机名称 |
| `container_id` | 完整容器运行时 ID，用于区分容器重建前后的实例 |
| `container_name` | 容器名称 |
| `container_hostname` | 容器发现过程取得的主机名；默认实现取 Pod 的 `spec.hostname` 或名称，DaemonSet 取宿主机名称 |
| `container_namespace` | 容器所属编排命名空间；默认实现取 Kubernetes Pod 命名空间 |
| `container_type` | 容器分类，例如 `normal`、`sidecar`、`daemonSet` |
| `container_qos` | 容器 QoS，例如 `guaranteed`、`burstable`、`besteffort` |

名称、主机名和命名空间用于描述和过滤，不能代替 `container_id` 作为容器实例身份。宿主机观测省略容器字段；容器描述属性无法取得时，指标中的空值和文档中缺失的字段均表示未知。公共字段由观测目标元数据提供，额外业务标签不能覆盖它们。

## 构建信息

`huatuo_bamai_build_info` 和 `huatuo_apiserver_build_info` 是值恒为 `1` 的
Gauge，分别表示 bamai 和 apiserver 当前运行的构建。两者由各自程序的
`/metrics` 暴露，构建信息与该程序的 `/version` 一致。它们包含既有公共标签
`hostname`、`region`（apiserver 中为空），以及以下构建标签：

| 标签 | 含义 |
| --- | --- |
| `name` | 程序名称，与 `/version` 中的 `name` 一致 |
| `version` | 程序发布版本，与 `/version` 中的 `version` 一致 |
| `git_commit` | 构建的 Git 标识，与 `/version` 中的 `git_commit` 一致；不保证是完整 SHA |
| `git_tree_state` | 构建时的工作区状态：`clean`、`dirty` 或 `unknown` |
| `build_time` | `/version` 中的时间戳：优先使用注入的构建时间，缺失时回退为 VCS 提交时间或 `(devel)` |
| `go_version` | 构建程序所用的 Go 工具链版本 |
| `compiler` | Go 编译器，例如 `gc` |
| `platform` | 操作系统和架构，例如 `linux/amd64` |

未提供发布版本时，`version` 使用 `(devel)`。`git_commit` 优先使用注入值，
其次读取 Go 构建信息中的 VCS 提交标识，两者均不可用时使用 `(devel)`。构建标签只附加到该指标，
业务指标的标签保持不变。Prometheus 抓取后，可通过相同的 `job`、`instance`
将构建信息与业务指标关联；跨集群查询还需纳入实际用于区分目标的集群标签。

## CPU

### 调度延迟

调度延迟指任务进入可运行状态到实际获得 CPU 的等待时间。以下指标为 eBPF 采集的累计 Counter，按 `zone` 分桶：`0` 为 [0, 10) ms，`1` 为 [10, 20) ms，`2` 为 [20, 50) ms，`3` 为 ≥50 ms。

| 指标 | 说明 | 单位 | 范围 | 来源 | 附加标签 |
| --- | --- | --- | --- | --- | --- |
| `runqlat_container_latency` | 任务从就绪至运行的累计观测次数；zone 0/1/2/3 对应 [0,10)/[10,20)/[20,50)/[50,+Inf) 毫秒。 | observations | 容器 | eBPF | zone |
| `runqlat_latency` | 任务从就绪至运行的累计观测次数；zone 0/1/2/3 对应 [0,10)/[10,20)/[20,50)/[50,+Inf) 毫秒。 | observations | 宿主机 | eBPF | zone |

### 软中断延迟

统计各 CPU 上软中断从触发到开始处理的等待时间，当前仅输出 `NET_RX`、`NET_TX`。该指标为累计 Counter；`zone`：`0` 为 [0, 10) μs，`1` 为 [10, 100) μs，`2` 为 [100, 1000) μs，`3` 为 ≥1 ms。

| 指标 | 说明 | 单位 | 范围 | 来源 | 附加标签 |
| --- | --- | --- | --- | --- | --- |
| `softirq_latency` | 软中断从触发至执行的累计观测次数；zone 0/1/2/3 对应 [0,10)/[10,100)/[100,1000)/[1000,+Inf) 微秒。 | observations | 宿主机 | eBPF | cpuid, type, zone |

### 利用率

宿主机利用率按在线 CPU 核数归一化，容器利用率按可用 CPU 容量归一化，输出范围为 0–100%。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `cpu_util_sys` | CPU 内核态利用率；采样区间内按可用 CPU 容量归一化，范围 0–100%。 | percent | 宿主机 | — |
| `cpu_util_usr` | CPU 用户态利用率；采样区间内按可用 CPU 容量归一化，范围 0–100%。 | percent | 宿主机 | — |
| `cpu_util_total` | CPU 总利用率；采样区间内按可用 CPU 容量归一化，范围 0–100%。 | percent | 宿主机 | — |
| `cpu_util_container_sys` | CPU 内核态利用率；采样区间内按可用 CPU 容量归一化，范围 0–100%。 | percent | 容器 | — |
| `cpu_util_container_usr` | CPU 用户态利用率；采样区间内按可用 CPU 容量归一化，范围 0–100%。 | percent | 容器 | — |
| `cpu_util_container_total` | CPU 总利用率；采样区间内按可用 CPU 容量归一化，范围 0–100%。 | percent | 容器 | — |

### 可用核数

容器可用 CPU 容量取配额折算核数与有效 CPU 集合大小的较小值；未限制配额时使用有效 CPU 集合大小，无法获取有效集合时回退到宿主机在线核数。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `cpu_util_container_cores` | 由 CPU quota、cpuset 和主机 CPU 数量共同限制的容器 CPU 容量，单位核。 | Cores | 容器 | — |

### 限流与争抢

限流统计来自 cgroup CPU 接口，仅输出内核提供的字段。等待占比还要求内核导出 `wait_sum`，并启用 `kernel.sched_schedstats=1`。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `cpu_stat_container_nr_throttled` | cgroup 发生 CPU 限流的累计周期数 | Count | 容器 | — |
| `cpu_stat_container_throttled_time` | cgroup 被限流的累计时间 | nanoseconds | 容器 | — |
| `cpu_stat_container_wait_sum_percent` | 采样区间内，容器运行队列等待时间占等待与 CPU 执行时间之和的百分比，需要启用 schedstats。 | percent | 容器 | — |

等待占比按采集区间计算：`等待时间增量 /（等待时间增量 + CPU 使用时间增量）× 100%`。它描述可调度时间中的等待比例，不是限流时间占比。

参考：

- [CFS 带宽统计](https://docs.kernel.org/scheduler/sched-bwc.html#statistics)
- [cgroup v2 CPU 接口](https://www.kernel.org/doc/html/latest/admin-guide/cgroup-v2.html#cpu-interface-files)

### SchedBlame 争抢

守护进程运行 SchedBlame 时默认输出以下指标，仅覆盖已选目标。指标约每秒更新一次，
不依赖外部争抢告警上报。抓取只读取最近一次评估结果，较慢的抓取可能遗漏短暂峰值。
分母为零时不输出对应指标，有效的零值仍会输出。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `sched_blame_container_external_contention_percent` | 估算的外部 CPU 争抢时间占目标运行时间与外部争抢时间之和的百分比。 | percent | 容器 | — |
| `sched_blame_container_internal_contention_percent` | 估算的内部争抢运行时间占目标运行时间的百分比。 | percent | 容器 | — |

限流单独统计。用 `cpu_stat_container_throttled_time` 的增量除以同一窗口的墙钟时间
（均以纳秒计），得到每墙钟秒内被限流的 CPU 秒数。多个运行队列同时被限流时，结果可以大于 1。

### 突发使用

统计 cgroup 使用突发 CPU 容量的周期数和时间，仅在内核提供对应字段时输出。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `cpu_stat_container_burst_time` | 使用突发 CPU 容量的累计时间 | nanoseconds | 容器 | — |
| `cpu_stat_container_nr_bursts` | 使用突发 CPU 容量的累计周期数 | Count | 容器 | — |

### 负载

宿主机输出 1、5、15 分钟平均负载；容器输出当前可运行和不可中断任务数，两者不是相同时间窗口的统计。

| 指标 | 说明 | 单位 | 范围 | 附加标签 | 备注 |
| --- | --- | --- | --- | --- | --- |
| `loadavg_load1` | 可运行与不可中断睡眠任务数的指数平均，时间常数为 1 分钟。 | Tasks | 宿主机 | — | — |
| `loadavg_load5` | 可运行与不可中断睡眠任务数的指数平均，时间常数为 5 分钟。 | Tasks | 宿主机 | — | — |
| `loadavg_load15` | 可运行与不可中断睡眠任务数的指数平均，时间常数为 15 分钟。 | Tasks | 宿主机 | — | — |
| `loadavg_container_nr_running` | 当前可运行任务数（含正在运行和等待 CPU 的任务） | Count | 容器 | — | 只支持 cgroup v1 |
| `loadavg_container_nr_uninterruptible` | 容器中不可中断任务的数量 | Count | 容器 | — | 只支持 cgroup v1 |

## 内存

### 内存回收

内存回收和规整可能阻塞任务。以下指标分别记录宿主机累计耗时和容器直接回收事件数。

| 指标 | 说明 | 单位 | 范围 | 来源 | 附加标签 |
| --- | --- | --- | --- | --- | --- |
| `memory_free_allocpages_stall` | 宿主机直接回收累计耗时 | milliseconds | 宿主机 | eBPF | — |
| `memory_free_compaction_stall` | 宿主机内存规整累计耗时 | milliseconds | 宿主机 | eBPF | — |
| `memory_reclaim_container_directstall` | 容器直接回收事件次数 | Count | 容器 | eBPF | — |

`memory_others_container_directstall_time`、`memory_others_container_asyncreclaim_time`、`memory_others_container_local_direct_reclaim_time` 依赖滴滴定制内核的 `memory.directstall_stat`、`memory.asynreclaim_stat`、`memory.local_direct_reclaim_time` 接口。

主线及常见发行版内核缺少这些接口时不会输出对应指标，无需额外加载模块。标准内核上的容器直接回收次数可使用 `memory_reclaim_container_directstall` 观测。

### 内存状态

容器字段来自 `memory.stat`，宿主机字段来自 `/proc/vmstat`，均受 `MetricCollector.Vmstat` 过滤规则影响。字段是否存在及其含义取决于内核和 cgroup 版本。

cgroup v1 的 `pgpgin`、`pgpgout` 分别统计内存 charge、uncharge 事件，一次大页 charge 仍计一次；它们不是字节数，也不是宿主机的块设备读写量。`total_` 字段包含子 cgroup。详见[内核内存控制器手册](https://www.kernel.org/doc/html/v6.6/admin-guide/cgroup-v1/memory.html#stat-file)。

**容器内存**

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_vmstat_container_active_file` | 当前活跃文件 LRU 链表中的内存字节数。 | bytes | 容器 | — |
| `memory_vmstat_container_active_anon` | 当前活跃匿名 LRU 链表中的内存字节数。 | bytes | 容器 | — |
| `memory_vmstat_container_inactive_file` | 当前不活跃文件 LRU 链表中的内存字节数。包含 MADV_FREE 匿名页。 | bytes | 容器 | — |
| `memory_vmstat_container_inactive_anon` | 当前不活跃匿名 LRU 链表中的内存字节数。 | bytes | 容器 | — |
| `memory_vmstat_container_file_dirty` | 当前文件缓存脏内存，单位字节。 | bytes | 容器 | — |
| `memory_vmstat_container_file_writeback` | 当前正在回写的文件缓存内存，单位字节。 | bytes | 容器 | — |
| `memory_vmstat_container_dirty` | 当前文件缓存脏内存，单位字节。 | bytes | 容器 | — |
| `memory_vmstat_container_writeback` | 当前正在回写的文件缓存内存，单位字节。 | bytes | 容器 | — |
| `memory_vmstat_container_pgdeactivate` | 累计移至不活跃 LRU 链表的页数。 | pages | 容器 | — |
| `memory_vmstat_container_pgrefill` | LRU 老化与补充过程中检查的累计页数。 | pages | 容器 | — |
| `memory_vmstat_container_pgscan_direct` | direct 累计扫描的页数。 | pages | 容器 | — |
| `memory_vmstat_container_pgscan_kswapd` | kswapd 累计扫描的页数。 | pages | 容器 | — |
| `memory_vmstat_container_pgsteal_direct` | direct 累计回收的页数。 | pages | 容器 | — |
| `memory_vmstat_container_pgsteal_kswapd` | kswapd 累计回收的页数。 | pages | 容器 | — |
| `memory_vmstat_container_unevictable` | 当前不可驱逐内存，单位字节。 | bytes | 容器 | — |

**宿主机内存**

以下名称已包含 `memory_vmstat_` 前缀；底层字段值原样导出，不统一换算为字节。`pgpgin`、`pgpgout` 按内核的 KiB 口径读取，见 [Linux vmstat 实现](https://github.com/torvalds/linux/blob/v6.6/mm/vmstat.c#L1823-L1826)。

**页面状态与 LRU**

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_vmstat_nr_free_pages` | 当前空闲物理内存页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_inactive_anon` | 当前不活跃匿名 LRU 链表中的页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_inactive_file` | 当前不活跃文件 LRU 链表中的页数。包含 MADV_FREE 匿名页。 | pages | 宿主机 | — |
| `memory_vmstat_nr_active_anon` | 当前活跃匿名 LRU 链表中的页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_active_file` | 当前活跃文件 LRU 链表中的页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_unevictable` | 当前不可驱逐内存页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_mlock` | 当前 mlock 锁定内存页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_shmem` | 当前共享内存和 tmpfs 页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_slab_reclaimable` | 当前可回收 slab 内存页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_slab_unreclaimable` | 当前不可回收 slab 内存页数。 | pages | 宿主机 | — |

**脏页与写回**

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_vmstat_nr_dirty` | 当前等待回写的脏内存页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_writeback` | 当前正在回写的内存页数。 | pages | 宿主机 | — |
| `memory_vmstat_nr_dirty_threshold` | 前台脏页回写阈值，单位页。 | pages | 宿主机 | — |
| `memory_vmstat_nr_dirty_background_threshold` | 后台脏页回写阈值，单位页。 | pages | 宿主机 | — |

**缺页与换页**

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_vmstat_pgfault` | 缺页异常累计次数，包括次要和主要缺页。 | events | 宿主机 | — |
| `memory_vmstat_pgmajfault` | 需要 I/O 的主要缺页异常累计次数。 | events | 宿主机 | — |
| `memory_vmstat_pgpgin` | 从块设备读取的数据累计量，单位 KiB。 | KiB | 宿主机 | — |
| `memory_vmstat_pgpgout` | 向块设备写入的数据累计量，单位 KiB。 | KiB | 宿主机 | — |
| `memory_vmstat_pswpin` | 累计换入页数。 | pages | 宿主机 | — |
| `memory_vmstat_pswpout` | 累计换出页数。 | pages | 宿主机 | — |

**回收与扫描**

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_vmstat_pgscan_kswapd` | kswapd 累计扫描的页数。 | pages | 宿主机 | — |
| `memory_vmstat_pgscan_direct` | direct 累计扫描的页数。 | pages | 宿主机 | — |
| `memory_vmstat_pgscan_khugepaged` | khugepaged 累计扫描的页数。 | pages | 宿主机 | — |
| `memory_vmstat_pgsteal_kswapd` | kswapd 累计回收的页数。 | pages | 宿主机 | — |
| `memory_vmstat_pgsteal_direct` | direct 累计回收的页数。 | pages | 宿主机 | — |
| `memory_vmstat_pgsteal_khugepaged` | khugepaged 累计回收的页数。 | pages | 宿主机 | — |

**透明大页（THP）**

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_vmstat_thp_fault_alloc` | 缺页时透明大页分配成功累计次数。 | events | 宿主机 | — |
| `memory_vmstat_thp_fault_fallback` | 透明大页缺页回退到普通页的累计次数。 | events | 宿主机 | — |
| `memory_vmstat_thp_collapse_alloc` | 透明大页合并分配成功累计次数。 | events | 宿主机 | — |
| `memory_vmstat_thp_collapse_alloc_failed` | 透明大页合并分配失败累计次数。 | events | 宿主机 | — |

**NUMA**

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_vmstat_numa_hit` | 在首选 NUMA 节点分配成功的累计页数。 | pages | 宿主机 | — |
| `memory_vmstat_numa_miss` | 在非首选 NUMA 节点分配的累计页数。 | pages | 宿主机 | — |
| `memory_vmstat_numa_foreign` | 原计划在本 NUMA 节点分配、实际在其他节点分配的累计页数。 | pages | 宿主机 | — |
| `memory_vmstat_numa_local` | 在分配任务所在 CPU 的 NUMA 节点分配的累计页数。 | pages | 宿主机 | — |
| `memory_vmstat_numa_other` | 在分配任务所在 CPU 以外的 NUMA 节点分配的累计页数。 | pages | 宿主机 | — |
| `memory_vmstat_numa_pages_migrated` | 自动 NUMA 平衡累计迁移页数。 | pages | 宿主机 | — |

参考：

- [cgroup v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- [cgroup v1 内存控制器](https://docs.kernel.org/admin-guide/cgroup-v1/memory.html)
- [透明大页](https://docs.kernel.org/admin-guide/mm/transhuge.html)

### 内存事件

以下字段来自 `memory.events`，记录回收、内存限制和 OOM 事件。默认包含子 cgroup，cgroup v2 的 `memory_localevents` 挂载选项使其仅统计当前 cgroup。主线内核在 cgroup v2 中提供该接口；滴滴定制内核也可在 cgroup v1 中提供。接口缺失时不输出。各字段的统计条件不同，不能相加作为独立事件总数。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `memory_events_container_low` | 低于 memory.low 保护线仍发生回收的累计次数。 | Count | 容器 | — |
| `memory_events_container_high` | 超过 memory.high 并使任务进入直接回收的累计次数。 | Count | 容器 | — |
| `memory_events_container_max` | 尝试超过 memory.max 的累计次数。 | Count | 容器 | — |
| `memory_events_container_oom` | 内存分配进入 OOM 状态的累计次数，不是被杀进程数。 | Count | 容器 | — |
| `memory_events_container_oom_kill` | 被 OOM killer 杀死的进程累计数。 | Count | 容器 | — |
| `memory_events_container_oom_group_kill` | 整组 OOM kill 累计次数。 | Count | 容器 | — |

### 空闲内存块

展示每个 NUMA 节点、内存区域和阶数的空闲内存块数量。`order=n` 表示每块包含 `2^n` 个连续页面；指标值是块数，不是页面数。

| 指标 | 说明 | 单位 | 范围 | 来源 | 附加标签 |
| --- | --- | --- | --- | --- | --- |
| `memory_buddyinfo_blocks` | 伙伴系统中指定 node、zone、order 的可用连续物理内存块数；每块为 2^order 个页。 | blocks | 宿主机 | procfs | node, order, zone |

<a id="add-container-reclaim-and-compaction-stall-times"></a>

### 容器直接回收与内存规整累计耗时

|指标|意义|单位|对象|取值| 标签 |
|---|---|---|---|---|---|
| memory_free_container_allocpages_stall | 容器任务参与全局直接回收的累计耗时 | milliseconds | 容器 | eBPF | container_hostname, container_id, container_name, container_namespace, container_qos, container_type, hostname, region |
| memory_free_container_compaction_stall | 容器任务参与直接内存规整的累计耗时 | milliseconds | 容器 | eBPF | 同上 |

两项为累计耗时 Gauge，统计全局直接回收与规整中的任务耗时。主机总量包含容器工作；缺失或归属不明确的容器记录不输出。容器采集失败仍保留主机数据，加载依赖容器探针，加载或挂载失败时该采集器不可用。容器重建后对应容器累计值重新开始，主机累计值不受影响；BPF 重载后两者均归零。

<a id="add-a-host-wide-memcg-reclaim-count"></a>

### 主机 memcg 回收累计次数

|指标|意义|单位|对象|取值| 标签 |
|---|---|---|---|---|---|
| memory_reclaim_directstall | 整台主机 memcg 限额回收累计次数 | count | 物理机 | eBPF | host, region |

该 Gauge 统计全机 memcg 回收次数，排除 kswapd，不是全局回收次数或耗时。主机总量包含容器活动，不能与容器计数相加；BPF 重载后归零。

## 网络

### TCP 内存

记录 TCP 内存使用量及其相对限制的占比。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `tcp_memory_limit_pages` | tcp_mem 第三项指定的 TCP 内存高水位，单位页。 | pages | 宿主机 | — |
| `tcp_memory_usage_bytes` | 当前内核全局 TCP socket 内存分配字节数，由页数换算。 | bytes | 宿主机 | — |
| `tcp_memory_usage_pages` | 当前内核全局 TCP socket 内存分配页数。 | pages | 宿主机 | — |
| `tcp_memory_usage_percent` | TCP 内存分配量占 tcp_mem 高水位的百分比；高水位为零时输出 0。 | percent | 宿主机 | — |

### 连接跟踪

宿主机 nf_conntrack 表的占用与容量，分别来自
`/proc/sys/net/netfilter/nf_conntrack_count` 与
`/proc/sys/net/netfilter/nf_conntrack_max`。仓库配置默认通过 `BlackList` 禁用 `net_conntrack`。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `net_conntrack_entry_count` | 连接跟踪表当前条目数。 | entries | 宿主机 | — |
| `net_conntrack_entry_max` | 连接跟踪表允许的最大条目数。 | entries | 宿主机 | — |

### ARP 邻居项

按宿主机和容器网络命名空间统计 ARP 邻居项。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `arp_entries` | 宿主机网络命名空间 ARP 条目数量 | Count | 宿主命名空间 | — |
| `arp_total` | 宿主机所有网络命名空间 ARP 条目数量总和 | Count | 宿主机 | — |
| `arp_container_entries` | 容器网络命名空间 ARP 条目数量 | Count | 容器 | — |

### 发送队列

Qdisc 指标描述发送队列积压、发送量、丢包和重入队次数，不直接提供排队延迟。仅采集匹配设备的根 Qdisc，跳过 `noqueue`。仓库配置默认通过 `BlackList` 禁用 `netdev_qdisc`。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `netdev_qdisc_backlog` | 排队待发送的字节数 | Bytes | 宿主机 | device, kind |
| `netdev_qdisc_current_queue_length` | 当前排队报文数 | Count | 宿主机 | device, kind |
| `netdev_qdisc_overlimits_total` | 超限次数 | Count | 宿主机 | device, kind |
| `netdev_qdisc_requeues_total` | 由于网卡/驱动暂时无法发送而被重新入队的次数 | Count | 宿主机 | device, kind |
| `netdev_qdisc_drops_total` | 主动丢弃的包数（因队列满、限速策略等原因） | Count | 宿主机 | device, kind |
| `netdev_qdisc_bytes_total` | 累计发送字节数 | Bytes | 宿主机 | device, kind |
| `netdev_qdisc_packets_total` | 已发送的包数 | Count | 宿主机 | device, kind |

### 硬件丢包

统计支持的网卡驱动在接收方向的硬件丢包。优先使用 `rx_missed_errors`，否则尝试从 `rx_dropped` 中扣除 eBPF 统计的软件丢包。仓库配置默认通过 `BlackList` 禁用 `netdev_hw`。

| 指标 | 说明 | 单位 | 范围 | 来源 | 附加标签 |
| --- | --- | --- | --- | --- | --- |
| `netdev_hw_rx_dropped_total` | 接收方向硬件丢包累计数 | Count | 宿主机 | sysfs、eBPF | device, driver |

### RDMA 端口统计

`netdev_rdma_link_<counter>` 输出内核的逐端口计数，具体名称取决于驱动。附加标签为 `device`、`nodeguid`、`index`、`num_ports` 和 `port`。

新增 `port` 标签会产生新的时间序列，单端口设备也受影响。端口级查询保留该标签；对选定计数器，设备总量使用 `sum by (region, hostname, device) (<metric>)`，设备速率使用 `sum by (region, hostname, device) (rate(<metric>[5m]))`，将 `<metric>` 替换为完整指标名。只按 `device` 聚合会混合不同主机上的同名设备。

### 网卡统计

通过 proc 或 netlink 采集网卡统计，公共指标遵循 [Linux `/proc/net/dev`](https://github.com/torvalds/linux/blob/v6.6/net/core/net-procfs.c#L72-L92) 的统计口径：

- `receive_dropped`：`rx_dropped + rx_missed_errors`。
- `receive_frame_errors`：`rx_length_errors + rx_over_errors + rx_crc_errors + rx_frame_errors`。
- `transmit_carrier_errors`：`tx_carrier_errors + tx_aborted_errors + tx_window_errors + tx_heartbeat_errors`。

netlink 还提供细分错误指标和 `receive_nohandler`，细分错误可能已包含在上述聚合值中，不能与聚合值重复相加。表中列宿主机名称；容器名称在 `netdev_` 后增加 `container_`。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `netdev_receive_bytes_total` | 成功接收的总字节数 | Bytes | 宿主机、容器 | device |
| `netdev_receive_packets_total` | 成功接收的数据包总数 | Count | 宿主机、容器 | device |
| `netdev_receive_multicast_total` | 接收的组播包数 | Count | 宿主机、容器 | device |
| `netdev_receive_compressed_total` | 接收到的已压缩数据包数 | Count | 宿主机、容器 | device |
| `netdev_receive_frame_errors_total` | 接收长度、溢出、CRC 和帧对齐错误总数 | Count | 宿主机、容器 | device |
| `netdev_receive_errors_total` | 接收错误总数 | Count | 宿主机、容器 | device |
| `netdev_receive_dropped_total` | 接收丢包数，包含 missed errors | Count | 宿主机、容器 | device |
| `netdev_receive_fifo_errors_total` | 接收 FIFO/环形缓冲区溢出错误数 | Count | 宿主机、容器 | device |
| `netdev_transmit_bytes_total` | 成功发送的总字节数 | Bytes | 宿主机、容器 | device |
| `netdev_transmit_packets_total` | 成功发送的数据包总数 | Count | 宿主机、容器 | device |
| `netdev_transmit_collisions_total` | 发送冲突次数 | Count | 宿主机、容器 | device |
| `netdev_transmit_errors_total` | 发送错误总数 | Count | 宿主机、容器 | device |
| `netdev_transmit_dropped_total` | 发送过程中被丢弃的包数（队列满、策略丢弃等） | Count | 宿主机、容器 | device |
| `netdev_transmit_fifo_errors_total` | 发送 FIFO/环形缓冲区错误数 | Count | 宿主机、容器 | device |
| `netdev_transmit_carrier_errors_total` | 发送载波、中止、窗口和心跳错误总数 | Count | 宿主机、容器 | device |
| `netdev_transmit_compressed_total` | 发送的已压缩数据包数 | Count | 宿主机、容器 | device |

### TCP 统计

读取网络命名空间的 `/proc/<pid>/net/netstat` 和 `snmp`，受 `MetricCollector.Netstat` 过滤规则影响。表中列宿主机名称；容器名称在 `netstat_` 后增加 `container_`。


`OutRsts` 统计 RST 发送尝试，包含失败；`RcvPruned` 统计回收接收内存后仍超限的情况，不是丢包数。`TW`、`TWKilled` 分别统计普通、短超时 TIME-WAIT 事件：Linux 3.10 在清理时计数，Linux 6.6 在首次安排定时器时计数。依据见 [HELP 清单](metrics_help.csv)中的内核链接。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `netstat_TcpExt_ArpFilter` | 因 ARP 应答路由选择其他接口而抑制应答的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_BusyPollRxPackets` | 忙轮询接收的报文累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_DelayedACKLocked` | 因 socket 被锁定而推迟的延迟 ACK 定时器事件累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_DelayedACKLost` | 接收到低于下一个期望序列号的重复报文段累计数；不等同于已证实的 ACK 丢失。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_DelayedACKs` | 延迟 ACK 定时器到期并触发 ACK 的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_EmbryonicRsts` | SYN-RECEIVED 阶段被重置的连接请求累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_ListenDrops` | TCP 监听 socket 丢弃的报文累计数。 | packets | 宿主机、容器 | — |
| `netstat_TcpExt_ListenOverflows` | 监听 socket 的 accept 队列溢出累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_OfoPruned` | 接收内存压力下尝试丢弃乱序队列数据的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_OutOfWindowIcmps` | 因引用序列号超出发送窗口而拒绝的 ICMP 错误累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_PruneCalled` | 接收内存裁剪尝试累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_RcvPruned` | 尝试回收接收内存后，socket 仍超过内存限额的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_SyncookiesFailed` | 接收无效 SYN cookie 的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_SyncookiesRecv` | 接收有效 SYN cookie 的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_SyncookiesSent` | 发送 SYN cookie 的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPACKSkippedChallenge` | 受 ACK 速率限制而未发送的 challenge ACK 累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPACKSkippedFinWait2` | FIN-WAIT-2 状态受速率限制而未发送的 ACK 累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPACKSkippedPAWS` | 时间戳校验失败后被抑制的 ACK 累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPACKSkippedSeq` | 序列号无效时被抑制的 ACK 累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPACKSkippedTimeWait` | TIME-WAIT 状态受速率限制而未发送的 ACK 累计数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPAbortOnClose` | 关闭时因存在未读取数据而终止连接的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPAbortOnData` | 因零 SO_LINGER 或接收关闭后仍有数据到达而终止连接的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPAbortOnLinger` | 因 TCP_LINGER2 策略终止 FIN-WAIT-2 连接的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPAbortOnMemory` | 因孤儿 socket 内存或数量限制而终止 TCP 连接的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPAbortOnTimeout` | 因定时器或重试上限而终止 TCP 连接的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPLossFailures` | Loss 拥塞控制状态下首次重传超时的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPLossProbeRecovery` | 尾部丢包探测成功恢复丢包的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPLossProbes` | 发送尾部丢包探测的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPLossUndo` | 撤销 loss 状态拥塞窗口缩减的累计次数。 | events | 宿主机、容器 | — |
| `netstat_TcpExt_TCPLostRetransmit` | 再次被判定丢失的重传数据包累计数。 | events | 宿主机、容器 | — |

表中仅列部分 TcpExt 字段；其余字段及版本差异见 Linux 内核文档。

参考：

- [TCP/SNMP 计数器](https://docs.kernel.org/networking/snmp_counter.html)

### Socket 使用量

读取网络命名空间的 `/proc/<pid>/net/sockstat`。表中列宿主机名称；容器名称在 `sockstat_` 后增加 `container_`。`mem`、`mem_bytes` 仅在宿主机输出。


容器前缀表示采集上下文；TCP `orphan`、`alloc`、`mem` 仍是内核全局值，不能按容器相加。TCP `tw` 在 [Linux 3.10](https://github.com/torvalds/linux/blob/v3.10/net/ipv4/proc.c#L53-L67) 中是内核全局值，在 [Linux 6.6](https://github.com/torvalds/linux/blob/v6.6/net/ipv4/proc.c#L51-L73) 中按网络命名空间统计。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `sockstat_sockets_used` | sockstat 报告的当前已分配 socket 数，按网络命名空间查询。 | sockets | 宿主机、容器 | — |
| `sockstat_TCP_inuse` | 网络命名空间中当前使用的 IPv4 TCP socket 数。 | sockets | 宿主机、容器 | — |
| `sockstat_TCP_orphan` | 当前没有用户态文件句柄的 TCP socket 数，内核全局统计。 | sockets | 宿主机、容器 | — |
| `sockstat_TCP_tw` | 当前 TCP TIME-WAIT socket 数；Linux 3.10 为内核全局统计，Linux 6.6 为网络命名空间统计。 | sockets | 宿主机、容器 | — |
| `sockstat_TCP_alloc` | 当前已分配的 TCP socket 数，内核全局统计。 | sockets | 宿主机、容器 | — |
| `sockstat_TCP_mem` | 当前 TCP socket 内存分配页数，内核全局统计。 | pages | 宿主机 | — |
| `sockstat_UDP_inuse` | 网络命名空间中当前使用的 IPv4 UDP socket 数。 | sockets | 宿主机、容器 | — |

## I/O

### 配置

`blk_iostat`、`iotracing`、`blk_iotrace`、`blk_throtl`、`blk_iocost` 和 `blk_device_health` 默认启用。
向全局 `BlackList` 添加对应名称并重启 Huatuo 可关闭该功能。
`blk_iostat` 提供磁盘指标。自动诊断由 `iotracing` 独立运行。关闭 `blk_device_health` 会停止健康事件、取证及相关指标。

### 延时与 IO 大小分布

`blk_iotrace` 统计 SCSI/SAS、NVMe、virtio 磁盘及容器读写 IO 的延时和大小分布。
仅采集启动时已开启 `iostats` 和请求时间统计的磁盘，运行中不支持关闭这些配置。
启动时若软件 blk-crypto fallback 已初始化，整个 `blk_iotrace` 不启动。

SCSI 下发大小沿用内核的 16 位扇区计数，达到 32 MiB 会回绕。
跨 blkcg 合并 request 时，容器下发大小为近似归属，宿主机统计不受影响。

块设备增删或重建时，`blk_iotrace`、`blk_throtl` 和 `blk_iocost` 重新开始统计，
过渡期间的所有磁盘数据可能缺失。

桶值为采集区间内小于等于 `le` 上界的 IO 数量，`+Inf` 为总数；延时边界
单位为秒，大小边界单位为字节。指标为区间 Gauge。

```text
# TYPE huatuo_bamai_blk_iotrace_q2d_seconds_bucket gauge
huatuo_bamai_blk_iotrace_q2d_seconds_bucket{disk="sda",operation="read",hostname="hostname",region="dev",le="0.001"} 3
huatuo_bamai_blk_iotrace_q2d_seconds_bucket{disk="sda",operation="read",hostname="hostname",region="dev",le="+Inf"} 5
# TYPE huatuo_bamai_blk_iotrace_d2c_seconds_bucket gauge
huatuo_bamai_blk_iotrace_d2c_seconds_bucket{disk="sda",operation="read",hostname="hostname",region="dev",le="+Inf"} 5
# TYPE huatuo_bamai_blk_iotrace_q2g_seconds_bucket gauge
huatuo_bamai_blk_iotrace_q2g_seconds_bucket{disk="sda",operation="read",hostname="hostname",region="dev",le="+Inf"} 5
# TYPE huatuo_bamai_blk_iotrace_container_q2g_seconds_bucket gauge
huatuo_bamai_blk_iotrace_container_q2g_seconds_bucket{container_id="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",container_hostname="etcd-hostname",container_namespace="kube-system",container_qos="burstable",container_name="etcd",container_type="normal",disk="sda",operation="read",hostname="hostname",region="dev",le="+Inf"} 2
```

|指标|意义|单位|对象|
|---|---|---|---|
| blk_iotrace_q2d_seconds_bucket | 前后两次成功采集之间，进入块层队列至下发延迟不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: seconds | 宿主 |
| blk_iotrace_d2c_seconds_bucket | 前后两次成功采集之间，下发至完成延迟不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: seconds | 宿主 |
| blk_iotrace_q2g_seconds_bucket | 前后两次成功采集之间，进入队列至获得请求延迟不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: seconds | 宿主 |
| blk_iotrace_container_q2d_seconds_bucket | 前后两次成功采集之间，进入块层队列至下发延迟不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: seconds | 容器 |
| blk_iotrace_container_d2c_seconds_bucket | 前后两次成功采集之间，下发至完成延迟不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: seconds | 容器 |
| blk_iotrace_container_q2g_seconds_bucket | 前后两次成功采集之间，进入队列至获得请求延迟不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: seconds | 容器 |
| blk_iotrace_queued_io_size_bytes_bucket | 前后两次成功采集之间，排队 I/O 大小不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: bytes | 宿主 |
| blk_iotrace_issued_io_size_bytes_bucket | 前后两次成功采集之间，最终完成请求大小不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: bytes | 宿主 |
| blk_iotrace_container_queued_io_size_bytes_bucket | 前后两次成功采集之间，排队 I/O 大小不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: bytes | 容器 |
| blk_iotrace_container_issued_io_size_bytes_bucket | 前后两次成功采集之间，最终完成请求大小不大于 le 的观测次数；桶按 le 累加，时间上为区间 Gauge。 | observations; le: bytes | 容器 |
| blk_iotrace_interval_start_timestamp_seconds | 本区间开始时间 | Unix seconds | 宿主 |
| blk_iotrace_interval_end_timestamp_seconds | 本区间结束时间 | Unix seconds | 宿主 |

17 个延时桶界（秒）为 `0.00005`、`0.0001`、`0.00025`、`0.0005`、
`0.001`、`0.002`、`0.004`、`0.008`、`0.016`、`0.032`、`0.064`、`0.128`、
`0.256`、`0.512`、`1`、`2`、`+Inf`。

#### Grafana

**Metric Dashboard - Host View** 的 **blk_iotrace Intervals** 和
**Metric Dashboard - Container View** 的 **Container blk_iotrace Intervals**
展示各采集区间的延时分布和 I/O 次数。宿主机视图选择多台主机时，样本按至少一分钟的
统一时间窗口合并。
点击柱状图可在 **Selected Latency Distribution** 和 **Selected Interval IO Size Distribution** 查看该时段的直方图。
区间图使用 Business Charts（`volkovlabs-echarts-panel`）。

#### 旧指标变更指南

升级后需更新自定义面板和告警，以下省略 `huatuo_bamai_` 前缀：

|旧指标|替换方式|
|---|---|
|`iolatency_blkdisk_d2c`|`blk_iotrace_d2c_seconds_bucket`|
|`iolatency_container_blkdisk_d2c`|`blk_iotrace_container_d2c_seconds_bucket`|
|`iolatency_blkdisk_q2c`、`iolatency_container_blkdisk_q2c`|无直接等价指标，按所需阶段选择 Q2G、Q2D 或 D2C|
|`iolatency_blkdisk_freeze`|`blk_device_health_freeze_total`，仍为 Counter|

`disk` 从 `8:0` 等设备号改为 `sda` 等磁盘名，新增 `operation` 区分读写。
旧 `zone` 编号改为以秒为单位的 `le` 累计上界；桶界见上文，不能按编号直接替换。
统计 `(a, b]` 范围的数量时，用 `le=b` 的值减去 `le=a` 的值。

旧延时指标仅统计 20 ms 及以上的 IO；新指标覆盖支持盘的全部读写 IO，
D2C 从最后一次下发计时。旧告警需按新的阶段和桶界调整，不能只改指标名称。

新延时桶由累积 Counter 改为区间 Gauge，不能继续使用 `rate()` 或 `increase()`。
单个采集区间直接查询；例如，统计最近五分钟某盘读 IO 的 D2C 样本总数：

```promql
sum_over_time(huatuo_bamai_blk_iotrace_d2c_seconds_bucket{disk="sda",operation="read",le="+Inf"}[5m])
```

### 硬件

```bash
# HELP huatuo_bamai_blk_device_health_freeze_total the disk freeze event count
# TYPE huatuo_bamai_blk_device_health_freeze_total counter
huatuo_bamai_blk_device_health_freeze_total{disk="sda",hostname="hostname",region="dev"} 0
```

|指标|意义|单位|对象|标签|
|---|---|---|---|---|
| blk_device_health_freeze_total | 宿主机磁盘 freeze 次数，换盘清零 | count | 宿主 | host, region, disk |

在 **Metric Dashboard - Host View** 的 **Overview → Selected Metric** 中查看此指标。

### blk-throttle 排队等待

`blk_throtl` 统计 IO 因 blk-throttle 限速而排队的数量和平均等待时间。
每个 IO 结束排队后计数一次，等待时间从首次排队算起。

|指标|含义|
|---|---|
|`blk_throtl_delayed_io_count`|采集区间内完成等待的 IO 数量|
|`blk_throtl_delayed_average_wait_ms`|这些 IO 的平均排队时间，单位毫秒|
|`blk_throtl_container_delayed_io_count`|容器采集区间内完成等待的 IO 数量|
|`blk_throtl_container_delayed_average_wait_ms`|容器 IO 的平均排队时间，单位毫秒|

指标按 `disk` 和 `operation`（`read` 或 `write`）区分，`scope=host`
表示宿主机总量，`scope=other` 表示其中无法归属容器的部分。
容器指标使用容器标签，不带 `scope`。四项均为区间 Gauge。

容器发现可选，宿主机采集不依赖 kubelet。容器查询失败或标签无效时，本轮数据
归入 `other`；关联恢复后不补报历史数据。临时采集失败后，首次成功采集仅重建
基线，下一次成功采集恢复输出，不补报失败区间。若错误导致采集停止，需排障后
重启 Huatuo。

cgroup 实际释放后，尚未采集的尾部等待增量归入 Host 和 Other，不再关联容器。
两次成功采集之间，同一统计项在单 CPU 上完成至少 67,108,864 次等待，或累计
等待约 274.9 万秒时，计数回绕可能导致少计。

### blk_iocost 等待统计

`blk_iocost` 统计预算不足造成的等待。等待时间从 IO 进入等待队列算到最终被唤醒，
计入等待结束所在的采集区间。

|指标|含义|
|---|---|
|`blk_iocost_delayed_io_count`|本轮完成等待的读写 IO 数量|
|`blk_iocost_delayed_average_wait_ms`|这些 IO 的平均等待时间，单位毫秒|
|`blk_iocost_container_delayed_io_count`|容器本轮完成等待的读写 IO 数量|
|`blk_iocost_container_delayed_average_wait_ms`|容器 IO 的平均等待时间，单位毫秒|

这些区间 Gauge 按 `disk`（如 `sda`、`nvme0n1`）和 `operation`
（`read`、`write`）分组。`scope=host` 表示设备总量，包含所有
容器；`scope=other` 表示其中未归属容器的部分。

容器发现可选，宿主机采集不依赖 kubelet。容器查询失败或标签无效时，本轮数据
归入 `other`；关联恢复后不补报历史数据。临时采集失败后，首次成功采集仅重建
基线，下一次成功采集恢复输出，不补报失败区间。若错误导致采集停止，需排障后
重启 Huatuo。

cgroup 实际释放后，尚未采集的尾部等待增量归入 Host 和 Other，不再关联容器。
两次成功采集之间，同一统计项在单 CPU 上完成至少 67,108,864 次等待，或累计
等待约 274.9 万秒时，计数回绕可能导致少计。例如，同一统计项的 10,240 次等待
各持续 270 秒、在同一区间由同一 CPU 结算，会超出等待时间容量。

采集需要支持 IOCOST 的非 PREEMPT_RT Linux 内核，具备 BPF/BTF 和
kprobe 能力。

### 设备健康

`blk_device_health` 记录以下事件：

|事件类型|触发条件|
|---|---|
|`block_error`|普通 block 请求完成时返回错误|
|`nvme_timeout`|NVMe 请求超时|
|`nvme_reset`|NVMe 控制器已接纳重置请求，不代表重置完成；仅记录事件，不触发取证|
|`nvme_state_change`|NVMe controller 状态发生变化|
|`scsi_timeout`|SCSI command 超时|
|`md_sync_action`|MD 同步动作发生变化|
|`md_degraded`|MD 不可用成员数发生变化|
|`md_member_state`|MD 成员状态发生变化或成员消失|

NVMe 状态名不可用时，`new_state` 为 `unknown`，`new_state_raw` 保留状态码。

block 错误、NVMe 和 SCSI 超时及 MD 成员进入 `faulty`、`blocked`、
`write_error` 或 `removed` 状态会触发只读健康取证：NVMe 使用 `nvme-cli`，
SCSI 使用 `smartctl`，结果随事件保存。无法唯一确定目标时仅保留事件，不扫描
其他设备。MD 监测不需要 `mdadm`。
旧版 `smartctl` 不支持 JSON 时，仅采集 SMART 总体健康状态。
事件中的 `device` 可保留 MD 成员的分区名；取证目标归整为唯一物理磁盘或
NVMe controller。
同设备取证执行中及结束后的 60 秒冷却期内不重复取证，原始事件仍独立保存。

`huatuo_bamai_blk_device_health_` Counter 记录进程启动后观察到的事件：

|指标后缀|标签|含义|
|---|---|---|
|`block_errors_total`|disk、operation、status|block 层错误次数|
|`nvme_timeouts_total`|disk|NVMe timeout 次数|
|`nvme_resets_total`|disk|NVMe 已接纳的重置请求次数|
|`scsi_timeouts_total`|disk|SCSI timeout 次数|
|`collection_errors_total`|disk、reason|健康取证失败次数|
|`event_persistence_failures_total`|reason|事件保存返回错误的次数|

MD 和 NVMe controller 状态变化以事件保存，不提供当前状态 Gauge。
Counter 先于事件保存更新；保存失败计入
`event_persistence_failures_total{reason="save_error"}`。

健康事件单独保存为文档，不可获得或不适用的可选字段省略：

|字段|含义|
|---|---|
|`type`|事件类型|
|`device`|事件设备名；MD 成员事件可保留分区名|
|`array`、`member`|MD 阵列和成员名|
|`old_state`、`new_state`|MD 状态变化；NVMe 仅提供新状态|
|`new_state_raw`|NVMe controller 状态码|
|`operation`、`io_error_status`、`sector`|block 操作、错误及起始扇区|
|`collection_status`|`ok`、`partial`、`unsupported`、`timeout` 或 `error`|
|`nvme`、`scsi`|事件触发后采集的协议健康证据|

NVMe 证据包括 `critical_warning`、`media_errors_total`，以及最多八条包含
状态码、NSID 和 LBA 的错误日志。SCSI 证据包括整体健康状态、ASC/ASCQ、温度、
缺陷数量、读/写/校验错误计数，以及待处理缺陷数量和最多八个示例 LBA。

### 磁盘统计

`blk_iostat` 读取 `/proc/diskstats`，按宿主机块设备上报累计请求数、字节数和 I/O 耗时。按宿主机汇总时，应按观测目标选择互不重叠的设备，避免同时累加整盘与其分区、逻辑卷与其底层盘。

原 `diskio_` 指标前缀改为 `blk_iostat_`，磁盘名标签由 `device` 改为 `disk`，
自定义查询和图例需同步更新；指标类型和累计统计口径不变。

用 `rate()` 计算 IOPS、吞吐量和平均队列长度。读写平均延时分别用累计耗时的增长速率除以完成请求速率，再乘 1000 转为毫秒。没有完成请求的区间留空。

升级时，检查配置文件的 `BlackList` 和启动参数 `--disable-tracing`，从两处移除 `diskio` 和 `blk_iostat` 禁用项。重启后确认 `/metrics` 中出现 `huatuo_bamai_blk_iostat_read_requests_total`。

将旧 `iotracing_*` 磁盘指标查询切换到下表对应的 Counter。原 `blk_iostat_io_in_progress` 表示瞬时在途请求数，迁移到平均队列长度时需重新评估告警阈值。磁盘利用率和 CPU iowait 的旧告警应移除。

| 指标 | 说明 | 单位 | 范围 | 附加标签 |
| --- | --- | --- | --- | --- |
| `blk_iostat_read_requests_total` | 累积读请求完成数，使用 `rate()` 计算读 IOPS | Count | 宿主机 | disk |
| `blk_iostat_write_requests_total` | 累积写请求完成数，使用 `rate()` 计算写 IOPS | Count | 宿主机 | disk |
| `blk_iostat_read_bytes_total` | 累积读取字节数，使用 `rate()` 计算读吞吐量 | Bytes | 宿主机 | disk |
| `blk_iostat_written_bytes_total` | 累积写入字节数，使用 `rate()` 计算写吞吐量 | Bytes | 宿主机 | disk |
| `blk_iostat_read_time_seconds_total` | 已完成读请求的累积耗时 | seconds | 宿主机 | disk |
| `blk_iostat_write_time_seconds_total` | 已完成写请求的累积耗时 | seconds | 宿主机 | disk |
| `blk_iostat_weighted_io_time_seconds_total` | 累计加权 I/O 时间，使用 `rate()` 计算平均在途请求数 | seconds | 宿主机 | disk |

### XFS

`xfs` 从 sysfs 采集宿主机各设备的统计，附加标签为 `device`。`xfs_log_free_bytes` 为 Gauge，名称以 `_total` 结尾的指标为累计 Counter。

| 指标 | 说明 | 单位 |
| --- | --- | --- |
| `xfs_log_free_bytes` | 日志剩余可用空间 | 字节 |
| `xfs_log_space_sleep_total` | 等待日志空间的累计次数 | 计数 |
| `xfs_alloc_blocks_total` | 累计分配块数 | 块 |
| `xfs_alloc_extents_total` | 累计分配 extent 数 | 计数 |
| `xfs_inode_attempts_total` | inode 缓存累计请求数 | 计数 |
| `xfs_inode_missed_total` | inode 缓存累计未命中次数 | 计数 |
| `xfs_buf_busy_locked_total` | 缓冲区忙锁事件累计次数 | 计数 |
| `xfs_buf_locked_waited_total` | 等待缓冲区锁的累计次数 | 计数 |

无法获取日志可用空间时不输出 `xfs_log_free_bytes`。新增 XFS 挂载后需重启 `huatuo-bamai` 服务。

## 系统事件

### 软锁死

记录内核检测到的 soft lockup 事件。

| 指标 | 说明 | 单位 | 范围 | 来源 | 附加标签 |
| --- | --- | --- | --- | --- | --- |
| `softlockup_total` | 系统 softlockup 事件计数 | Count | 宿主机 | eBPF | — |

### 任务阻塞

记录内核检测到的 hung task 事件。

| 指标 | 说明 | 单位 | 范围 | 来源 | 附加标签 |
| --- | --- | --- | --- | --- | --- |
| `hungtask_total` | 系统 hungtask 事件计数 | Count | 宿主机 | eBPF | — |

<a id="attribute-hungtask-events-and-counts-to-containers"></a>

### HungTask 容器归属与计数

|指标|意义|单位|对象|取值| 标签 |
|---|---|---|---|---|---|
| hungtask_container_total | 已归属容器的阻塞任务事件计数 | count | 容器 | BPF + CSS 缓存 | container_hostname, container_id, container_name, container_namespace, container_qos, container_type, hostname, region |

容器计数包含在主机 Counter 中，不受追踪退避影响。容器归属无法解析的事件仍计入主机总量。容器退出后清理其计数，agent 重启后归零；同一阻塞任务重复上报按多次事件计数。

## GPU

### MetaX

仓库配置默认通过 `BlackList` 禁用 `metax_gpu`，启用前需满足对应设备和 SDK 依赖。

| 指标 | 说明 | 单位 | 附加标签 |
| --- | --- | --- | --- |
| `metax_gpu_sdk_info` | GPU SDK 信息 | 1 | version |
| `metax_gpu_driver_info` | GPU 驱动信息 | 1 | version |
| `metax_gpu_info` | GPU 基本信息 | 1 | gpu, model, uuid, bios_version, bdf, mode, die_count |
| `metax_gpu_board_power_watts` | GPU 板级功耗 | W | gpu |
| `metax_gpu_pcie_link_speed_gt_per_second` | GPU PCIe 当前链路速率 | GT/s | gpu |
| `metax_gpu_pcie_link_width_lanes` | GPU PCIe 当前链路宽度 | lanes | gpu |
| `metax_gpu_pcie_receive_bytes_per_second` | GPU PCIe 接收吞吐率 | bytes/second | gpu |
| `metax_gpu_pcie_transmit_bytes_per_second` | GPU PCIe 发送吞吐率 | bytes/second | gpu |
| `metax_gpu_metaxlink_link_speed_gt_per_second` | GPU MetaXLink 当前链路速率 | GT/s | gpu, metaxlink |
| `metax_gpu_metaxlink_link_width_lanes` | GPU MetaXLink 当前链路宽度 | lanes | gpu, metaxlink |
| `metax_gpu_metaxlink_receive_bytes_per_second` | GPU MetaXLink 接收吞吐率 | bytes/second | gpu, metaxlink |
| `metax_gpu_metaxlink_transmit_bytes_per_second` | GPU MetaXLink 发送吞吐率 | bytes/second | gpu, metaxlink |
| `metax_gpu_metaxlink_receive_bytes_total` | GPU MetaXLink 接收数据总量 | Bytes | gpu, metaxlink |
| `metax_gpu_metaxlink_transmit_bytes_total` | GPU MetaXLink 发送数据总量 | Bytes | gpu, metaxlink |
| `metax_gpu_metaxlink_aer_errors_total` | GPU MetaXLink AER 错误次数 | Count | gpu, metaxlink, error_type |
| `metax_gpu_status` | GPU 健康编码：0 正常，其他值表示 SML 定义的故障。 | — | gpu, die |
| `metax_gpu_temperature_celsius` | GPU 温度 | celsius | gpu, die |
| `metax_gpu_utilization_percent` | GPU 利用率（0–100） | percent | gpu, die, ip |
| `metax_gpu_memory_total_bytes` | 显存总容量 | bytes | gpu, die |
| `metax_gpu_memory_used_bytes` | 已使用显存容量 | bytes | gpu, die |
| `metax_gpu_clock_mhz` | GPU 时钟频率 | MHz | gpu, die, ip |
| `metax_gpu_clocks_throttling` | 当前生效的 GPU 降频原因，原因在标签中；生效时为 1，未生效时不输出。 | — | gpu, die, reason |
| `metax_gpu_dpm_performance_level` | GPU DPM 性能等级 | — | gpu, die, ip |
| `metax_gpu_ecc_memory_errors_total` | GPU ECC 内存错误次数 | Count | gpu, die, memory_type, error_type |
| `metax_gpu_ecc_memory_retired_pages_total` | GPU ECC 内存退役页数 | Count | gpu, die |

### Iluvatar

天数智芯（Iluvatar CoreX）GPU 采集依赖 IXML 管理库。启动时若设置了 `HUATUO_ILUVATAR_IXML_LIB` 则优先使用该路径，否则依次尝试 `/usr/local/corex/lib64/libixml.so`、`/usr/local/corex/lib/libixml.so`，以及动态链接器搜索路径中的 `libixml.so`。库可以导出原生 `ixml*` 符号、NVML 兼容的 `nvml*` 别名，或两者同时导出。初始化、设备枚举、名称和 UUID 为必需符号；缺失的可选遥测符号按不支持处理，不会禁用整个采集器。在 CoreX 5.1.0、驱动 5.0.0 上，`nvmlDeviceGetPowerUsage` 是 `ixmlDeviceGetPowerUsage` 的别名，二者返回与 `ixsmi` 相同的整数瓦特值。

`EnabledModules` 为空时，从 `BlackList` 中移除 `iluvatar_gpu` 并重启 `huatuo-bamai` 即可启用。`EnabledModules` 非空时，需把 `iluvatar_gpu` 加入该列表，此时 `BlackList` 不生效。进程必须能打开该库和 GPU 设备节点。在容器中运行时，需要挂载宿主机 CoreX 安装目录（例如 `/usr/local/corex`）和天数 GPU 设备节点；若库不在上述搜索路径中，还需设置 `LD_LIBRARY_PATH` 或 `HUATUO_ILUVATAR_IXML_LIB`。启用后应确认采集器处于 active，并能看到 `huatuo_bamai_iluvatar_gpu_*` 指标。

| 指标 | 说明 | 单位 | 附加标签 |
| --- | --- | --- | --- |
| `iluvatar_gpu_sdk_info` | GPU SDK 信息 | 1 | version |
| `iluvatar_gpu_driver_info` | GPU 驱动信息 | 1 | version |
| `iluvatar_gpu_info` | GPU 基本信息 | 1 | gpu, model, uuid, serial, bdf |
| `iluvatar_gpu_board_power_watts` | GPU 板级功耗 | W | gpu |
| `iluvatar_gpu_pcie_link_generation` | GPU PCIe 当前链路代数 | — | gpu |
| `iluvatar_gpu_pcie_link_width_lanes` | GPU PCIe 当前链路宽度 | lanes | gpu |
| `iluvatar_gpu_pcie_receive_bytes_per_second` | GPU PCIe 接收吞吐率 | bytes/second | gpu |
| `iluvatar_gpu_pcie_transmit_bytes_per_second` | GPU PCIe 发送吞吐率 | bytes/second | gpu |
| `iluvatar_gpu_temperature_celsius` | GPU 温度 | celsius | gpu |
| `iluvatar_gpu_fan_speed_percent` | GPU 风扇转速（占最大值百分比） | percent | gpu |
| `iluvatar_gpu_utilization_percent` | GPU 利用率（0–100），按 IP 模块 | percent | gpu, ip |
| `iluvatar_gpu_memory_total_bytes` | 显存总容量 | bytes | gpu |
| `iluvatar_gpu_memory_used_bytes` | 已使用显存容量 | bytes | gpu |
| `iluvatar_gpu_clock_mhz` | GPU 时钟频率，按 IP 模块 | MHz | gpu, ip |
| `iluvatar_gpu_ecc_memory_errors_total` | GPU 聚合 ECC 内存错误次数，按错误类型 | Count | gpu, error_type |

### MThreads

摩尔线程 GPU 采集依赖 MTML 管理库，启动时依次查找 `libmtml.so.2`、`libmtml.so`。

从 `BlackList` 移除 `mthreads_gpu` 并重启 `huatuo-bamai` 服务后启用。`MetricCollector.Mthreads` 中的 `EnableHealth`、`EnablePCIe`、`EnableMTLink` 控制对应指标组。

| 指标 | 说明 | 单位 | 附加标签 |
| --- | --- | --- | --- |
| `mthreads_gpu_library_info` | MTML 库信息 | 1 | version |
| `mthreads_gpu_device_info` | GPU 信息 | 1 | gpu, name, brand, serial |
| `mthreads_gpu_device_pci_info` | GPU PCI 信息 | 1 | gpu, sbdf |
| `mthreads_gpu_device_spec` | GPU 规格 | 1 | gpu, cores |
| `mthreads_gpu_device_bios_version` | GPU BIOS 版本 | 1 | gpu, bios |
| `mthreads_gpu_device_musa_capability` | GPU MUSA 计算能力 | 1 | gpu, musa_capability |
| `mthreads_gpu_memory_info` | GPU 内存信息 | 1 | gpu, type, vendor, bus_width |
| `mthreads_gpu_pcie_link_max_speed_gt_per_sec` | GPU PCIe 最大链路速率（硬件能力） | GT/s | gpu |
| `mthreads_gpu_pcie_link_max_width_lanes` | GPU PCIe 最大链路宽度（硬件能力） | lanes | gpu |
| `mthreads_gpu_device_power_watts` | GPU 设备功耗 | W | gpu |
| `mthreads_gpu_gpu_temperature_celsius` | GPU 温度 | celsius | gpu |
| `mthreads_gpu_memory_temperature_celsius` | GPU 内存温度 | celsius | gpu |
| `mthreads_gpu_gpu_utilization_percent` | GPU 利用率（0-100） | percent | gpu |
| `mthreads_gpu_memory_utilization_percent` | GPU 内存利用率（0-100） | percent | gpu |
| `mthreads_gpu_memory_total_bytes` | GPU 总内存 | bytes | gpu |
| `mthreads_gpu_memory_used_bytes` | GPU 已使用内存 | bytes | gpu |
| `mthreads_gpu_gpu_clock_mhz` | GPU 时钟频率 | MHz | gpu |
| `mthreads_gpu_gpu_max_clock_mhz` | GPU 最大时钟频率 | MHz | gpu |
| `mthreads_gpu_memory_clock_mhz` | GPU 内存时钟频率 | MHz | gpu |
| `mthreads_gpu_memory_max_clock_mhz` | GPU 内存最大时钟频率 | MHz | gpu |
| `mthreads_gpu_gpu_voltage_volts` | GPU 电压 | V | gpu |
| `mthreads_gpu_gpu_power_limit_watts` | GPU 强制功耗限制 | W | gpu |
| `mthreads_gpu_gpu_power_default_limit_watts` | GPU 默认功耗管理限制 | W | gpu |
| `mthreads_gpu_fan_rpm` | GPU 风扇转速 | RPM | gpu, fan |
| `mthreads_gpu_fan_speed_percent` | GPU 风扇速度百分比 | percent | gpu, fan |
| `mthreads_gpu_gpu_pstate` | GPU 性能状态（0=P0） | — | gpu |
| `mthreads_gpu_vpu_utilization_percent` | GPU VPU 利用率（0-100） | percent | gpu |
| `mthreads_gpu_vpu_encoder_utilization_percent` | GPU VPU 编码器利用率（0-100） | percent | gpu |
| `mthreads_gpu_vpu_decoder_utilization_percent` | GPU VPU 解码器利用率（0-100） | percent | gpu |
| `mthreads_gpu_vpu_clock_mhz` | GPU VPU 时钟频率 | MHz | gpu |
| `mthreads_gpu_pcie_link_speed_gt_per_sec` | GPU PCIe 当前链路速率 | GT/s | gpu |
| `mthreads_gpu_pcie_link_width_lanes` | GPU PCIe 当前链路宽度 | lanes | gpu |
| `mthreads_gpu_pcie_replay_total` | GPU PCIe 重放计数器 | Count | gpu |
| `mthreads_gpu_mtlink_state` | GPU MtLink 状态（0=DOWN,1=UP,2=DOWNGRADE） | — | gpu, link |
| `mthreads_gpu_mtlink_link_bandwidth_gb_s` | GPU MtLink 每链路最大带宽（设备静态规格，非实时吞吐） | GB/s | gpu |
| `mthreads_gpu_mtlink_link_count` | GPU MtLink 最大支持链路数（设备静态规格） | Links | gpu |
