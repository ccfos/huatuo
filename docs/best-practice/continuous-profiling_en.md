---
title: Profiling Guide
type: docs
description:
author: HUATUO Team
date: 2026-07-18
weight: 7
---

## Overview

This guide covers creating profiling tasks, collecting data with `profiler`, and querying and interpreting results. See [Continuous Profiling](/docs/key-feature/continuous-profiling_en.md) for capabilities and use cases.

| Goal | Section |
| --- | --- |
| Run a remote CPU profile | [Quick Start](#quick-start) |
| Collect directly on the target node | [CLI Collection](#cli-collection) |
| Choose output formats and analyze data | [Results](#results) |
| Manage tasks programmatically | [Profiling API](/docs/reference/profiling-api_en.md) |
| Look up defaults and limits | [CLI Parameters](/docs/reference/profiler-cli_en.md) |

## Quick Start

Use Docker Compose to collect a host CPU profile and view its flame graph in Grafana.

### 1. Start Services

Follow [Docker Deployment](/docs/deployment/docker_en.md) to prepare a Linux node, Docker Compose, and `build/docker/.env`. The example requires `curl` and `jq`; the target node should have CPU activity to analyze.

Write the settings below to `huatuo-bamai.conf` and `huatuo-apiserver.conf` in the repository root, which Compose mounts. huatuo-bamai writes profiles and huatuo-apiserver queries them; both must connect to the same ES index. Match the ES password to `ELASTIC_PASSWORD` in `.env`. Use the same node token in both files; the API token authenticates subsequent requests.
In Grafana's `pyroscope.yaml`, configure the Pyroscope and Infinity data sources with the same API token.

In `huatuo-bamai.conf`:

```toml
[HTTPServer.Auth]
    BearerToken = "REPLACE_WITH_NODE_TOKEN"

[Storage]
    [Storage.Elasticsearch]
        Address = "http://127.0.0.1:9200"
        Index = "huatuo_bamai"
        Username = "elastic"
        Password = "huatuo-bamai"
```

In `huatuo-apiserver.conf`:

```toml
[Agent.Auth]
    BearerToken = "REPLACE_WITH_NODE_TOKEN"

[Elasticsearch]
    Address = "http://127.0.0.1:9200"
    Username = "elastic"
    Password = "huatuo-bamai"
    Index = "huatuo_bamai"

[Auth]
    [[Auth.Users]]
        ID = "administrator"
        BearerToken = "REPLACE_WITH_RANDOM_HEX"
        Admin = true
```

Run from the repository root:

```bash
docker compose --project-directory ./build/docker up
```

This runs in the foreground. Use another terminal for the remaining steps.

The running components are:

| Service | Role | Default Port |
| --- | --- | --- |
| `huatuo-bamai` | Collection agent; runs profiler sampling | `19704` |
| `huatuo-apiserver` | API entry point; creates and dispatches tasks and queries flame graphs | `12740` |
| `elasticsearch` | Stores profile data in index `huatuo_bamai` | `9200` |
| `grafana` | Displays flame graph dashboards | `3000` |

### 2. Check Services

Confirm the node and API services are accessible:

```bash
curl -fsS http://localhost:19704/version | jq .data.name
curl -fsS http://localhost:12740/version | jq .data.name
curl -fsS -u elastic:huatuo-bamai http://localhost:9200/ | jq .cluster_name
```

The first two checks should return `huatuo-bamai` and `huatuo-apiserver`, respectively; the third should return the ES cluster name. These checks establish accessibility only. Step 4 verifies collected results.

Set environment variables for subsequent requests:

```bash
API_BASE="http://127.0.0.1:12740"
API_TOKEN="REPLACE_WITH_RANDOM_HEX"
```

### 3. Create a Task

This example uses language `c` (native collection, covering C/C++/Go) to sample the whole host for 30 seconds:

```bash
# Use the node hostname reported by huatuo-bamai
TARGET_HOST="REPLACE_WITH_NODE_HOSTNAME"

JOB_ID=$(curl -fsS -X POST \
  -H "Authorization: Bearer ${API_TOKEN}" \
  -H "Content-Type: application/json" \
  -d "{
    \"type\": \"cpu\",
    \"language\": \"c\",
    \"mode\": \"oncpu\",
    \"scope\": \"host\",
    \"duration_seconds\": 30,
    \"hostname\": \"${TARGET_HOST}\"
  }" \
  "${API_BASE}/v1/profiling" | jq -er .data.request_id)

echo "Job ID: $JOB_ID"
```

### 4. Verify Results

Query status using the returned `JOB_ID`. Collection duration excludes queueing and result submission; use the task status to determine completion:

```bash
curl -fsS -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}" | jq '.data | {status, terminal, result_url}'
```

Normal completion reports `status=terminal` and `terminal.outcome=completed`. If still `pending` or `running`, check again later. On failure, use `terminal.reason` and `terminal.message` to investigate the node and collection tool.

After the task ends, read one page of its raw results:

```bash
curl -fsS -H "Authorization: Bearer ${API_TOKEN}" \
  "${API_BASE}/v1/profiling/${JOB_ID}/raw?limit=1&offset=0" | jq .data
```

A successful response means the result is published. `items` may be empty, for example if collection produced no valid samples. Do not infer task success from the entire index's document count. See [API Result Queries](/docs/reference/profiling-api_en.md#get-results) for error codes and pagination.

### 5. View the Flame Graph

This example profiles the local host. Open **Continuous Profiling**, shared by host and container scopes:

- URL: [http://localhost:3000/d/continuous-profiling](http://localhost:3000/d/continuous-profiling). Replace `localhost:3000` for your environment.
- Username/password: `admin / admin`. Change the password when prompted on first login.

Steps:

1. Select a time range in the upper-right corner covering the collection period.
2. Select Region, the node `hostname`, scope `host`, and this Task ID, then choose `process_cpu:cpu:nanoseconds:cpu:nanoseconds` as `type`.
3. Inspect aggregated stacks for the task and time range; use Focus block to focus on a frame.
4. Choose Both to show the flame graph and function statistics together.

![Host CPU flame graph and function statistics](/docs/img/continuous-profiling-grafana-host.png)

#### Label filters

The Labels bar below the target variables filters `comm`, `pid`, `cpu`, or extension labels by exact
value. `pid` is the host TGID. Native on-CPU `cpu` identifies the sampling CPU;
native off-CPU `cpu` identifies the original switch-out CPU. Off-CPU also supports
filtering by `offcpu_reason`; see the [sample label reference](/docs/reference/profiling-api_en.md#unified-flame-graph-queries).

- Profile types with default grouping labels show controls for those labels. Open a control
  and choose a value from its dropdown. Select **all** to clear the conditions for that label.
- Click `+` to add other labels. Click an added condition to edit it or its `×` to remove it.
  Conditions use AND.
- Changing the target, task, or profile type clears conditions. Changing the global time range
  preserves them. Open a control to check whether its selected value still matches.
- Suggestions use the current task, type, time range, and other conditions, excluding the condition
  being edited.

Label filters affect only the flame graph; the window timeline is unchanged.
With **Container ID** set to **all**, the task still identifies one target. Physical usage always requires
one task and selects only the latest snapshot.

After the local trial, run `docker compose --project-directory ./build/docker down` from the repository root to stop and remove these Compose services.

## CLI Collection

`profiler` can collect and produce local results without an API server, Elasticsearch, or Grafana. Replace the example PIDs, container IDs, and tool paths with real targets before running.

### Prerequisites

Build the complete artifacts from the repository root:

```bash
make build
```

The binary is `_output/bin/profiler`. Native collection requires Linux eBPF, perf events, and the project's built BPF objects. It usually requires root privileges and a `kernel.perf_event_paranoid` setting that allows sampling. Java requires async-profiler; `--tool-path` points to a shared tool root containing `bin/asprof` and `lib/libasyncProfiler.so`. Python CPU uses `py-spy` under the same root. Python memory uses the prebuilt Memray runtime downloaded to `_output/tools/memray` during the build. It requires `gdb` in `PATH` and ptrace permission, normally root or `CAP_SYS_PTRACE`; seccomp and Yama `ptrace_scope` must allow attachment.

View full help for the current version:

```bash
_output/bin/profiler --help
```

Basic command structure:

```bash
sudo _output/bin/profiler \
  --type <cpu|memory> \
  --language <c|c++|go|java|python> \
  --pid <pid> \
  --duration 30 \
  --aggr-interval 10 \
  --output-format flamegraph \
  --output-path ./profiles/
```

`--type` and `--language` are required. Java, Python, and native memory collection require exactly one of `--pid` or `--container-id`. Native CPU collection can sample the host without a target.

Run container-targeted profiling on the node that hosts the container. Native
profiling resolves the container CSS reference from the local kernel; it does not
need the Node API. The reference contains a CSS address and cgroup ID, both of
which the BPF filter checks against the current cgroup before sampling.
The Node API exposes complete references through `cgroup_css_refs` for local
consumers; its kernel addresses are not meaningful on another node.

### C, C++, and Go

C, C++, and Go use the native eBPF collector; change only `--language`. On-CPU mode converts samples to CPU time using the sampling frequency and includes resolvable user and kernel stacks.

```bash
sudo _output/bin/profiler \
  --type cpu \
  --language go \
  --pid 12345 \
  --duration 30 \
  --aggr-interval 10 \
  --freq 99 \
  --output-format flamegraph \
  --output-path ./profiles/go-cpu/
```

Add `--thread-group` to include worker threads in the same process, or `--cpu-list 2,4-7` to restrict CPUs. Native CPU collection also supports container and host scopes:

Native on-CPU collection prefers hardware CPU cycle events and falls back to software CPU clock when the hardware PMU is unavailable. `--freq` means samples per second with either source. Use `--require-hardware-pmu` if software-clock fallback would hide CPU time spent with IRQs disabled.

```bash
# Collect a specific container
sudo _output/bin/profiler \
  --type cpu --language c --container-id <container-id> \
  --duration 30 --aggr-interval 10 \
  --output-format collapsed --output-path ./profiles/container/

# Collect the host without specifying a PID or container
sudo _output/bin/profiler \
  --type cpu --language c \
  --duration 30 --aggr-interval 10 \
  --output-format flamegraph --output-path ./profiles/host/
```

Use off-CPU mode to attribute time away from the CPU to the call path that caused the switch-out:

```bash
sudo _output/bin/profiler \
  --type cpu --language go --pid 12345 --thread-group \
  --cpu-mode offcpu --offcpu-phase all \
  --cpu-list 2,4-7 \
  --offcpu-min-duration-us 1000 \
  --duration 30 --aggr-interval 10 \
  --output-format flamegraph --output-path ./profiles/go-offcpu/
```

Off-CPU collection is event-driven and does not use `--freq`. With `--cpu-list`, only intervals starting with a switch-out on a target CPU are recorded; later wakeups or switch-ins on other CPUs do not change attribution. Flame graphs use nanosecond values directly and add roots such as `off-CPU blocked`, `scheduling delay (preempted)`, and `scheduling delay (yielded)`. Phase `all` accumulates both blocked and runqueue time while displaying them under separate roots.

Native memory collection supports:

| `--memory-mode` | Measurement | Use Case |
| --- | --- | --- |
| `virtual_alloc` | Virtual address space allocations and their stacks | Excessive virtual allocation such as `mmap`, or address-space growth |
| `physical_alloc` | Physical memory allocated during the collection window | Page-fault allocation hotspots and allocation-rate analysis |
| `physical_usage` | Live bytes of physical pages tracked in this collection | Locate sampled live pages by allocation stack; not full RSS |

Cross-period stack matching, page-free detection, and shutdown data collection for `physical_usage` still require validation. Results must not be treated as exact physical residency. Read the [Live Physical Memory](#live-physical-memory) limitations before using this mode.

```bash
sudo _output/bin/profiler \
  --type memory \
  --language c++ \
  --memory-mode physical_usage \
  --pid 12345 \
  --thread-group \
  --physical-memory-probability 100 \
  --duration 30 \
  --aggr-interval 10 \
  --output-format flamegraph \
  --output-path ./profiles/native-memory/
```

`--physical-memory-probability` applies only to `physical_alloc` and `physical_usage`. Lower values reduce processing of frequent memory events. `physical_alloc` estimates allocation volume from the sampling probability. `physical_usage` counts only tracked pages, without inverse-probability scaling or pages allocated before collection.

Verify the output: [Local Results](#verify-local-results).

### Java

Java CPU collection requires async-profiler and supports one PID, a container, or multiple PIDs:

```bash
_output/bin/profiler \
  --type cpu \
  --language java \
  --pid 12345,12346 \
  --tool-path /opt/huatuo/tools \
  --max-concurrent-procs 2 \
  --duration 30 \
  --aggr-interval 10 \
  --freq 99 \
  --output-format flamegraph \
  --output-path ./profiles/java-cpu/
```

Java class names use dots, such as `java.lang.Thread.run`. Allocation object types do not retain color markers for inside/outside TLAB. Objects of the same type in the same stack are combined by bytes. Actual kernel frames retain the `_[k]` suffix.

Java memory collection supports:

| `--memory-mode` | Measurement | Use Case |
| --- | --- | --- |
| `object_alloc` | Object allocations and allocation stacks during the window | High allocation rates, short-lived objects, and sources of GC pressure |
| `object_usage` | Live objects and their allocation stacks | Long-lived objects, heap usage, and suspected memory leaks |

```bash
_output/bin/profiler \
  --type memory \
  --language java \
  --memory-mode object_usage \
  --pid 12345 \
  --tool-path /opt/huatuo/tools \
  --duration 30 \
  --aggr-interval 10 \
  --output-format flamegraph \
  --output-path ./profiles/java-memory/
```

For a container target, replace `--pid` with `--container-id <container-id>`. If it contains multiple candidate processes, select the executable path with `--binary-match-path`.

Verify the output: [Local Results](#verify-local-results).

### Python

For Python CPU, `--aggr-interval` must equal `--duration`, producing one aggregation window per collection. `--tool-path` points to the shared tool root containing `py-spy`.

```bash
_output/bin/profiler \
  --type cpu \
  --language python \
  --pid 12345,12346 \
  --tool-path /opt/huatuo/tools \
  --max-concurrent-procs 2 \
  --duration 30 \
  --aggr-interval 30 \
  --freq 99 \
  --output-format flamegraph \
  --output-path ./profiles/python-cpu/
```

Python memory collection through either the CLI or API injects code into the
running target using GDB. Attachment can pause, crash, or deadlock the target;
[Memray recommends development-machine use](https://bloomberg.github.io/memray/attach.html#caveats).
Try a development or staging replica first. Production use requires the service
owner's approval, a target that can be taken out of traffic, and a recovery plan.
A successful capture does not guarantee that the target was unaffected.

If attachment fails or the target becomes unresponsive, do not repeatedly retry.
Check the target's liveness and service health, preserve profiler and application
logs and any available core dump, then follow the service's failover or restart
procedure if needed. A failed or canceled capture does not confirm recovery.

Profiler checks runtime visibility through `/proc/<pid>/root`. If the bundle
files are not the same files visible to the target, it stages the runtime under
the target's `/tmp/memray`. This also covers chroot targets that share the
profiler's mount namespace. The profiler must be able to create and write that
directory, and the target must be able to read and load the staged runtime.
The profiler also stages files when the bundle is visible but its permissions
do not establish access for the target UID.
Even when the bundle needs no staging, the profiler creates a session file in
the target's `/tmp` before injection and removes it to stop tracking. The target
only checks whether the file exists; it does not need permission to remove it.
A read-only container root therefore needs a writable `/tmp` mount, such as
a tmpfs.

Profiler must identify the target's Python major/minor version from a mapped
`libpython` filename or a versioned executable name such as `python3.12`.
If neither identifies the version, attachment fails before staging or GDB
injection. A single-runtime bundle or an `abi3` injector does not override
this check: the complete Memray runtime must match the target's Python version.

If the target has already imported Memray, its package and native extension
must come from the selected runtime. The profiler rejects a mismatch without
replacing the application's modules.

For Python memory profiles, `python_entry` contains only a recognized script
basename or a module name from `-m`. Inline `-c` code, stdin, unrecognized options
and their values use the fixed label `python`; script arguments and parent
directories are not included. Unusual entry names also use that fallback.

Staged runtimes are cached by Python version and content hash. Repeated captures
reuse the same files. The profiler makes newly staged runtime files readable
by other UIDs in the target filesystem, but does not change permissions on
existing cache directories or reuse a runtime that lacks the required access.
Concurrent captures sharing a cold cache wait for the first copy and then
reuse it, subject to the collection deadline and a short lock timeout.
Profiler limits new copies to 1 GiB of file contents across
the target's `/tmp/memray` cache, including temporary copies; filesystem metadata
and bytecode generated by Python can use additional space. At the limit, cached
runtimes remain usable but staging another runtime fails with a cleanup error.
There is no automatic eviction: imported modules may still need these files
after a capture ends. Stop all Python processes using this cache before removing
unused runtime directories, or recreate the container. Do not delete the cache
merely because no profiling session is active.

For Python memory, exercise the workload after tracking starts:

```bash
sudo _output/bin/profiler \
  --type memory --language python \
  --pid 12345 \
  --duration 60 --aggr-interval 10 \
  --python-memory-stack hybrid \
  --python-memory-merge-threads \
  --output-format flamegraph \
  --output-path ./profiles/python-memory/
```

The supported runtime matrix is CPython 3.7–3.14 on Linux glibc, x86-64 and
AArch64. Keep the profiler and its matching runtime together when copying
artifacts to another node. `--tool-path /path/to/memray` overrides the bundle
root. Bundle preparation and offline downloads are documented in
[Building from Source](/docs/compiling_en.md#memray-runtime-bundle).

Python memory supports only retained `object_usage`, the default when
`--memory-mode` is omitted. Allocations add bytes; frees subtract them from
the original allocation stack. The final result includes allocations made
after attachment that remain live when collection ends. It excludes earlier
allocations, does not measure RSS, and does not count only GC-reachable
Python objects. Small-object allocator pools can remain live after individual
objects are freed. `--python-memory-stack python` hides native interpreter
frames; `native` shows native frames only. Allocations without an available
native stack appear under `[unknown native stack]`, not Python frames.

Python frames in both `python` and `hybrid` views use function names only,
without filenames, line numbers, or instruction offsets. When rendered call
chains match, same-named functions in different files and allocations at
different lines within one function can be combined. These views do not
distinguish precise source-level allocation sites.

`--aggr-interval` controls internal delta delivery for memory collection;
all output formats receive one final retained result. All targets share the
host duration deadline. If the number of selected targets exceeds a positive
`--max-concurrent-procs` limit, the request fails before attachment rather than
queueing targets that might never be sampled. Raise the limit, use `0` for
unlimited concurrency, or profile smaller groups separately. Only one Memray
capture may own a PID at a time; a duplicate request fails without interrupting
the active capture.

Remote `inuse_space` output stores a final snapshot at collection completion,
including an empty profile for zero retained bytes. Its duration is zero.
A missing Memray trailer fails the capture instead of publishing a completed
result. A capture with no samples may still produce no local display file.

For Python retained-memory flame graphs, select one Task ID. A hostname or container
alone is insufficient: separate captures are not additive memory snapshots. Queries
use the latest result within the selected task and time range, including zero bytes.
This does not change local SVG/JSON output or cumulative-profile queries.

### Verify Local Results

Before collecting, confirm that the target process is running and exercise the requests or operations you want to analyze during collection. Use a separate output directory for this run to avoid mistaking older files for new results.

1. Confirm that the command finishes successfully, and check for collection errors, output errors, or sample-loss warnings.
2. After a successful Go CPU run with valid samples, check for `profiles/go-cpu/flamegraph_<Unix timestamp>.svg`. Use the corresponding output directory for other examples.
3. Open the new SVG in a browser, search for expected application functions, and inspect their stacks and values. CPU and wait times use nanoseconds; memory uses bytes. See [Flame Graphs](#flame-graphs) for interpretation.

If no file appears, results are empty, or target stacks are missing, check the PID, container, thread, and CPU filters. Confirm that target activity occurred during collection, then check permissions, tool dependencies, and error logs.

A run with no samples may produce no display file; an existing file alone does not prove success or complete data. See [Live Physical Memory](#live-physical-memory) for empty results when memory allocation and release values cancel out.

## Results

### Output Formats

| Format | Output | When to Use |
| --- | --- | --- |
| `collapsed` | `perf_<Unix timestamp>.folded`; semicolon-separated frames followed by a numeric value | Scripted searches, comparisons, or rendering with other flame graph tools |
| `flamegraph` | `flamegraph_<Unix timestamp>.svg`; SVG with interactive scripts | Recommended for visual analysis; search, zoom, and inspect frame values in a browser |
| `svg` | Same interactive SVG as `flamegraph` | For callers explicitly requesting SVG; currently equivalent to `flamegraph` |
| `tui` | Interactive terminal flame graph with an optional gob report | [Inspect profiles in a terminal and replay saved reports](../reference/profiler-cli_en.md#terminal-flame-graph-and-replay) |
| `json` | One JSON line per collection window; streaming collection may emit multiple lines | Preserve windows, sample labels, and signed values |
| `speedscope` | Speedscope profile JSON | Inspect the profile interactively at speedscope.app or in any Speedscope viewer |
| `chrometrace` | Chrome tracing JSON | Load the collection into `chrome://tracing` or Perfetto; the timeline is synthesised from the sample unit, so it does not preserve the real event order or concurrency |
| `remote-store` | Uploads pprof-compatible data through a Unix socket without a local flame graph | HUATUO storage integration; not for offline viewing |

`chrometrace` only accepts time-based profiles (CPU and off-CPU); `--type=memory` is rejected. `speedscope` has no such restriction.

### Flame Graphs

A flame graph shows call direction from bottom to top. Rectangle width represents the accumulated value for a stack in the selected measurement. On-CPU widths represent estimated CPU time; off-CPU widths represent blocked or scheduling-wait time. Memory widths represent bytes for the selected memory mode. Horizontal position is not chronological.

Collapsed-stack example:

```text
main;handleRequest;parsePayload 428
main;handleRequest;writeResponse 172
```

`remote-store` requires the HUATUO toolstream Unix socket and a nonempty `--task-id`.

### Collection Windows

`--duration` sets total collection time; `--aggr-interval` sets the aggregation period. Native CPU, memory, and Java collectors process data periodically; Python outputs once at the end. Window times describe receipt and aggregation intervals, not exact per-sample execution times.

Stacks are aggregated by user stack, kernel stack, and the complete label set. CPU and wait times use nanoseconds; memory uses bytes. `comm` is only the process command name. Java and Python entry points are stored in `java_entry` and `python_entry` labels.

`collapsed`, `flamegraph`, `svg`, and `speedscope` produce final aggregates after successful collection and clamp negative cumulative sample values to zero with a warning. `chrometrace` places every window's stacks on one estimated timeline in arrival order and fails the collection on a negative sample weight instead of clamping it. `json` preserves each window and signed values. Stored labels do not imply that query APIs support arbitrary label indexing or filtering.

### Live Physical Memory

`physical_usage` measures live bytes of physical pages tracked during this collection. It excludes pages allocated earlier and applies no inverse-probability scaling, so it is not the process's full RSS.

The remote type is `memory:physical_usage:bytes:space:bytes`. Each output period stores the current snapshot with zero duration. Queries must specify one Task ID and select only the latest snapshot in the time range. Do not sum snapshots or fall back to an older nonzero result. Grafana scopes the task through a Task ID field.

Local SVG and collapsed stacks show the final accumulated result; JSON retains signed deltas per period. Fully canceled samples still produce a valid empty result. If no samples were ever received, no local display file is created.

Normal shutdown reads the remaining buffered data, but tail completeness in the real sampling path still requires validation. Cross-period stack matching and detection of actual and partial physical-page frees still require validation and improvement. Current results must not be treated as exact physical residency. Memory usage for high-cardinality collection also grows with the number of distinct samples.

### Task Completion

After the collection duration or SIGINT (Ctrl+C), the CLI stops collection, reads and delivers final samples, drains the queue, and submits the result. Final processing shares a 30-second budget. Exceeding it, receiving other cancellation signals, or encountering collection or output errors prevents result submission. Resource cleanup still runs; external tool cleanup has its own timeout.

API stop requests abort tasks without publishing a result completion marker. See [Stop a Task](/docs/reference/profiling-api_en.md#stop-a-task) for result rules. Output is not transactional: windows or local data written before failure may remain.

Remote results receive a completion marker only after `remote-store` commits them. Raw task-result queries depend on this marker. General flame graph queries do not guarantee exclusion of all incomplete windows, so chart data alone does not prove task success. Upgrade receivers before senders in the remote collection path. Unified windows use application protocol version 3; legacy versions 1/2 support only the older complete pprof payloads.

### Sample Loss

Collection loss is recorded under `collection` in `profile_data.metrics.dropped_samples`. A full user-space queue waits for aggregation to make space or for the processing context to be canceled, without silently dropping data; `aggregation_queue` exists only for historical compatibility. `physical_usage` and Python retained-memory captures fail on explicit sample loss; other types may retain loss statistics. Cancellation does not guarantee export of final statistics, so empty results or missing loss fields do not alone prove no loss.

## Profiling API

See the [Profiling API](/docs/reference/profiling-api_en.md) for task creation, queries, result pagination, and stopping rules.

## CLI Parameters

See [profiler CLI Parameters](/docs/reference/profiler-cli_en.md) for defaults, limits, and applicable modes.

## Integration Tests

For reproducible workloads and stack assertions, see [Profiling Integration Tests](/docs/development/integration_en.md#profiling).
