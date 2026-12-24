---
title: Metrics Reference
type: docs
description:
author: HUATUO Team
date: 2026-01-11
weight: 1
---

This reference lists metric names, units, labels, sources, and measurement semantics. See [Kernel-Wide Insight](/docs/key-feature/kernel-wide-insight_en.md) for capabilities and troubleshooting scenarios.

The [full HELP catalog](metrics_help.csv) lists English HELP, Chinese explanations, units, scopes and kernel references for fixed metrics, known dynamic fields and Go/process metrics. Dynamic kernel and driver fields vary by environment; Go/process entries reflect Go 1.26.4 on Linux. `kernel-defined`, `driver-defined` and `device-defined` units retain the source value without assuming a conversion. HELP does not populate the separate Prometheus metadata `unit` field.

## How to Read This Reference

Common metrics are grouped by CPU, memory, network, I/O, system events, and GPU for querying and troubleshooting. Actual output depends on kernel interfaces, device drivers, enabled collectors, and filters. The node's `/metrics` output is authoritative for the complete set. See [Node Configuration](/docs/configuration/huatuo-bamai-configuration_en.md) for enablement.

- **Names**: tables omit the `huatuo_bamai_` prefix. For example, `cpu_util_total` is exposed as `huatuo_bamai_cpu_util_total`.
- **Labels**: business collector metrics include `hostname` and `region`. Container metrics also include `container_id`, `container_hostname`, `container_namespace`, `container_qos`, `container_name`, and `container_type`. Tables list only additional labels; `—` means none.
- **Counts and units**: counts measure events or objects, not latency. Use `rate()` or `increase()` for cumulative Counters. Some cumulative kernel statistics are exported as Gauges; interpret their field semantics rather than inferring from type or name alone.
- **Examples**: values illustrate output format, not diagnostic thresholds. A missing metric does not mean zero.

```text
# TYPE huatuo_bamai_runqlat_latency counter
huatuo_bamai_runqlat_latency{hostname="hostname",region="dev",zone="0"} 35100
# TYPE huatuo_bamai_runqlat_container_latency counter
huatuo_bamai_runqlat_container_latency{container_id="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",container_hostname="coredns-855c4dd65d-8v5kg",container_namespace="kube-system",container_qos="burstable",container_name="coredns",container_type="normal",hostname="hostname",region="dev",zone="0"} 226
```

This example shows host and container scheduling-latency bucket counts. The `zone` ranges are listed below.

## Public labels

These fields use the same names and values as the public fields in Elasticsearch documents. Node observations provide `region` and `hostname`; container observations also provide the six container fields below.

| Field | Meaning |
| --- | --- |
| `region` | Region configured on the Agent |
| `hostname` | Hostname of the collection node |
| `container_id` | Full runtime container ID, distinguishing instances across container recreation |
| `container_name` | Container name |
| `container_hostname` | Hostname obtained during container discovery; the default implementation uses the Pod's `spec.hostname` or name, and the node hostname for DaemonSets |
| `container_namespace` | Orchestration namespace; the default implementation uses the Kubernetes Pod namespace |
| `container_type` | Container classification, such as `normal`, `sidecar`, or `daemonSet` |
| `container_qos` | Container QoS, such as `guaranteed`, `burstable`, or `besteffort` |

Names, hostnames, and namespaces describe and filter containers; they do not replace `container_id` as the identity of a container instance. Host observations omit container fields. An empty metric label or an omitted document field represents an unavailable descriptive attribute. Public fields come from the observation target's metadata and cannot be overridden by additional business labels.

## Build Information

`huatuo_bamai_build_info` and `huatuo_apiserver_build_info` are Gauges with a
constant value of `1`, describing the running bamai and apiserver builds
respectively. Each is exposed by its application’s `/metrics` endpoint and
uses the same build information as that application’s `/version` endpoint.
They carry the existing `hostname` and `region` labels (empty for apiserver) and
these build labels:

| Label | Meaning |
| --- | --- |
| `name` | Application name, matching `name` in `/version` |
| `version` | Application release version, matching `version` in `/version` |
| `git_commit` | Build Git identifier, matching `git_commit` in `/version`; not necessarily a full SHA |
| `git_tree_state` | Build working-tree state: `clean`, `dirty`, or `unknown` |
| `build_time` | Timestamp from `/version`: injected build time, falling back to VCS commit time or `(devel)` |
| `go_version` | Go toolchain version used to build the application |
| `compiler` | Go compiler, such as `gc` |
| `platform` | Operating system and architecture, such as `linux/amd64` |

When no release version is supplied, `version` uses `(devel)`. `git_commit`
uses the injected identifier first, then the VCS revision from Go build information,
and falls back to `(devel)` when neither is available.
Build labels apply only to this metric; business metric labels remain unchanged.
After scraping, join build information with business metrics using the same
`job` and `instance`. Cross-cluster queries must also include the labels that
distinguish targets between clusters.

## CPU

### Scheduling Latency

Scheduling latency is the wait from becoming runnable to actually receiving CPU time. These eBPF metrics are cumulative Counters bucketed by `zone`: `0` = [0, 10) ms, `1` = [10, 20) ms, `2` = [20, 50) ms, and `3` = >=50 ms.

| Metric | Description | Unit | Scope | Source | Additional Labels |
| --- | --- | --- | --- | --- | --- |
| `runqlat_container_latency` | cumulative container runnable-to-running delay observations by zone; zones 0/1/2/3 denote [0,10)/[10,20)/[20,50)/[50,+Inf) milliseconds. | observations | Container | eBPF | zone |
| `runqlat_latency` | cumulative host runnable-to-running delay observations by zone; zones 0/1/2/3 denote [0,10)/[10,20)/[20,50)/[50,+Inf) milliseconds. | observations | Host | eBPF | zone |

### Softirq Latency

Measures the wait from softirq raise to processing on each CPU. Currently only `NET_RX` and `NET_TX` are emitted. This is a cumulative Counter with `zone` buckets: `0` = [0, 10) μs, `1` = [10, 100) μs, `2` = [100, 1000) μs, and `3` = >=1 ms.

| Metric | Description | Unit | Scope | Source | Additional Labels |
| --- | --- | --- | --- | --- | --- |
| `softirq_latency` | cumulative softirq raise-to-execution delay observations by CPU and type; zones 0/1/2/3 denote [0,10)/[10,100)/[100,1000)/[1000,+Inf) microseconds. | observations | Host | eBPF | cpuid, type, zone |

### Utilization

Host utilization is normalized by online CPU cores; container utilization by available CPU capacity. Values range from 0 to 100%.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `cpu_util_sys` | host kernel-mode CPU utilization over the sampling interval, normalized by host CPU capacity; percent (0-100). | percent | Host | — |
| `cpu_util_usr` | host user-mode CPU utilization over the sampling interval, normalized by host CPU capacity; percent (0-100). | percent | Host | — |
| `cpu_util_total` | host total CPU utilization over the sampling interval, normalized by host CPU capacity; percent (0-100). | percent | Host | — |
| `cpu_util_container_sys` | container kernel-mode CPU utilization over the sampling interval, normalized by CPU quota and available CPUs; percent (0-100). | percent | Container | — |
| `cpu_util_container_usr` | container user-mode CPU utilization over the sampling interval, normalized by CPU quota and available CPUs; percent (0-100). | percent | Container | — |
| `cpu_util_container_total` | container total CPU utilization over the sampling interval, normalized by CPU quota and available CPUs; percent (0-100). | percent | Container | — |

### Available Cores

Container CPU capacity is the smaller of quota-derived cores and the effective CPU set size. Without a quota, it uses the effective CPU set size; if unavailable, it falls back to online host cores.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `cpu_util_container_cores` | container CPU capacity in cores, bounded by CPU quota, cpuset and host CPU count. | Cores | Container | — |

### Throttling and Contention

Throttling statistics come from cgroup CPU interfaces and include only fields provided by the kernel. The wait ratio also requires kernel `wait_sum` and `kernel.sched_schedstats=1`.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `cpu_stat_container_nr_throttled` | cumulative CFS bandwidth periods in which the container was throttled. | Count | Container | — |
| `cpu_stat_container_throttled_time` | cumulative container CFS bandwidth throttling time in nanoseconds. | nanoseconds | Container | — |
| `cpu_stat_container_wait_sum_percent` | container runqueue wait as a percentage of wait plus CPU execution time over the sampling interval; requires schedstats. | percent | Container | — |

The interval wait ratio is `wait-time delta / (wait-time delta + CPU-usage delta) × 100%`. It measures waiting as a share of schedulable time, not the share spent throttled.

References:

- [CFS bandwidth statistics](https://docs.kernel.org/scheduler/sched-bwc.html#statistics)
- [cgroup v2 CPU interface](https://www.kernel.org/doc/html/latest/admin-guide/cgroup-v2.html#cpu-interface-files)

### SchedBlame Contention

The daemon exports both gauges whenever SchedBlame runs, for selected targets
only. It refreshes them about once per second, independently of external anomaly
uploads. Scrapes read the latest evaluation; slower scrapes can miss short
spikes. A ratio with a zero denominator is omitted; valid zero values are kept.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `sched_blame_container_external_contention_percent` | estimated external CPU contention as a percentage of target runtime plus external contention. | percent | Container | — |
| `sched_blame_container_internal_contention_percent` | estimated internally contended CPU runtime as a percentage of target runtime. | percent | Container | — |

Throttling is separate. Divide the increase in `cpu_stat_container_throttled_time`
by elapsed wall time in nanoseconds to get CPU-seconds throttled per wall-second.
The result can exceed 1 when multiple runqueues are throttled concurrently.

### Burst Usage

Counts periods and time using burst CPU capacity. Emitted only when the kernel provides the corresponding fields.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `cpu_stat_container_burst_time` | cumulative container CFS burst CPU time in nanoseconds. | nanoseconds | Container | — |
| `cpu_stat_container_nr_bursts` | cumulative CFS bandwidth periods in which the container used burst capacity. | Count | Container | — |

### Load

Hosts report 1-, 5-, and 15-minute load averages. Containers report current runnable and uninterruptible task counts, which use a different time basis.

| Metric | Description | Unit | Scope | Additional Labels | Notes |
| --- | --- | --- | --- | --- | --- |
| `loadavg_load1` | host exponentially averaged runnable and uninterruptible tasks; 1-minute time constant. | Tasks | Host | — | — |
| `loadavg_load5` | host exponentially averaged runnable and uninterruptible tasks; 5-minute time constant. | Tasks | Host | — | — |
| `loadavg_load15` | host exponentially averaged runnable and uninterruptible tasks; 15-minute time constant. | Tasks | Host | — | — |
| `loadavg_container_nr_running` | current runnable tasks in the container, including tasks executing on a CPU. | Count | Container | — | cgroup v1 only |
| `loadavg_container_nr_uninterruptible` | current container tasks in uninterruptible sleep. | Count | Container | — | cgroup v1 only |

## Memory

### Reclaim

Memory reclaim and compaction can block tasks. These metrics record host cumulative durations and container direct-reclaim event counts.

| Metric | Description | Unit | Scope | Source | Additional Labels |
| --- | --- | --- | --- | --- | --- |
| `memory_free_allocpages_stall` | cumulative host global direct-reclaim stall time in milliseconds since tracing started. | milliseconds | Host | eBPF | — |
| `memory_free_compaction_stall` | cumulative host memory compaction stall time in milliseconds since tracing started. | milliseconds | Host | eBPF | — |
| `memory_reclaim_container_directstall` | cumulative container memory-cgroup reclaim invocations since tracing started, excluding kswapd. | Count | Container | eBPF | — |

`memory_others_container_directstall_time`, `memory_others_container_asyncreclaim_time`, and `memory_others_container_local_direct_reclaim_time` depend on DiDi custom-kernel interfaces `memory.directstall_stat`, `memory.asynreclaim_stat`, and `memory.local_direct_reclaim_time`.

Mainline and common distribution kernels without these interfaces do not emit the metrics; no additional module is needed. Use `memory_reclaim_container_directstall` for container direct-reclaim counts on standard kernels.

### Memory State

Container fields come from `memory.stat`; host fields from `/proc/vmstat`. Both are subject to `MetricCollector.Vmstat` filters. Field availability and meanings depend on kernel and cgroup versions.

In cgroup v1, `pgpgin` and `pgpgout` count memory charge and uncharge events. A large-page charge still counts as one event; these are neither byte counts nor the host's block I/O totals. `total_` fields include descendants. See the [kernel memory controller reference](https://www.kernel.org/doc/html/v6.6/admin-guide/cgroup-v1/memory.html#stat-file).

**Container memory**

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_vmstat_container_active_file` | current cgroup memory on the active file LRU list, in bytes. | bytes | Container | — |
| `memory_vmstat_container_active_anon` | current cgroup memory on the active anonymous LRU list, in bytes. | bytes | Container | — |
| `memory_vmstat_container_inactive_file` | current cgroup memory on the inactive file LRU list, in bytes; includes MADV_FREE anonymous pages. | bytes | Container | — |
| `memory_vmstat_container_inactive_anon` | current cgroup memory on the inactive anonymous LRU list, in bytes. | bytes | Container | — |
| `memory_vmstat_container_file_dirty` | current cgroup dirty file-cache memory in bytes. | bytes | Container | — |
| `memory_vmstat_container_file_writeback` | current cgroup file-cache memory under writeback in bytes. | bytes | Container | — |
| `memory_vmstat_container_dirty` | current cgroup dirty file-cache memory in bytes. | bytes | Container | — |
| `memory_vmstat_container_writeback` | current cgroup file-cache memory under writeback in bytes. | bytes | Container | — |
| `memory_vmstat_container_pgdeactivate` | cumulative cgroup pages moved to inactive LRU lists. | pages | Container | — |
| `memory_vmstat_container_pgrefill` | cumulative cgroup pages examined during LRU aging and refill. | pages | Container | — |
| `memory_vmstat_container_pgscan_direct` | cumulative cgroup pages scanned by direct reclaim. | pages | Container | — |
| `memory_vmstat_container_pgscan_kswapd` | cumulative cgroup pages scanned by kswapd. | pages | Container | — |
| `memory_vmstat_container_pgsteal_direct` | cumulative cgroup pages reclaimed by direct reclaim. | pages | Container | — |
| `memory_vmstat_container_pgsteal_kswapd` | cumulative cgroup pages reclaimed by kswapd. | pages | Container | — |
| `memory_vmstat_container_unevictable` | current cgroup unevictable memory in bytes. | bytes | Container | — |

**Host memory**

The names below include `memory_vmstat_`. Underlying values are exported unchanged rather than uniformly converted to bytes. Host `pgpgin` and `pgpgout` use KiB; see the [Linux vmstat implementation](https://github.com/torvalds/linux/blob/v6.6/mm/vmstat.c#L1823-L1826). Page-valued fields use the running kernel's page size.

**Page state and LRU**

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_vmstat_nr_free_pages` | current host free physical memory in pages. | pages | Host | — |
| `memory_vmstat_nr_inactive_anon` | current host pages on the inactive anonymous LRU list. | pages | Host | — |
| `memory_vmstat_nr_inactive_file` | current host pages on the inactive file LRU list; includes MADV_FREE anonymous pages. | pages | Host | — |
| `memory_vmstat_nr_active_anon` | current host pages on the active anonymous LRU list. | pages | Host | — |
| `memory_vmstat_nr_active_file` | current host pages on the active file LRU list. | pages | Host | — |
| `memory_vmstat_nr_unevictable` | current host unevictable memory in pages. | pages | Host | — |
| `memory_vmstat_nr_mlock` | current host mlocked memory in pages. | pages | Host | — |
| `memory_vmstat_nr_shmem` | current host shared memory and tmpfs in pages. | pages | Host | — |
| `memory_vmstat_nr_slab_reclaimable` | current host reclaimable slab memory in pages. | pages | Host | — |
| `memory_vmstat_nr_slab_unreclaimable` | current host unreclaimable slab memory in pages. | pages | Host | — |

**Dirty pages and writeback**

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_vmstat_nr_dirty` | current host dirty memory awaiting writeback in pages. | pages | Host | — |
| `memory_vmstat_nr_writeback` | current host memory under writeback in pages. | pages | Host | — |
| `memory_vmstat_nr_dirty_threshold` | current host foreground dirty-memory threshold in pages. | pages | Host | — |
| `memory_vmstat_nr_dirty_background_threshold` | current host background dirty-memory threshold in pages. | pages | Host | — |

**Page faults and swapping**

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_vmstat_pgfault` | cumulative host page faults, including minor and major faults. | events | Host | — |
| `memory_vmstat_pgmajfault` | cumulative host major page faults requiring I/O. | events | Host | — |
| `memory_vmstat_pgpgin` | cumulative host data read from block devices in KiB. | KiB | Host | — |
| `memory_vmstat_pgpgout` | cumulative host data written to block devices in KiB. | KiB | Host | — |
| `memory_vmstat_pswpin` | cumulative host pages swapped in. | pages | Host | — |
| `memory_vmstat_pswpout` | cumulative host pages swapped out. | pages | Host | — |

**Reclaim and scanning**

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_vmstat_pgscan_kswapd` | cumulative host pages scanned by kswapd. | pages | Host | — |
| `memory_vmstat_pgscan_direct` | cumulative host pages scanned by direct reclaim. | pages | Host | — |
| `memory_vmstat_pgscan_khugepaged` | cumulative host pages scanned by khugepaged. | pages | Host | — |
| `memory_vmstat_pgsteal_kswapd` | cumulative host pages reclaimed by kswapd. | pages | Host | — |
| `memory_vmstat_pgsteal_direct` | cumulative host pages reclaimed by direct reclaim. | pages | Host | — |
| `memory_vmstat_pgsteal_khugepaged` | cumulative host pages reclaimed by khugepaged. | pages | Host | — |

**Transparent Huge Pages (THP)**

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_vmstat_thp_fault_alloc` | cumulative host transparent-huge-page fault allocations. | events | Host | — |
| `memory_vmstat_thp_fault_fallback` | cumulative host transparent-huge-page faults falling back to base pages. | events | Host | — |
| `memory_vmstat_thp_collapse_alloc` | cumulative host successful transparent-huge-page collapse allocations. | events | Host | — |
| `memory_vmstat_thp_collapse_alloc_failed` | cumulative host failed transparent-huge-page collapse allocations. | events | Host | — |

**NUMA**

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_vmstat_numa_hit` | cumulative pages allocated on the preferred NUMA node. | pages | Host | — |
| `memory_vmstat_numa_miss` | cumulative pages allocated on a nonpreferred NUMA node. | pages | Host | — |
| `memory_vmstat_numa_foreign` | cumulative pages allocated elsewhere although this NUMA node was preferred. | pages | Host | — |
| `memory_vmstat_numa_local` | cumulative pages allocated on the requesting CPU's NUMA node. | pages | Host | — |
| `memory_vmstat_numa_other` | cumulative pages allocated outside the requesting CPU's NUMA node. | pages | Host | — |
| `memory_vmstat_numa_pages_migrated` | cumulative host pages migrated by automatic NUMA balancing. | pages | Host | — |

References:

- [cgroup v2](https://docs.kernel.org/admin-guide/cgroup-v2.html)
- [cgroup v1 memory controller](https://docs.kernel.org/admin-guide/cgroup-v1/memory.html)
- [Transparent Huge Pages](https://docs.kernel.org/admin-guide/mm/transhuge.html)

### Memory Events

These fields come from `memory.events` and count reclaim, memory-limit, and OOM events. Counts include descendants by default; the cgroup v2 `memory_localevents` mount option selects local counts. Mainline kernels provide it in cgroup v2; DiDi custom kernels may also provide it in cgroup v1. Nothing is emitted if the interface is absent. Fields count different conditions and must not be added as independent events.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `memory_events_container_low` | cumulative cgroup reclaim events below memory.low despite low-memory protection. | Count | Container | — |
| `memory_events_container_high` | cumulative cgroup memory.high exceedances that routed tasks to direct reclaim. | Count | Container | — |
| `memory_events_container_max` | cumulative cgroup attempts to exceed memory.max. | Count | Container | — |
| `memory_events_container_oom` | cumulative cgroup allocation failures reaching the OOM state; not a process-kill count. | Count | Container | — |
| `memory_events_container_oom_kill` | cumulative processes in the cgroup killed by an OOM killer. | Count | Container | — |
| `memory_events_container_oom_group_kill` | cumulative cgroup group-OOM kills. | Count | Container | — |

### Free Memory Blocks

Shows free block counts by NUMA node, memory zone, and order. `order=n` means each block contains `2^n` contiguous pages. The value counts blocks, not pages.

| Metric | Description | Unit | Scope | Source | Additional Labels |
| --- | --- | --- | --- | --- | --- |
| `memory_buddyinfo_blocks` | current free buddy-allocator blocks by node, zone and order; each block contains 2^order pages. | blocks | Host | procfs | node, order, zone |

<a id="add-container-reclaim-and-compaction-stall-times"></a>

### Container reclaim and compaction stall times

|Metric|Description|Unit|Target|Source|Labels|
|---|---|---|---|---|---|
| memory_free_container_allocpages_stall | cumulative container global direct-reclaim stall time in milliseconds since tracing started. | milliseconds | Container | eBPF | container_hostname, container_id, container_name, container_namespace, container_qos, container_type, hostname, region |
| memory_free_container_compaction_stall | cumulative container memory compaction stall time in milliseconds since tracing started. | milliseconds | Container | eBPF | same container labels |

These cumulative Gauge values measure task time in global direct reclaim and compaction. Host totals include container work. Missing or ambiguous container records are omitted; container collection failures preserve host output. Loading requires the container probes; a load or attachment failure disables this collector. Container recreation starts a new container total without resetting the host total. BPF reload resets both.

<a id="add-a-host-wide-memcg-reclaim-count"></a>

### Host-wide memcg reclaim count

|Metric|Description|Unit|Target|Source|Labels|
|---|---|---|---|---|---|
| memory_reclaim_directstall | cumulative host memory-cgroup reclaim invocations since tracing started, excluding kswapd. | count | Host | eBPF | host, region |

This Gauge counts host-wide memcg reclaim events, excluding kswapd; it is not a global reclaim count or duration. Host totals include container activity and must not be added to container counts. BPF reload resets the total.

## Network

### TCP Memory

Reports TCP memory usage and its proportion of the limit.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `tcp_memory_limit_pages` | host TCP memory high watermark in pages, from the third tcp_mem value. | pages | Host | — |
| `tcp_memory_usage_bytes` | current host TCP socket memory allocation in bytes. | bytes | Host | — |
| `tcp_memory_usage_pages` | current host TCP socket memory allocation in pages. | pages | Host | — |
| `tcp_memory_usage_percent` | host TCP memory allocation as a percentage of the tcp_mem high watermark; 0 when the watermark is zero. | percent | Host | — |

### Connection Tracking

Host nf_conntrack table usage and capacity come from `/proc/sys/net/netfilter/nf_conntrack_count` and `/proc/sys/net/netfilter/nf_conntrack_max`. The repository configuration disables `net_conntrack` through `BlackList` by default.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `net_conntrack_entry_count` | current entries in the host connection-tracking table. | entries | Host | — |
| `net_conntrack_entry_max` | maximum entries allowed in the host connection-tracking table. | entries | Host | — |

### ARP Neighbors

Counts ARP neighbor entries in host and container network namespaces.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `arp_entries` | current ARP entries in the host network namespace. | Count | Host namespace | — |
| `arp_total` | current ARP cache entries across host and container network namespaces. | Count | Host | — |
| `arp_container_entries` | current ARP entries in the container network namespace. | Count | Container | — |

### Transmit Queues

Qdisc metrics describe backlog, transmitted traffic, drops, and requeues, not queueing latency directly. Only root Qdiscs of matching devices are collected; `noqueue` is skipped. The repository configuration disables `netdev_qdisc` through `BlackList` by default.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `netdev_qdisc_backlog` | current bytes queued for transmission in the queueing discipline. | Bytes | Host | device, kind |
| `netdev_qdisc_current_queue_length` | current packets queued for transmission in the queueing discipline. | Count | Host | device, kind |
| `netdev_qdisc_overlimits_total` | cumulative queueing-discipline overlimit events. | Count | Host | device, kind |
| `netdev_qdisc_requeues_total` | cumulative queueing-discipline requeues after a packet could not be transmitted. | Count | Host | device, kind |
| `netdev_qdisc_drops_total` | cumulative packets dropped by the queueing discipline. | Count | Host | device, kind |
| `netdev_qdisc_bytes_total` | cumulative bytes transmitted by the queueing discipline. | Bytes | Host | device, kind |
| `netdev_qdisc_packets_total` | cumulative packets transmitted by the queueing discipline. | Count | Host | device, kind |

### Hardware Drops

Counts receive-side hardware drops for supported NIC drivers. It prefers `rx_missed_errors`; otherwise it attempts to subtract eBPF software-drop counts from `rx_dropped`. The repository configuration disables `netdev_hw` through `BlackList` by default.

| Metric | Description | Unit | Scope | Source | Additional Labels |
| --- | --- | --- | --- | --- | --- |
| `netdev_hw_rx_dropped_total` | cumulative receive packets dropped by network hardware, by device. | Count | Host | sysfs, eBPF | device, driver |

### RDMA Port Statistics

`netdev_rdma_link_<counter>` exposes per-port kernel counters; available names depend on the driver. Additional labels are `device`, `nodeguid`, `index`, `num_ports`, and `port`.

The new `port` label creates new time series, including on single-port devices. Keep it for port-level queries. For a selected counter, use `sum by (region, hostname, device) (<metric>)` for device totals, or `sum by (region, hostname, device) (rate(<metric>[5m]))` for device rates; replace `<metric>` with the full metric name. Grouping only by `device` mixes identically named devices across hosts.

### NIC Statistics

Collects NIC statistics through proc or netlink. Common metrics follow [Linux `/proc/net/dev`](https://github.com/torvalds/linux/blob/v6.6/net/core/net-procfs.c#L72-L92) semantics:

- `receive_dropped`：`rx_dropped + rx_missed_errors`。
- `receive_frame_errors`：`rx_length_errors + rx_over_errors + rx_crc_errors + rx_frame_errors`。
- `transmit_carrier_errors`：`tx_carrier_errors + tx_aborted_errors + tx_window_errors + tx_heartbeat_errors`。

Netlink also provides detailed error metrics and `receive_nohandler`. Detailed errors may already be included in the aggregates above and must not be added again. Tables show host names; container names insert `container_` after `netdev_`.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `netdev_receive_bytes_total` | cumulative bytes received by the network device. | Bytes | Host, container | device |
| `netdev_receive_packets_total` | cumulative packets received by the network device. | Count | Host, container | device |
| `netdev_receive_multicast_total` | cumulative multicast packets received by the network device. | Count | Host, container | device |
| `netdev_receive_compressed_total` | cumulative compressed packets received by the network device. | Count | Host, container | device |
| `netdev_receive_frame_errors_total` | cumulative receive length, overrun, CRC and frame-alignment errors, matching the proc frame aggregate. | Count | Host, container | device |
| `netdev_receive_errors_total` | cumulative network-device receive errors. | Count | Host, container | device |
| `netdev_receive_dropped_total` | cumulative receive packets dropped or missed by the network device. | Count | Host, container | device |
| `netdev_receive_fifo_errors_total` | cumulative network-device receive FIFO errors. | Count | Host, container | device |
| `netdev_transmit_bytes_total` | cumulative bytes transmitted by the network device. | Bytes | Host, container | device |
| `netdev_transmit_packets_total` | cumulative packets transmitted by the network device. | Count | Host, container | device |
| `netdev_transmit_collisions_total` | cumulative network-device transmit collisions. | Count | Host, container | device |
| `netdev_transmit_errors_total` | cumulative network-device transmit errors. | Count | Host, container | device |
| `netdev_transmit_dropped_total` | cumulative network-device transmit packet drops. | Count | Host, container | device |
| `netdev_transmit_fifo_errors_total` | cumulative network-device transmit FIFO errors. | Count | Host, container | device |
| `netdev_transmit_carrier_errors_total` | cumulative transmit carrier, abort, window and heartbeat errors, matching the proc carrier aggregate. | Count | Host, container | device |
| `netdev_transmit_compressed_total` | cumulative compressed packets transmitted by the network device. | Count | Host, container | device |

### TCP Statistics

Reads network-namespace `/proc/<pid>/net/netstat` and `snmp`, subject to `MetricCollector.Netstat` filters. Tables show host names; container names insert `container_` after `netstat_`.

`OutRsts` counts reset transmission attempts, including failures. `RcvPruned` counts unsuccessful receive-memory reclamation, not discarded packets. `TW` and `TWKilled` count normal- and short-timeout TIME-WAIT events: Linux 3.10 accounts on cleanup, while Linux 6.6 accounts when first scheduling the timer. See the kernel references in the [HELP catalog](metrics_help.csv).

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `netstat_TcpExt_ArpFilter` | cumulative ARP reply suppressions when the reply route uses a different interface. | events | Host, container | — |
| `netstat_TcpExt_BusyPollRxPackets` | cumulative packets received through busy polling. | events | Host, container | — |
| `netstat_TcpExt_DelayedACKLocked` | cumulative delayed-ACK timer events deferred because the socket was locked. | events | Host, container | — |
| `netstat_TcpExt_DelayedACKLost` | cumulative duplicate segments received below the next expected sequence number. | events | Host, container | — |
| `netstat_TcpExt_DelayedACKs` | cumulative delayed ACK timer expirations that trigger an ACK. | events | Host, container | — |
| `netstat_TcpExt_EmbryonicRsts` | cumulative connection requests reset while in SYN-RECEIVED. | events | Host, container | — |
| `netstat_TcpExt_ListenDrops` | cumulative packets dropped by TCP listening sockets. | packets | Host, container | — |
| `netstat_TcpExt_ListenOverflows` | cumulative listening accept-queue overflows. | events | Host, container | — |
| `netstat_TcpExt_OfoPruned` | cumulative out-of-order queue discard attempts under receive-memory pressure. | events | Host, container | — |
| `netstat_TcpExt_OutOfWindowIcmps` | cumulative ICMP errors rejected because the quoted sequence was outside the send window. | events | Host, container | — |
| `netstat_TcpExt_PruneCalled` | cumulative receive-memory pruning attempts. | events | Host, container | — |
| `netstat_TcpExt_RcvPruned` | cumulative receive-memory reclaim attempts that left the socket over its limit. | events | Host, container | — |
| `netstat_TcpExt_SyncookiesFailed` | cumulative invalid SYN cookies received. | events | Host, container | — |
| `netstat_TcpExt_SyncookiesRecv` | cumulative valid SYN cookies received. | events | Host, container | — |
| `netstat_TcpExt_SyncookiesSent` | cumulative SYN cookies sent. | events | Host, container | — |
| `netstat_TcpExt_TCPACKSkippedChallenge` | cumulative challenge ACKs suppressed by ACK rate limiting. | events | Host, container | — |
| `netstat_TcpExt_TCPACKSkippedFinWait2` | cumulative ACKs suppressed in FIN-WAIT-2 by ACK rate limiting. | events | Host, container | — |
| `netstat_TcpExt_TCPACKSkippedPAWS` | cumulative ACKs suppressed after timestamp validation failures. | events | Host, container | — |
| `netstat_TcpExt_TCPACKSkippedSeq` | cumulative ACKs suppressed for invalid sequence numbers. | events | Host, container | — |
| `netstat_TcpExt_TCPACKSkippedTimeWait` | cumulative ACKs suppressed in TIME-WAIT by ACK rate limiting. | events | Host, container | — |
| `netstat_TcpExt_TCPAbortOnClose` | cumulative connections aborted on close with unread data. | events | Host, container | — |
| `netstat_TcpExt_TCPAbortOnData` | cumulative TCP aborts due to zero SO_LINGER or data arriving after receive shutdown. | events | Host, container | — |
| `netstat_TcpExt_TCPAbortOnLinger` | cumulative FIN-WAIT-2 connections aborted by TCP_LINGER2 policy. | events | Host, container | — |
| `netstat_TcpExt_TCPAbortOnMemory` | cumulative TCP aborts due to orphan-socket memory or count limits. | events | Host, container | — |
| `netstat_TcpExt_TCPAbortOnTimeout` | cumulative TCP connections aborted after timer or retry limits. | events | Host, container | — |
| `netstat_TcpExt_TCPLossFailures` | cumulative first retransmission timeouts in the Loss congestion-control state. | events | Host, container | — |
| `netstat_TcpExt_TCPLossProbeRecovery` | cumulative tail-loss probes that recovered a loss. | events | Host, container | — |
| `netstat_TcpExt_TCPLossProbes` | cumulative tail-loss probes sent. | events | Host, container | — |
| `netstat_TcpExt_TCPLossUndo` | cumulative loss-state congestion-window reductions undone. | events | Host, container | — |
| `netstat_TcpExt_TCPLostRetransmit` | cumulative retransmitted packets considered lost again. | events | Host, container | — |

Only selected TcpExt fields are listed. See Linux kernel documentation for other fields and version differences.

References:

- [TCP/SNMP counters](https://docs.kernel.org/networking/snmp_counter.html)

### Socket Usage

Reads network-namespace `/proc/<pid>/net/sockstat`. Tables show host names; container names insert `container_` after `sockstat_`. `mem` and `mem_bytes` are emitted only for the host.

A container prefix identifies the collection context; TCP `orphan`, `alloc` and `mem` remain kernel-wide. TCP `tw` is kernel-wide in [Linux 3.10](https://github.com/torvalds/linux/blob/v3.10/net/ipv4/proc.c#L53-L67) and per network namespace in [Linux 6.6](https://github.com/torvalds/linux/blob/v6.6/net/ipv4/proc.c#L51-L73). Do not sum repeated global values across containers.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `sockstat_sockets_used` | current allocated sockets reported by sockstat in the host network namespace. | sockets | Host, container | — |
| `sockstat_TCP_inuse` | current IPv4 TCP sockets in use in the network namespace. | sockets | Host, container | — |
| `sockstat_TCP_orphan` | current TCP sockets without a user-space file handle; kernel-wide count. | sockets | Host, container | — |
| `sockstat_TCP_tw` | current TCP TIME-WAIT sockets; namespace scope depends on kernel version. | sockets | Host, container | — |
| `sockstat_TCP_alloc` | current allocated TCP sockets; kernel-wide count. | sockets | Host, container | — |
| `sockstat_TCP_mem` | current TCP socket memory allocation in pages; kernel-wide count. | pages | Host | — |
| `sockstat_UDP_inuse` | current IPv4 UDP sockets in use in the network namespace. | sockets | Host, container | — |

## I/O

### Configuration

`blk_iostat`, `iotracing`, `blk_iotrace`, `blk_throtl`, `blk_iocost`, and `blk_device_health` are enabled
by default. Add a feature name to the global `BlackList` and restart Huatuo
to disable it. `blk_iostat` provides disk metrics. `iotracing` runs automatic diagnostics independently. Disabling `blk_device_health` stops health events, evidence collection, and related metrics.

### Latency and IO size distributions

`blk_iotrace` measures read/write IO latency and size distributions for SCSI/SAS,
NVMe, and virtio disks and containers. Only disks with `iostats` and
request-time accounting enabled at startup are included. Disabling these settings
during operation is unsupported.
If software blk-crypto fallback is initialized at startup, the entire
`blk_iotrace` collector remains disabled.

SCSI issued sizes use the kernel's 16-bit sector count and wrap at 32 MiB.
When requests merge different blkcgs, container issued-size attribution is
approximate; host accounting is unaffected.

Block device additions, removals, or recreation restart `blk_iotrace`,
`blk_throtl`, and `blk_iocost` collection. Data for all disks may be omitted during
the transition.

Bucket values count IOs in the collection interval at or below the `le` upper
bound; `+Inf` is the total. Latency bounds are in seconds and size bounds in
bytes. Metrics are interval Gauges.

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

|Metric|Description|Unit|Scope|
|---|---|---|---|
| blk_iotrace_q2d_seconds_bucket | block I/O queue-to-issue latency observations <= le seconds between successful collections. | observations; le: seconds | Host |
| blk_iotrace_d2c_seconds_bucket | block I/O issue-to-complete latency observations <= le seconds between successful collections. | observations; le: seconds | Host |
| blk_iotrace_q2g_seconds_bucket | block I/O queue-to-get-request latency observations <= le seconds between successful collections. | observations; le: seconds | Host |
| blk_iotrace_container_q2d_seconds_bucket | block I/O queue-to-issue latency observations <= le seconds between successful collections. | observations; le: seconds | Container |
| blk_iotrace_container_d2c_seconds_bucket | block I/O issue-to-complete latency observations <= le seconds between successful collections. | observations; le: seconds | Container |
| blk_iotrace_container_q2g_seconds_bucket | block I/O queue-to-get-request latency observations <= le seconds between successful collections. | observations; le: seconds | Container |
| blk_iotrace_queued_io_size_bytes_bucket | queued block I/O size observations <= le bytes between successful collections. | observations; le: bytes | Host |
| blk_iotrace_issued_io_size_bytes_bucket | final-completion request size observations <= le bytes between successful collections. | observations; le: bytes | Host |
| blk_iotrace_container_queued_io_size_bytes_bucket | queued block I/O size observations <= le bytes between successful collections. | observations; le: bytes | Container |
| blk_iotrace_container_issued_io_size_bytes_bucket | final-completion request size observations <= le bytes between successful collections. | observations; le: bytes | Container |
| blk_iotrace_interval_start_timestamp_seconds | Unix timestamp of the previous successful blk_iotrace collection that begins the exported interval. | Unix seconds | Host |
| blk_iotrace_interval_end_timestamp_seconds | Unix timestamp of the current successful blk_iotrace collection that ends the exported interval. | Unix seconds | Host |

The 17 latency bounds in seconds are `0.00005`, `0.0001`, `0.00025`, `0.0005`,
`0.001`, `0.002`, `0.004`, `0.008`, `0.016`, `0.032`, `0.064`, `0.128`,
`0.256`, `0.512`, `1`, `2`, and `+Inf`.

#### Grafana

**blk_iotrace Intervals** in **Metric Dashboard - Host View** and
**Container blk_iotrace Intervals** in **Metric Dashboard - Container View**
show latency distributions and I/O counts by collection interval. In the host
view, selecting multiple hosts groups their samples into shared time windows
of at least one minute.
Click a bar to see that window's histograms in **Selected Latency Distribution** and **Selected Interval IO Size Distribution**.
The interval charts use Business Charts (`volkovlabs-echarts-panel`).

#### Migrating former metrics

Update custom dashboards and alerts after upgrading. The table omits the
`huatuo_bamai_` prefix:

|Former metric|Replacement|
|---|---|
|`iolatency_blkdisk_d2c`|`blk_iotrace_d2c_seconds_bucket`|
|`iolatency_container_blkdisk_d2c`|`blk_iotrace_container_d2c_seconds_bucket`|
|`iolatency_blkdisk_q2c`, `iolatency_container_blkdisk_q2c`|No direct equivalent; select Q2G, Q2D, or D2C for the required stage|
|`iolatency_blkdisk_freeze`|`blk_device_health_freeze_total`, still a Counter|

`disk` now contains names such as `sda` instead of device numbers such as `8:0`.
The new `operation` label distinguishes reads and writes. Former `zone`
numbers are replaced by cumulative `le` bounds in seconds, listed above;
they cannot be mapped by index. For a range `(a, b]`, subtract the `le=a`
value from the `le=b` value.

Former latency metrics counted only IOs of at least 20 ms. New metrics cover
all read/write IO on supported disks, and D2C starts at the last dispatch.
Adjust alerts for the new stages and bounds rather than only renaming metrics.

Latency buckets change from cumulative Counters to interval Gauges. Do not
apply `rate()` or `increase()` to them. Query directly for one interval;
for example, sum read D2C samples for a disk over the last five minutes:

```promql
sum_over_time(huatuo_bamai_blk_iotrace_d2c_seconds_bucket{disk="sda",operation="read",le="+Inf"}[5m])
```

### Hardware

```bash
# HELP huatuo_bamai_blk_device_health_freeze_total the disk freeze event count
# TYPE huatuo_bamai_blk_device_health_freeze_total counter
huatuo_bamai_blk_device_health_freeze_total{disk="sda",hostname="hostname",region="dev"} 0
```

|Metric|Description|Unit|Scope|Labels|
|---|---|---|---|---|
| blk_device_health_freeze_total | cumulative block-device freeze events; resets when the device is replaced. | count | Host | host, region, disk |

View this metric under **Overview → Selected Metric** in **Metric Dashboard - Host View**.

### blk-throttle waits

`blk_throtl` counts IOs delayed by blk-throttle and their mean queue wait.
Each IO is counted when it leaves the queue; its wait starts at its first
queue entry.

|Metric|Description|
|---|---|
|`blk_throtl_delayed_io_count`|IOs that finished waiting in the collection interval|
|`blk_throtl_delayed_average_wait_ms`|Mean queue wait for those IOs, in milliseconds|
|`blk_throtl_container_delayed_io_count`|Container IOs that finished waiting in the collection interval|
|`blk_throtl_container_delayed_average_wait_ms`|Mean container queue wait, in milliseconds|

Metrics distinguish `disk` and `operation` (`read` or `write`). `scope=host`
is the host total; `scope=other` is its portion without container attribution.
Container series use container labels instead of `scope`. All four metrics
are interval Gauges.

Container discovery is optional; host collection does not require kubelet.
Failed lookups or invalid labels send the current data to `other`; recovered
associations do not replay past intervals. After temporary collection failure,
the first successful collection rebuilds the baseline and the next resumes
output, without filling the failed interval. Errors that stop collection
require troubleshooting and a Huatuo restart.

After cgroup release, uncollected tail wait deltas are included in Host and
Other without container attribution. Results can undercount if one series on
one CPU completes at least 67,108,864 waits, or accumulates about 2.749 million
seconds of waiting, between successful collections.

### blk_iocost waits

`blk_iocost` measures waits caused by insufficient IOCOST budget. Waiting starts
when the IO enters the wait queue and ends at its final wakeup; the full wait
belongs to the collection interval in which it ends.

|Metric|Description|
|---|---|
|`blk_iocost_delayed_io_count`|Read/write IOs that finished waiting in the interval|
|`blk_iocost_delayed_average_wait_ms`|Mean wait for those IOs, in milliseconds|
|`blk_iocost_container_delayed_io_count`|Container read/write IOs that finished waiting in the interval|
|`blk_iocost_container_delayed_average_wait_ms`|Mean container IO wait, in milliseconds|

These interval Gauges use `disk` (`sda`, `nvme0n1`, etc.) and `operation` (`read` or
`write`). `scope=host` includes all containers; `scope=other` is the portion
without container attribution.

Container discovery is optional; host collection does not require kubelet.
Failed lookups or invalid labels send the current data to `other`; recovered
associations do not replay past intervals. After temporary collection failure,
the first successful collection rebuilds the baseline and the next resumes
output, without filling the failed interval. Errors that stop collection
require troubleshooting and a Huatuo restart.

After cgroup release, uncollected tail wait deltas are included in Host and
Other without container attribution. Results can undercount if one series on
one CPU completes at least 67,108,864 waits, or accumulates about 2.749 million
seconds of waiting, between successful collections. For example, 10,240 waits
for one series, each lasting 270 seconds and settled on that CPU in the same
interval, exceed the wait-time capacity.

IOCOST requires a non-PREEMPT_RT Linux kernel with IOCOST functions,
BPF/BTF, and kprobes.

### Device health

`blk_device_health` records these events:

|Event type|Trigger|
|---|---|
|`block_error`|A normal block request completes with an error|
|`nvme_timeout`|An NVMe request times out|
|`nvme_reset`|An NVMe reset request is accepted, not necessarily completed; event only, without evidence commands|
|`nvme_state_change`|An NVMe controller changes state|
|`scsi_timeout`|A SCSI command times out|
|`md_sync_action`|An MD sync action changes|
|`md_degraded`|The number of unavailable MD members changes|
|`md_member_state`|An MD member changes state or disappears|

If an NVMe state name is unavailable, `new_state` is `unknown` and
`new_state_raw` retains the numeric state.

Block errors, NVMe and SCSI timeouts, and MD members entering `faulty`,
`blocked`, `write_error`, or `removed` trigger evidence collection. A uniquely
resolved NVMe target uses read-only `nvme-cli` commands; SCSI uses read-only
`smartctl` commands. Ambiguous targets retain the event without scanning other
devices. MD monitoring does not require `mdadm`.
Older `smartctl` versions without JSON support report only the overall SMART health result.
Evidence commands use the resolved physical disk or NVMe controller; the
event's `device` can retain an MD member's partition name.
Evidence commands for the same device are suppressed while running and for
a 60-second cooldown; raw events remain independent.

The `huatuo_bamai_blk_device_health_` Counters track events since process startup:

|Metric suffix|Labels|Description|
|---|---|---|
|`block_errors_total`|disk, operation, status|Block-layer errors|
|`nvme_timeouts_total`|disk|NVMe timeouts|
|`nvme_resets_total`|disk|Accepted NVMe reset requests|
|`scsi_timeouts_total`|disk|SCSI timeouts|
|`collection_errors_total`|disk, reason|Evidence collection failures|
|`event_persistence_failures_total`|reason|Event save errors|

MD and NVMe controller state changes are stored as events, without a current
state Gauge. Counters update before events are saved; save failures are
counted by `event_persistence_failures_total{reason="save_error"}`.

Accepted health events are stored as individual documents. Unavailable or
inapplicable optional fields are omitted:

|Field|Description|
|---|---|
|`type`|Event type|
|`device`|Event device name; MD member events may retain a partition name|
|`array`, `member`|MD array and member names|
|`old_state`, `new_state`|MD state transition; NVMe provides only the new state|
|`new_state_raw`|Numeric NVMe controller state|
|`operation`, `io_error_status`, `sector`|Block operation, error, and starting sector|
|`collection_status`|`ok`, `partial`, `unsupported`, `timeout`, or `error`|
|`nvme`, `scsi`|Protocol health evidence collected after the event|

NVMe evidence includes `critical_warning`, `media_errors_total`, and up to
eight error-log entries with status code, NSID, and LBA. SCSI evidence includes
overall health, ASC/ASCQ, temperature, defect counts, read/write/verify error
counts, and pending-defect counts with up to eight sample LBAs.

### Disk Statistics

`blk_iostat` reads `/proc/diskstats` and publishes cumulative request counts, byte counts, and I/O durations for each host block device. When aggregating by host, select non-overlapping devices for the workload you want to observe. Avoid summing whole disks with their partitions or logical volumes with their underlying devices.

The former `diskio_` metric prefix changes to `blk_iostat_`, and the disk-name
label changes from `device` to `disk`. Update custom queries and legends;
metric types and cumulative accounting are unchanged.

Use `rate()` to calculate IOPS, throughput, and average queue length. For mean read or write latency in milliseconds, divide the corresponding duration rate by the completed request rate and multiply by 1000. Leave intervals with no completed requests empty.

When upgrading, remove any `diskio` and `blk_iostat` entries from both `BlackList` and the `--disable-tracing` startup option. Restart and confirm that `/metrics` includes `huatuo_bamai_blk_iostat_read_requests_total`.

Migrate queries for the old `iotracing_*` disk metrics to the corresponding counters below. The former `blk_iostat_io_in_progress` reported the instantaneous number of in-flight requests. Reassess alert thresholds when switching to average queue length. Retire alerts based on disk utilization or CPU iowait from these collectors.

| Metric | Description | Unit | Scope | Additional Labels |
| --- | --- | --- | --- | --- |
| `blk_iostat_read_requests_total` | cumulative completed block-device read requests. | Count | Host | disk |
| `blk_iostat_write_requests_total` | cumulative completed block-device write requests. | Count | Host | disk |
| `blk_iostat_read_bytes_total` | cumulative bytes read from the block device. | Bytes | Host | disk |
| `blk_iostat_written_bytes_total` | cumulative bytes written to the block device. | Bytes | Host | disk |
| `blk_iostat_read_time_seconds_total` | cumulative time spent on completed block-device reads in seconds. | seconds | Host | disk |
| `blk_iostat_write_time_seconds_total` | cumulative time spent on completed block-device writes in seconds. | seconds | Host | disk |
| `blk_iostat_weighted_io_time_seconds_total` | Cumulative weighted I/O time. Use `rate()` for the mean number of requests in flight. | seconds | Host | disk |

### XFS

`xfs` collects per-device host statistics from sysfs with the additional label `device`. `xfs_log_free_bytes` is a Gauge; metrics ending in `_total` are cumulative Counters.

| Metric | Description | Unit |
| --- | --- | --- |
| `xfs_log_free_bytes` | Free log space | Bytes |
| `xfs_log_space_sleep_total` | Cumulative waits for log space | Count |
| `xfs_alloc_blocks_total` | Cumulative allocated blocks | Blocks |
| `xfs_alloc_extents_total` | Cumulative allocated extents | Count |
| `xfs_inode_attempts_total` | Cumulative inode-cache requests | Count |
| `xfs_inode_missed_total` | Cumulative inode-cache misses | Count |
| `xfs_buf_busy_locked_total` | Cumulative busy-buffer lock events | Count |
| `xfs_buf_locked_waited_total` | Cumulative buffer-lock waits | Count |

`xfs_log_free_bytes` is omitted when free log space is unavailable. Restart `huatuo-bamai` after adding an XFS mount.

## System Events

### Soft Lockups

Records soft lockup events detected by the kernel.

| Metric | Description | Unit | Scope | Source | Additional Labels |
| --- | --- | --- | --- | --- | --- |
| `softlockup_total` | cumulative host soft-lockup events observed by this process. | Count | Host | eBPF | — |

### Hung Tasks

Records hung-task events detected by the kernel.

| Metric | Description | Unit | Scope | Source | Additional Labels |
| --- | --- | --- | --- | --- | --- |
| `hungtask_total` | cumulative host hung-task events observed by this process. | Count | Host | eBPF | — |

### attribute hungtask events and counts to containers

|Metric|Description|Unit|Target|Source|Labels|
|---|---|---|---|---|---|
| hungtask_container_total | cumulative hung-task events attributed to this container by this process. | count | Container | BPF + CSS cache | container_hostname, container_id, container_name, container_namespace, container_qos, container_type, hostname, region |

Container counts are included in the host Counter and are independent of trace backoff. Events with unresolved container attribution still contribute to the host count. Container exit removes its count; agent restart resets counts. Repeated reports of the same blocked task count as separate events.

## GPU

### MetaX

The repository configuration disables `metax_gpu` through `BlackList` by default. Meet the device and SDK dependencies before enabling it.

| Metric | Description | Unit | Additional Labels |
| --- | --- | --- | --- |
| `metax_gpu_sdk_info` | MetaX SML SDK version in labels; always 1. | 1 | version |
| `metax_gpu_driver_info` | MetaX GPU driver version in labels; always 1. | 1 | version |
| `metax_gpu_info` | MetaX GPU identity and topology in labels; always 1. | 1 | gpu, model, uuid, bios_version, bdf, mode, die_count |
| `metax_gpu_board_power_watts` | current MetaX GPU board power consumption in watts. | W | gpu |
| `metax_gpu_pcie_link_speed_gt_per_second` | current MetaX GPU PCIe link speed in gigatransfers per second. | GT/s | gpu |
| `metax_gpu_pcie_link_width_lanes` | current MetaX GPU PCIe link width in lanes. | lanes | gpu |
| `metax_gpu_pcie_receive_bytes_per_second` | MetaX GPU PCIe receive throughput in bytes per second, as reported by SML. | bytes/second | gpu |
| `metax_gpu_pcie_transmit_bytes_per_second` | MetaX GPU PCIe transmit throughput in bytes per second, as reported by SML. | bytes/second | gpu |
| `metax_gpu_metaxlink_link_speed_gt_per_second` | current MetaX GPU MetaXLink link speed in gigatransfers per second. | GT/s | gpu, metaxlink |
| `metax_gpu_metaxlink_link_width_lanes` | current MetaX GPU MetaXLink link width in lanes. | lanes | gpu, metaxlink |
| `metax_gpu_metaxlink_receive_bytes_per_second` | MetaX GPU MetaXLink receive throughput in bytes per second, as reported by SML. | bytes/second | gpu, metaxlink |
| `metax_gpu_metaxlink_transmit_bytes_per_second` | MetaX GPU MetaXLink transmit throughput in bytes per second, as reported by SML. | bytes/second | gpu, metaxlink |
| `metax_gpu_metaxlink_receive_bytes_total` | cumulative MetaXLink bytes received, as reported by SML. | Bytes | gpu, metaxlink |
| `metax_gpu_metaxlink_transmit_bytes_total` | cumulative MetaXLink bytes transmitted, as reported by SML. | Bytes | gpu, metaxlink |
| `metax_gpu_metaxlink_aer_errors_total` | cumulative MetaXLink PCIe advanced error reports by correctability, as reported by SML. | Count | gpu, metaxlink, error_type |
| `metax_gpu_status` | MetaX GPU die health code: 0 for normal; other codes identify SDK-defined faults. | — | gpu, die |
| `metax_gpu_temperature_celsius` | current MetaX GPU die temperature in degrees Celsius. | celsius | gpu, die |
| `metax_gpu_utilization_percent` | MetaX GPU die utilization reported by SML; percent (0-100), by IP block. | percent | gpu, die, ip |
| `metax_gpu_memory_total_bytes` | total MetaX GPU die memory capacity in bytes. | bytes | gpu, die |
| `metax_gpu_memory_used_bytes` | current allocated MetaX GPU die memory in bytes. | bytes | gpu, die |
| `metax_gpu_clock_mhz` | current MetaX GPU die clock frequency in megahertz, by IP block. | MHz | gpu, die, ip |
| `metax_gpu_clocks_throttling` | active MetaX GPU clock-throttling reason in labels; 1 while reported, omitted when inactive. | — | gpu, die, reason |
| `metax_gpu_dpm_performance_level` | current MetaX GPU dynamic power-management performance level, using SML codes by IP block. | — | gpu, die, ip |
| `metax_gpu_ecc_memory_errors_total` | cumulative MetaX GPU ECC errors by memory location and error type, as reported by SML. | Count | gpu, die, memory_type, error_type |
| `metax_gpu_ecc_memory_retired_pages_total` | cumulative MetaX GPU memory pages retired because of ECC errors, as reported by SML. | Count | gpu, die |

### Iluvatar

Iluvatar CoreX GPU collection requires the IXML management library. Startup searches `HUATUO_ILUVATAR_IXML_LIB` when set, then `/usr/local/corex/lib64/libixml.so`, `/usr/local/corex/lib/libixml.so`, and `libixml.so` on the dynamic linker path. The library may export native `ixml*` symbols, NVML-compatible `nvml*` aliases, or both. Required symbols cover initialization, device enumeration, name, and UUID; optional telemetry symbols that are absent are treated as unsupported and do not disable the collector. On CoreX 5.1.0 with driver 5.0.0, `nvmlDeviceGetPowerUsage` is an alias of `ixmlDeviceGetPowerUsage` and both return the same integer watt value reported by `ixsmi`.

When `EnabledModules` is empty, remove `iluvatar_gpu` from `BlackList` and restart `huatuo-bamai` to enable it. When `EnabledModules` is nonempty, add `iluvatar_gpu` to that list; `BlackList` is ignored. The process must be able to open the library and the GPU device nodes. In a container, mount the host CoreX installation, for example `/usr/local/corex`, expose the Iluvatar device nodes, and set `LD_LIBRARY_PATH` or `HUATUO_ILUVATAR_IXML_LIB` if the library is not on a searched path. Confirm the collector is active and that `huatuo_bamai_iluvatar_gpu_*` metrics appear after enabling it.

| Metric | Description | Unit | Additional Labels |
| --- | --- | --- | --- |
| `iluvatar_gpu_sdk_info` | Iluvatar IXML SDK version in labels; always 1. | 1 | version |
| `iluvatar_gpu_driver_info` | Iluvatar GPU driver version in labels; always 1. | 1 | version |
| `iluvatar_gpu_info` | Iluvatar GPU identity in labels; always 1. | 1 | gpu, model, uuid, serial, bdf |
| `iluvatar_gpu_board_power_watts` | current Iluvatar GPU board power consumption in watts. | W | gpu |
| `iluvatar_gpu_pcie_link_generation` | current Iluvatar GPU PCIe link generation. | — | gpu |
| `iluvatar_gpu_pcie_link_width_lanes` | current Iluvatar GPU PCIe link width in lanes. | lanes | gpu |
| `iluvatar_gpu_pcie_receive_bytes_per_second` | Iluvatar GPU PCIe receive throughput in bytes per second, as reported by IXML. | bytes/second | gpu |
| `iluvatar_gpu_pcie_transmit_bytes_per_second` | Iluvatar GPU PCIe transmit throughput in bytes per second, as reported by IXML. | bytes/second | gpu |
| `iluvatar_gpu_temperature_celsius` | current Iluvatar GPU temperature in degrees Celsius. | celsius | gpu |
| `iluvatar_gpu_fan_speed_percent` | current Iluvatar GPU fan speed as a percentage of the maximum. | percent | gpu |
| `iluvatar_gpu_utilization_percent` | Iluvatar GPU utilization reported by IXML; percent (0-100), by IP block. | percent | gpu, ip |
| `iluvatar_gpu_memory_total_bytes` | total Iluvatar GPU memory capacity in bytes. | bytes | gpu |
| `iluvatar_gpu_memory_used_bytes` | current allocated Iluvatar GPU memory in bytes. | bytes | gpu |
| `iluvatar_gpu_clock_mhz` | current Iluvatar GPU clock frequency in megahertz, by IP block. | MHz | gpu, ip |
| `iluvatar_gpu_ecc_memory_errors_total` | cumulative Iluvatar GPU aggregate ECC errors by error type, as reported by IXML. | Count | gpu, error_type |

### MThreads

MThreads GPU collection requires the MTML management library. Startup searches for `libmtml.so.2`, then `libmtml.so`.

Remove `mthreads_gpu` from `BlackList` and restart `huatuo-bamai` to enable it. `EnableHealth`, `EnablePCIe`, and `EnableMTLink` in `MetricCollector.Mthreads` control the corresponding metric groups.

| Metric | Description | Unit | Additional Labels |
| --- | --- | --- | --- |
| `mthreads_gpu_library_info` | MTML library version in labels; always 1. | 1 | version |
| `mthreads_gpu_device_info` | GPU identity in labels; always 1. | 1 | gpu, name, brand, serial |
| `mthreads_gpu_device_pci_info` | GPU PCI identity in labels; always 1. | 1 | gpu, sbdf |
| `mthreads_gpu_device_spec` | GPU static hardware specifications in labels; always 1. | 1 | gpu, cores |
| `mthreads_gpu_device_bios_version` | GPU BIOS version in labels; always 1. | 1 | gpu, bios |
| `mthreads_gpu_device_musa_capability` | GPU MUSA compute capability in labels; always 1. | 1 | gpu, musa_capability |
| `mthreads_gpu_memory_info` | GPU memory specifications in labels; always 1. | 1 | gpu, type, vendor, bus_width |
| `mthreads_gpu_pcie_link_max_speed_gt_per_sec` | GPU PCIe max link speed in GT/s (hardware capability). | GT/s | gpu |
| `mthreads_gpu_pcie_link_max_width_lanes` | GPU PCIe max link width in lanes (hardware capability). | lanes | gpu |
| `mthreads_gpu_device_power_watts` | GPU device power in watts. | W | gpu |
| `mthreads_gpu_gpu_temperature_celsius` | GPU temperature in degrees Celsius. | celsius | gpu |
| `mthreads_gpu_memory_temperature_celsius` | GPU memory temperature in degrees Celsius. | celsius | gpu |
| `mthreads_gpu_gpu_utilization_percent` | GPU utilization reported by MTML; percent (0-100). | percent | gpu |
| `mthreads_gpu_memory_utilization_percent` | GPU memory utilization reported by MTML; percent (0-100). | percent | gpu |
| `mthreads_gpu_memory_total_bytes` | total GPU memory in bytes. | bytes | gpu |
| `mthreads_gpu_memory_used_bytes` | used GPU memory in bytes. | bytes | gpu |
| `mthreads_gpu_gpu_clock_mhz` | GPU clock in MHz. | MHz | gpu |
| `mthreads_gpu_gpu_max_clock_mhz` | GPU max clock in MHz. | MHz | gpu |
| `mthreads_gpu_memory_clock_mhz` | GPU memory clock in MHz. | MHz | gpu |
| `mthreads_gpu_memory_max_clock_mhz` | GPU memory max clock in MHz. | MHz | gpu |
| `mthreads_gpu_gpu_voltage_volts` | GPU voltage in volts. | V | gpu |
| `mthreads_gpu_gpu_power_limit_watts` | GPU enforced power limit in watts. | W | gpu |
| `mthreads_gpu_gpu_power_default_limit_watts` | GPU default power management limit in watts. | W | gpu |
| `mthreads_gpu_fan_rpm` | GPU fan speed in RPM. | RPM | gpu, fan |
| `mthreads_gpu_fan_speed_percent` | current GPU fan speed reported by MTML; percent (0-100). | percent | gpu, fan |
| `mthreads_gpu_gpu_pstate` | current GPU performance state: 0 denotes P0; other values use MTML performance-state codes. | — | gpu |
| `mthreads_gpu_vpu_utilization_percent` | GPU VPU utilization reported by MTML; percent (0-100). | percent | gpu |
| `mthreads_gpu_vpu_encoder_utilization_percent` | GPU VPU encoder utilization reported by MTML; percent (0-100). | percent | gpu |
| `mthreads_gpu_vpu_decoder_utilization_percent` | GPU VPU decoder utilization reported by MTML; percent (0-100). | percent | gpu |
| `mthreads_gpu_vpu_clock_mhz` | GPU VPU clock in MHz. | MHz | gpu |
| `mthreads_gpu_pcie_link_speed_gt_per_sec` | GPU PCIe current link speed in GT/s. | GT/s | gpu |
| `mthreads_gpu_pcie_link_width_lanes` | GPU PCIe current link width in lanes. | lanes | gpu |
| `mthreads_gpu_pcie_replay_total` | cumulative GPU PCIe replay events, as reported by MTML. | Count | gpu |
| `mthreads_gpu_mtlink_state` | GPU MtLink state (0=DOWN,1=UP,2=DOWNGRADE). | — | gpu, link |
| `mthreads_gpu_mtlink_link_bandwidth_gb_s` | GPU MtLink per-link max bandwidth in GB/s (device static spec, not live throughput). | GB/s | gpu |
| `mthreads_gpu_mtlink_link_count` | GPU MtLink max number of supported links (device static spec). | Links | gpu |
