---
title: Standalone SchedBlame
type: docs
description: "Run SchedBlame independently and record contention diagnostics."
author: HUATUO Team
date: 2026-10-26
weight: 8
---

The command observes a fixed set of kubelet container CPU cgroups on the local host. It starts
from command-line options and reads the local cgroup filesystem. It can run
with kubelet and huatuo-bamai stopped.

## Build and run

Run `make build` and install `sched_blame.o` and `cgroup_css_sync.o` in the
sibling `bpf/` directory. The tracer supports Linux 4.18 through 6.5 with
`CONFIG_FAIR_GROUP_SCHED=y` and `CONFIG_CFS_BANDWIDTH=y`. Run with privileges
to load BPF and inspect the selected hierarchy.

```bash
sudo ./_output/bin/sched-blame --container-id 89abcdef0123 --duration 180 \
    --output-format json --output-path anomalies.jsonl
sudo ./_output/bin/sched-blame --output-format csv --output-path contention.csv
```

Repeat `--container-id` to select several containers. Supply a full ID or a
unique local prefix of 12 to 64 hex characters. Each selection uses the same
startup snapshot of the CPU hierarchy. With no IDs, the command takes the
first 84 usable containers in path order. A single explicit target also gets
SuperMonitor counters when the kernel exposes them.

The scan covers the standard `kubepods` and `kubepods.slice` hierarchies.
A container must be a direct child of a Pod. Its leaf is the full 64-character
lowercase hex ID on cgroupfs, or `docker-<id>.scope` or
`cri-containerd-<id>.scope` on systemd. This selects targets only.
Contention from other groups still contributes to their observations.

The command briefly attaches the CSS probe to identify the selected instances.
On v2 each target requires a local CPU controller and readable `memory.current`.
Restart collection to observe a new container or a replacement at the same path.
The daemon's `sched_blame` autotracer follows container changes and applies
its configured type and QoS filters.

## Output

Text (default) and JSON Lines report anomalies. After 60 valid windows and a
positive historical P99, an event includes the target and competitor CPU CSS
addresses and full cgroup IDs, charge times, contention percentages and the
observed path when available. Local container display fields are optional.
An unavailable internal percentage is displayed as `N/A`.

Use `--output-format stream --output-path SOCKET` to send raw anomalies to
huatuo-bamai. The receiver matches the boot ID and each full CPU CSS identity
against its current container cache, adds verified container metadata and
stores the observation. An expired or unknown identity remains visible in the
stored document. Stream supports `--output-sync-mode sync|async` and the
standard tracing session options.

CSV records each active group every evaluation, including normal windows.
`breached` records threshold crossings and `emitted` records successful event
enqueue. In standalone CSV mode, use `breached` to find anomalies; `emitted`
stays false because CSV is the sole output. Empty metadata and unavailable counters have empty fields. Empty
files receive a header. Appending requires a matching header. Use a new file
for a different CSV schema.

```bash
sudo ./_output/bin/sched-blame --container-id 89abcdef0123 \
    --output-format csv --output-path ratios.csv --log-level debug
python3 integration/testdata/sched_contention.py chart ratios.csv --html ratios.html
```

Each invocation writes one result format. Logs go to stderr by default. Anomaly output
and window data follow the [shared output path rules](/docs/reference/profiler-cli_en.md#observation-output-paths).

## Capture options

| Option | Default | Meaning |
| --- | --- | --- |
| `--duration` | 0 | Seconds to capture. Zero runs until a termination signal. |
| `--slice-drop-percent` | 0 | Percentage of slices to discard, from 0 to 99. |
| `--external-contention-p99-factor` | 1 | Multiplier on historical P99. |
| `--slice-batch-max-size` | 128 | Maximum slices per BPF batch, from 1 to 128. |
| `--perf-per-cpu-buffer-bytes` | 524288 | Per-CPU perf ring size. |
| `--perf-wakeup-watermark-bytes` | 8192 | Wakeup watermark. |
| `--perf-queue-max-records` | 8192 | User-space queue capacity. |
| `--perf-queue-drain-interval-ms` | 100 | Interval between scheduled drains of the userspace perf queue, from 1 to 1000 ms. |
| `--log-level` | info | trace, debug, info, warn or error. |
| `--log-file` | stderr | Diagnostic log file or stderr. |
| `--log-size` | 100 | File rotation threshold in MiB. Zero disables rotation. |
| `--bpf-path-dir` | sibling bpf directory | Directory containing both objects. |
| `--bpf-path` | scheduler object in the default directory | Override the scheduler object only. |

## CPU Profiling

Add `--pprof-addr 127.0.0.1:6060` to the command. Capture a text profile with:

```bash
curl -o sched-blame.cpu.pprof \
    'http://127.0.0.1:6060/debug/pprof/profile?seconds=120'
go tool pprof -top ./_output/bin/sched-blame sched-blame.cpu.pprof
```

For an interactive browser view:

```bash
go tool pprof -http=127.0.0.1:8080 \
    ./_output/bin/sched-blame sched-blame.cpu.pprof
```
