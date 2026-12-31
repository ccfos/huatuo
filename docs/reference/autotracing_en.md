---
title: AutoTracing Fields
type: docs
description:
author: HUATUO Team
date: 2026-01-11
weight: 2
---

This reference covers AutoTracing record fields, units, and examples. See [AutoTracing](/docs/key-feature/autotracing_en.md) for use cases and [Node Configuration](/docs/configuration/huatuo-bamai-configuration_en.md) for settings. Thresholds below are built-in defaults that configuration files can override.

## Results

Automatic tracing events are written to Elasticsearch or local files according to enabled storage settings. Filter by `tracer_type=autotracing`, `tracer_name`, host or container identifiers, and time range. The JSON examples illustrate field structure, not measured results.

CPU examples use `perf`. With `profiler`, events retain trigger metrics; profiles are stored separately in Elasticsearch with the same `tracer_task_id`. See [Node Configuration](/docs/configuration/huatuo-bamai-configuration_en.md#7-automatic-tracing) for storage requirements and viewing instructions.

### Common Fields

Records contain these common fields. Container fields are provided only when a container is associated.

| Field | Description |
| --- | --- |
| `hostname` | Node hostname |
| `region` | Node region |
| `uploaded_timestamp` | Data upload time |
| `container_id` | Container ID |
| `container_hostname` | Container hostname |
| `container_namespace` | Container's Kubernetes namespace |
| `container_type` | Container type |
| `container_qos` | Container QoS class |
| `tracer_name` | Event name, such as `cpusys` or `memburst` |
| `tracer_task_id` | Collection ID shared by the trigger and its profile windows |
| `tracer_id` | Record ID. The trigger uses the collection ID; every profile window has its own record ID |
| `started_timestamp` | Trace start time |
| `tracer_type` | Observation type; always `autotracing` for AutoTracing records |
| `tracer_data` | Event-specific data described below |

### Host CPU

Tracer: `cpusys`. Select `perf` (default) or `profiler` with `AutoTracing.CPUSys.ToolName`.

Periodically reads `/proc/stat` to detect host system, user (`user + nice`), and executing-total (`user + nice + system + irq + softirq`) CPU bursts, including container work. Any group triggers profiling when both utilization and its increase strictly exceed its thresholds. Default utilization/increase thresholds are system 45%/20 percentage points, user 75%/45 percentage points, and total 90%/55 percentage points.

All three groups share a capture and a default 30-minute cooldown. Thresholds are configured under CPUSys independently of CPUIdle; see the [configuration reference](../configuration/huatuo-bamai-configuration_en.md). Records retain system fields and add matching `user_percent*` and `total_percent*` fields; zero-valued additional fields are omitted.

Example with some common fields omitted:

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

| Field | Description |
| --- | --- |
| `system_percent` | Host system-mode CPU utilization at trigger time (%) |
| `system_percent_threshold` | System-mode utilization threshold (%) |
| `system_percent_delta` | Increase between consecutive samples (percentage points) |
| `system_percent_delta_threshold` | Increase threshold (percentage points) |
| `profile_tool` | Tool used for this capture, either `perf` or `profiler`. Historical records may omit this field. |
| `flamedata` | `perf`: flame graph frames, with fields listed below. `profiler`: `null`; query the separate profile using the event `tracer_task_id` |
| `flamedata.level` | Stack depth |
| `flamedata.value` | Sample count for the frame, including children |
| `flamedata.self` | Sample count for the frame alone, excluding children |
| `flamedata.label` | Function or process name |

### Container CPU

Tracer: `cpuidle`. Select `perf` (default) or `profiler` with `AutoTracing.CPUIdle.ToolName`.

Periodically reads container cgroup CPU statistics. Container-level CPU sampling starts when user, system, or total utilization exceeds both its utilization threshold and its increase threshold between consecutive samples.

The default cooldown is 30 minutes per container. `AutoTracing.CPUIdle.Filter` controls target scope. Built-in thresholds:

| Metric | Utilization Threshold | Increase Threshold |
| --- | --- | --- |
| User | 75% | 45 percentage points |
| System | 45% | 20 percentage points |
| Total | 90% | 55 percentage points |

Example with some common fields omitted:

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

| Field | Description |
| --- | --- |
| `user_percent` / `user_percent_threshold` | Container user-mode CPU utilization at trigger time (%) and its threshold |
| `user_percent_delta` / `user_percent_delta_threshold` | User-mode utilization increase (percentage points) and its threshold |
| `system_percent` / `system_percent_threshold` | Container system-mode CPU utilization at trigger time (%) and its threshold |
| `system_percent_delta` / `system_percent_delta_threshold` | System-mode utilization increase (percentage points) and its threshold |
| `total_percent` / `total_percent_threshold` | Container total CPU utilization at trigger time (%) and its threshold |
| `total_percent_delta` / `total_percent_delta_threshold` | Total utilization increase (percentage points) and its threshold |
| `profile_tool` | Tool used for this capture, either `perf` or `profiler`. Historical records may omit this field. |
| `flamedata` | `perf`: container flame graph frames, with the same fields as `cpusys`. `profiler`: `null`; query the separate profile using the event `tracer_task_id` |

### Container D-State Load

Tracer: `dload`.

In normal mode, dload reads container process states through the cgroup v1 netlink interface to calculate an exponential moving average (EMA) of uninterruptible (D-state) process load. It triggers when the EMA exceeds the threshold (default: 5), with a default 30-minute cooldown per container.

Results include kernel stacks of container and host D-state processes. `AutoTracing.IssuesList` labels known issues.

With `EnableDebug` on cgroup v2, dload attempts to collect stacks for tasks in all states in one container and on the host at each `Interval`. Debug events omit `nr_sleeping`, `nr_running`, `nr_stopped`, `nr_uninterruptible`, `nr_iowait`, `load_avg`, and `dload_avg`.

Example of a cgroup v1 event with some common fields omitted:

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

| Field | Description |
| --- | --- |
| `threshold` | D-state load EMA trigger threshold |
| `nr_sleeping` | Sleeping processes in the container |
| `nr_running` | Running processes in the container |
| `nr_stopped` | Stopped processes in the container |
| `nr_uninterruptible` | Uninterruptible (D-state) processes in the container |
| `nr_iowait` | Processes waiting for I/O in the container |
| `load_avg` | Container load average at trigger time |
| `dload_avg` | Container D-state load EMA at trigger time |
| `known_issue` | Matched known-issue description; empty if none matched |
| `task_stacks` | Each task records its scope (`container` or `host`), TID, name and leaf-first kernel stack. Each nonempty line forms one single-frame group. Oversized traces retain their text in `raw_stack`. Older events use a text `stack` field. |

The dload event and flame graph use the same stack capture and share the event's `tracer_task_id`. The group’s `container` field uses the container hostname, then the container name or ID. A container named `host` appears as `host (container)`.

Set `AutoTracing.Dload.EnableProfiling = true` and configure Elasticsearch to publish dload flame graph snapshots. In **HuaTuo AutoTracing Event**, find **CPU → loadavg → details** and select the link in the first column, **Flame graph**, to open **HuaTuo Continuous Profiling**. Only events with published snapshots have links. Grafana uses huatuo-apiserver to generate the link from the event’s `started_timestamp` and `uploaded_timestamp`. Grafana uses the `huatuo-apiserver` data source to open the link and the Pyroscope data source to load the graph.

| Field | Meaning |
| --- | --- |
| `profile_type` | `dload:tasks:count:tasks:count` |
| `profile_status` | `ready`: publication confirmed, `empty`: no usable stacks, `disabled`: snapshot publishing turned off or profiling storage unavailable by configuration, `failed`: publication unconfirmed |
| `profile_error` | Publication stage and troubleshooting detail when the status is `failed` |

Under `total`, the flame graph groups samples by collection scope, for example
`[stack_scope=container,container=redis-cache-0]` and `[stack_scope=host]`.
Within each scope, a group such as `[comm=worker,pid=1234]` shows the sampled
task name from `/proc/<tid>/comm` and the host process ID (TGID). Threads in the
same process can have different names. The event’s `tid` identifies the task
whose stack was read. Its `comm` field may display a longer executable name.

Keep **Scope** set to `container`. In **Labels**, select `stack_scope`, `comm`,
or `pid` individually or together. Leave `stack_scope` at **all** to compare
both collection scopes. Only newly collected profiles have the process labels.
Samples without `pid` can contribute to the total when the PID filter is unset.
Selecting a PID counts only matching samples. The same rule applies to `comm`.
Historical profiles with only `stack_scope` retain their scope branches, and
samples without it retain their original paths.

Flame graph widths count usable stack records. Container collection reads the cgroup task list. Host collection enumerates processes and can miss non-leader threads. It can also include processes from the target container, so the combined total counts records from both groups.

### Host IRQ

The `irqtracing` tracer reads `/proc/stat` to detect spikes or sustained high host CPU usage from hardware and software interrupts. The event records the trigger and the separate profile contains stack samples. Both share a `tracer_task_id`. In **HuaTuo AutoTracing Event**, find **CPU → irqtracing → IRQ autotracing details** to view the selected CPU's usage and open the flame graph after publication.

| `tracer_data` field | Meaning |
| --- | --- |
| `mode` | Trigger type. `spike` indicates a spike and `sustained` indicates sustained high usage. |
| `profile_cpu` | CPU selected for profiling. The spike rule picks the largest usage increase; the sustained rule picks the highest current usage. |
| `profile_should_cpus` | Matched CPUs and their usage. `previous_usage` is the previous sample for a spike or the first sample in the sustained window. `current_usage` is the latest sample. Both are percentages. `delta_usage` is the difference in percentage points |
| `irq_percent` | Hardware and software interrupt usage on the selected CPU at trigger time, as a percentage |
| `irq_sample_interval_secs` | Configured usage sampling interval in seconds |
| `irq_percent_delta`, `irq_percent_delta_threshold` | Observed usage increase and threshold for the spike rule, in percentage points |
| `irq_cpus_threshold` | Minimum number of CPUs that must meet the spike rule simultaneously |
| `irq_percent_threshold`, `irq_sample_threshold` | Usage threshold (percent) and minimum consecutive sample count for sustained high usage |
| `profile_status` | `ready` means publication was confirmed. `failed` means publication was unconfirmed. |

Rule-specific fields appear only when that rule triggers.

### Disk I/O

Tracer: `iotracing`.

Reads `/proc/diskstats` every 5 seconds. A trigger condition must hold for two consecutive intervals. Non-NVMe devices check utilization; NVMe devices require both utilization and either read or write throughput to exceed thresholds. Each device also checks mean read and write wait times independently. Results include process and file I/O rates and I/O scheduling wait stacks.

Automatic I/O diagnostics require at least one writable tracing storage backend. A capture succeeds only after the node receives its snapshot and all configured backends confirm the write. With Elasticsearch, confirmation waits until the snapshot is searchable.

The same trace profiles synchronous ext4 and XFS reads and writes. Failure to load or attach BPF probes prevents the entire trace from starting. Each thread samples independently for each CPU cgroup and I/O direction. It captures the first successful call and, by default, refreshes the stack every 100 successful calls thereafter. A read that returns zero at EOF counts as one call and adds no bytes. Calls between samples reuse that thread's last stack. Flame graphs still group by process, and bytes and mean latency per stack are approximate.

When running `iotracing` directly, `--enable-pprof` (disabled by default) serves profiles at `http://127.0.0.1:6000/debug/pprof/`; if the address is already in use, the command fails to start. These profiles describe only the `iotracing` process's Go runtime, not `huatuo-bamai` or the application processes performing disk I/O. Automatic tracing does not enable this option.

For kernel stacks, `--file-name-line-with-kernel 0` (the default) keeps symbol names. In every mode, `iotracing` text output shows only the process and file I/O tables. Use `--output-format json` to see the collected wait stacks. Events sent over toolstream also include these stacks. Use `--file-name-line-with-kernel 1` for main-kernel source locations or `--file-name-line-with-kernel 2` to include available inline frames. Set `AutoTracing.IOTracing.KernelLineMode` to the same value for automatic collection. Main-kernel source lookup requires an x86-64 kernel and a local `vmlinux` with the same GNU Build ID. On other architectures or when a location is unavailable, the stack retains symbols or raw addresses.

During a standalone run, press Ctrl+C once to finish early and export the results. `SIGTERM` cancels collection. Standalone runs save graphs as `flamegraph_*.svg` in the working directory. The byte and mean latency graphs each group reads and writes by `direction`. Only metrics with positive values produce a graph. Reads that only reach EOF can produce a latency graph without a byte graph. With `--output-format json`, only the original diagnostics go to stdout. Profiling warnings go to stderr. Use `--no-io-profile-svg` to run the original diagnostics without file I/O profiling or SVG export. Use `--io-stack-mode io_count --io-stack-period 200` to sample by operation count, or `--io-stack-mode io_time --io-stack-period 0.001` to set an interval in seconds.

Example with some common fields omitted:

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

| Field | Description |
| --- | --- |
| `reason_snapshot` | Trigger reason, device, and disk metrics at that time; `type` is `ioutil`, `read_bps`, `write_bps`, `read_await`, or `write_await` |
| `reason_snapshot.iostatus` | `*_bps`: bytes/s; `*_iops`: operations/s; `*_await`: milliseconds; `io_util`: percentage; `queue_size`: mean queue depth |
| `process_file_io_stats` | File I/O in the collection window grouped by process, including PID, process name, and container hostname |
| `total_fs_read_bps` / `total_fs_write_bps` | Filesystem read/write rates (bytes/s) |
| `total_disk_read_bps` / `total_disk_write_bps` | Disk read/write rates (bytes/s) |
| `total_files` / `total_file_count` | A subset of file details and the untruncated total file count for the window; `*_bps` in file details uses bytes/s, and `*_us` uses microseconds |
| `io_schedule_timeout_stacks` | I/O scheduling wait events with PID, TID, CPU, process name, and container hostname |
| `schedule_latency_us` | I/O scheduling wait duration (microseconds) |
| `stack` | One group per sampled PC, innermost first. The `name` of the last frame in each group gives the physical function name or address. Frames without source contain only `name`. The field is omitted for empty stacks. |
| `profile_status` | `ready` means the file IO profile was published and can be queried using the same `tracer_task_id`. With no samples, only the original diagnostics are saved. |
| `io_profile_error` | Collection or publication warning. A stack map collision or a full stack or thread sampling map leaves affected IO under an unknown stack. When the aggregation table fills, existing groups keep accumulating. Calls that need a new group count only as dropped operations. |

In Continuous Profiling, select `bytes` for returned bytes, `operations` for call counts, or `duration` for mean latency (ns per call). For matching stacks and labels, the graph divides total duration by total calls. Parent widths sum the stack means. The host view includes containers and other processes. Filter by `direction` (`read` or `write`).

Samples without a container match go to `other`. Container metadata and cgroup identity lookup errors are logged at debug level.

The profile preserves function names resolved during capture. Unresolved stack frames retain their addresses.

The `stack` field changed from an array of strings to an array of frame groups, one per sampled address. Upgrade `iotracing` and `huatuo-bamai` together. Older events retain the original type. Switch all writers to a fresh Elasticsearch index if the old index maps the stack as text.

### Host Anonymous Memory

Tracer: `memburst`.

By default, samples host anonymous memory every 10 seconds and evaluates after filling a 60-sample sliding window. It triggers when current anonymous memory reaches twice the oldest window value and at least 70% of total host memory. The default cooldown is 30 minutes.

Results list the top N processes by descending RSS (default: 10) and attempt runtime snapshots serially for the first `min(N, 3)` processes. Go, HotSpot, and CPython use their respective providers. Unsupported runtimes report `unavailable` and retain process memory counters when available. A failed capture does not mean zero memory usage.

Each process has a two-second capture budget. Each snapshot retains at most 10 memory object entries and 512 KiB of JSON. Timeouts are cooperative and cannot interrupt synchronous system calls, so capture may take longer than two seconds.

The complete `tracer_data` is limited to 2 MiB, with at most 1,000 persisted ranking entries. When limits are exceeded, the lowest-ranked snapshots are removed first, then ranking tails if needed, and `snapshot_reason` is set. Cancellation and fallback records follow the same limits.

Example (some common fields omitted):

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

| Field | Description |
| --- | --- |
| `top_memory_usage` | Processes ranked by descending RSS |
| `top_memory_usage.PID` | Process PID |
| `top_memory_usage.ProcessName` | Process name |
| `top_memory_usage.MemSize` | Process RSS (bytes) |
| `process_snapshots` | Optional process snapshots in rank order; each contains `pid`, `process_name`, `language`, `snapshot`, and optional `process_memory` |
| `snapshot_reason` | Optional explanation of cancellation, a full queue, or whole-event truncation; per-process failures use `snapshot.status_reason` |

`snapshot` fields:

| Field | Description |
| --- | --- |
| `runtime_version` | Optional target runtime version |
| `status` / `status_reason` | Status and optional explanation; status is `complete`, `partial`, `unavailable`, or `failed` |
| `duration_ms` | Capture duration (milliseconds) |
| `output_truncated` | Optional flag indicating truncated snapshot output |
| `entries` | Optional ranked memory object entries |
| `entries.kind` / `entries.name` | Entry type and name; their meaning depends on the runtime |
| `entries.bytes` / `entries.objects` | Entry memory size (bytes) and object count |
| `entries.average_bytes` / `entries.stack` | Optional average object size (bytes) and call stack |

`process_memory` contains language-independent process memory counters. Its `status` and optional `status_reason` describe availability. All counters below are optional; missing values mean unavailable, not zero:

| Field | Meaning (bytes) |
| --- | --- |
| `virtual_bytes` / `rss_bytes` | Virtual memory / RSS |
| `rss_anon_bytes` / `rss_file_bytes` / `rss_shmem_bytes` | Anonymous / file-backed / shared memory in RSS |
| `swap_bytes` / `page_table_bytes` | Swap space / page table memory |
