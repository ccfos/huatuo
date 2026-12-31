---
title: IRQ Tracing
type: docs
description: ""
author: HUATUO Team
date: 2026-09-24
weight: 6
---

`irqtracing` collects softirq call stacks on all CPUs or a selected CPU and generates flame graphs. `source` identifies what triggered the softirq; `victim` identifies the task directly preempted by it. When ksoftirqd handles the softirq, it is the executor and is not recorded as a victim.

The tool can produce local output independently or be invoked by `huatuo-bamai` through `AutoTracing.IRQTracing`. Local output requires no storage backend or configuration file.

## Build

The standard project build discovers `cmd/irqtracing` and compiles `bpf/irqtracing.c` automatically:

```bash
make build
```

The binary is written to `_output/bin/irqtracing` and the BPF object to `_output/bpf/irqtracing.o`. Pass the BPF object as a regular file using `--bpf-path`.

## Run

```bash
sudo ./_output/bin/irqtracing \
  --bpf-path ./_output/bpf/irqtracing.o \
  --duration 5 \
  --output-format collapsed --output-path irqtracing.folded
```

The optional `--cpu-list` traces all CPUs when omitted or empty. Currently only one CPU is supported, for example `--cpu-list 1`; lists or ranges resolving to multiple CPUs return an unsupported error. The tool attaches only to the `irq/softirq_raise` and `irq/softirq_entry` tracepoints. All-CPU mode aggregates sources and directly preempted victims across CPUs; a single CPU ID retains only that CPU's data. Both modes collect for `--duration` seconds (default: 3).

The optional `--max-events-per-second-per-cpu N` limits the total source and victim stack samples collected per tracked CPU per second. Omitting it or setting it to `0` disables the limit. When enabled, `N` must be between 2 and 8589934590. The per-CPU budget is split as evenly as possible between `softirq_raise` and `softirq_entry`; for odd budgets, raise gets the extra sample. In all-CPU mode, the system-wide budget grows with the number of tracked CPUs.

For the main kernel, `--file-name-line-with-kernel` accepts three values. `0` (default) resolves symbols only, `1` adds files and lines, and `2` also expands available inline frames. Main-kernel line lookup requires a local `vmlinux` matching the running kernel’s GNU Build ID. Kernel modules use symbols only.

In all modes, user-space C and C++ stacks include available source lines and DWARF inline frames. Go uses `pclntab` and returns at most one source location per address. In an ELF containing both Go and native code, only addresses outside the Go function table’s range use DWARF. DWARF lookup supports only x86-64 ELF files. For other architectures, the tool retains symbols or addresses when Go source information is unavailable. For unnamed user frames, `ELF` marks a virtual address in the file and `PC` marks a runtime address.

Each task can open up to 16 source line readers at once and cache results for up to 32,768 addresses and an estimated 16 MiB. Mode `0` assigns the full cache budget to user space. Modes `1` and `2` reserve 8,192 entries and 4 MiB of that budget for the main kernel. Lookups continue when a cache fills.

The tool caches process mappings by PID. If a stack contains an address outside all cached mappings, the tool can reread `/proc/<pid>/maps` once for that stack. It adds nonoverlapping code mappings only if the process start time and executable still match and the cache has space. If the reread detects a different start time or executable, the entire user stack shows raw addresses for that lookup. Existing mappings remain unchanged during collection. PID reuse, a new executable, or a remapped address can cause missing or stale user-space symbols and lines. Start a new collection to read the current mappings.

## Output

Supported formats are `collapsed` (default), `flamegraph`, `svg`, `tui`, `json`, and `stream`. Local output defaults to stdout. Stream requires a Unix socket and uses synchronous storage acknowledgement. Local results go to the specified file, directory, or `stdout`. With `stdout`, terminals, redirection, or log systems may retain collected data. A nonexistent path is treated as a new file unless it ends with `/`, which creates a directory. `collapsed` emits folded stacks for flame graph tools:

See the [shared output path rules](/docs/reference/profiler-cli_en.md#observation-output-paths) for standard stream aliases and filenames such as `./stderr`.

```text
source;source[raiser,NET_RX];raise_softirq_[k] 12
victim;victim[worker(123),NET_RX];work 4
```

Use `--output-format tui` in an interactive terminal to explore all collected call stacks after collection. The viewer combines weights for identical stacks by default. Press `g` to group by `irq_context`, `irq_type`, or `irq_vector`. Live and replay views display known sample-loss counts by reason. Omit `--output-path` for terminal-only viewing, or specify a local file or directory to save a gob report and print its path before the viewer opens. Replay the saved file with `irqtracing --tui-open FILE` or `profiler --tui-open FILE` in an interactive terminal. If the capture has no displayable samples, the command prints a notice and exits successfully without opening the viewer or modifying any existing report.

Use `--output-format flamegraph` or `--output-format svg` to produce an SVG flame graph directly:

```bash
sudo ./_output/bin/irqtracing \
  --bpf-path ./_output/bpf/irqtracing.o \
  --duration 5 \
  --output-format flamegraph --output-path irqtracing.svg
```

The shared collection framework logs a warning when a window contains dropped samples, including the task ID and counts by reason. IRQ logs default to info on stderr. Use `--log-file` to append diagnostics to a file and `--log-size` to set its rotation threshold in MiB. A log file open error stops capture before collection begins.

### Remote Storage

To upload a standard profile and dropped-sample counts, use `stream` with a toolstream Unix socket and a unique task ID:

```bash
sudo ./_output/bin/irqtracing \
  --bpf-path ./_output/bpf/irqtracing.o \
  --duration 5 \
  --output-format stream --output-path /var/run/huatuo-toolstream.sock \
  --tracer-task-id d5v5b8m4r3c2f1a0k010
```

### JSON

Use `--output-format json --output-path irqtracing.json` to save the windows locally. The example shows selected fields from one window. All windows in a capture share the same execution start time in `started_unix_nano`. Each IRQ window has its own start time in `profile.time_nanos`. Both are Unix timestamps in nanoseconds.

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

`profile` uses pprof format with these sample labels:

| Label | Meaning |
| --- | --- |
| `irq_type` | Currently `softirq`; `hardirq` is reserved for future hardware interrupt collection |
| `irq_vector` | Currently the softirq vector number, as a decimal string without leading zeros |
| `irq_context` | `source` is the context at raise; `victim` is the directly preempted task's context |
| `cpu` | Host logical CPU ID at sampling |
| `pid`, `comm` | Process ID (TGID) and current task name at sampling; source does not establish business ownership |

Display formats map `irq_vector` to names such as NET_RX only for `irq_type=softirq`;
storage and queries retain the numeric string. Kernel frames use the `_[k]` suffix.

`dropped_samples.collection` combines losses from rate limiting and counts-map
write failures without distinguishing their causes. Nonzero values indicate
incomplete results; unreadable counters fail collection. Zero values may be omitted.
`aggregation_queue` is retained only for historical data compatibility.

## Profile the tool's Go runtime

`--enable-pprof` defaults to false. Enable it to listen on `127.0.0.1:6000`; an occupied port fails startup. These profiles describe the irqtracing process itself, not IRQ/softIRQ stacks or huatuo-bamai. Keep the tool running throughout collection.

## Invocation by huatuo-bamai

When its rules detect a spike or sustained high irq/softirq utilization on a CPU, the daemon's `AutoTracing.IRQTracing` tracer invokes the `irqtracing` binary beside the daemon executable. `CoreBinDir` is derived from the daemon's path; in a source build, the tool is `_output/bin/irqtracing`.

It passes `--bpf-path <CoreBpfDir>/irqtracing.o`, `--cpu-list <cpu>`, `--duration <RunTracingToolTimeout>`, and `--max-events-per-second-per-cpu <MaxEventsPerSecond>`. `MaxEventsPerSecond` defaults to 1000, giving raise and entry a default limit of 500/s each.

Configure Elasticsearch to save IRQ profiles. With only local-file tracing
storage configured, you can still inspect the Autotracing event, including the
matched rule, selected CPU, utilization, and publication status.

### Results and Compatibility

An automatic capture writes an event with `tracer_name=irqtracing` and
`tracer_type=autotracing`. Its separate profile uses `tracer_type=profiling` and
shares the event's `tracer_task_id`. Query profiles through the profiling API using
`irqtracing:irq:count:irq:count`. See [Host IRQ event fields](../reference/autotracing_en.md#host-irq).
For the node and CLI upgrade procedure, see [Upgrading remote profiling](continuous-profiling_en.md#upgrading-remote-profiling).

### Grafana

The **CPU → irqtracing** section in **HuaTuo AutoTracing Event** shows the count,
trend, and details of automatic IRQ events for the selected region, node, and
time range. Counts include events whose profile publication failed. Find
profiles from manual API or CLI captures through the profiling API.

In **IRQ autotracing details**, click **Open flame graph** in the **Flame graph**
column once `profile_status` is `ready`. The link opens the host profile using
the event's `started_timestamp` and `uploaded_timestamp`. Flame graph weights
count stack samples. A nonzero `dropped_samples` value in the profile indicates
collection losses.

The flame graph groups stacks under `[irq_context=source]` and
`[irq_context=victim]`. These groups show the total sample counts for the triggering
context and the directly preempted task in the current query.
Detail groups show names such as `[irq_context=source,comm=raiser,pid=11,irq_vector=NET_RX]`
or `[irq_context=victim,comm=worker,pid=22,irq_vector=NET_RX]`.
Each detail group uses `comm`, `pid`, and `irq_vector`. Known softirq vectors
use names, and unknown vectors display their numbers. Samples missing any of
these three labels are grouped directly under their category root. The graph
preserves original stack frames, including frames whose names match a category
or detail group.

Grafana's **Labels** bar shows controls for available `irq_context`, `comm`,
`pid`, and `irq_vector` labels, each initially set to **all**. To filter for
`NET_RX`, choose the `irq_vector` value `3`.

### Completion

A task succeeds only after the profile is queryable, publication succeeds, and the tool receives the daemon's acknowledgment. Ending data transmission alone, collection failure, or disconnection does not publish a task completion marker. If the acknowledgment is lost, results may already be published; query by task ID to confirm. See [Profiling Window Commit](/docs/development/storage_en.md#profiling-window-commit) for implementation details.

## Collect through the API

Use the [Profiling API](../reference/profiling-api_en.md#create-a-task) to collect softirq stacks on all CPUs and query tasks and results.
