---
title: profiler CLI Parameters
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 6
---

This reference lists `profiler` parameters, defaults, and applicability. See [CLI Collection](/docs/best-practice/continuous-profiling_en.md#cli-collection) for prerequisites and examples, and [Output Formats](/docs/best-practice/continuous-profiling_en.md#output-formats) to choose a format.

Both `--output-path` and `--output-format` must be explicit. The declared default for `--output-format` is `collapsed`, but validation does not allow the flag to be omitted.

## General

| Parameter | Default | Applies To | Description |
| --- | --- | --- | --- |
| `--type`, `-t` | None | All | Observation type: `cpu` or `memory`; required |
| `--language`, `-l` | None | All | Target language: `c`, `c++`, `go`, `java`, or `python`; required |
| `--pid`, `-p` | None | All | Target PID; Java and Python accept comma-separated PIDs, native collection accepts at most one |
| `--container-id` | None | All | Target container ID; native CPU combines it with `--pid` as an AND filter using the host PID; otherwise mutually exclusive with `--pid` |
| `--duration`, `-d` | `10` | All | Total collection duration in seconds, minimum 1 |
| `--aggr-interval` | `10` | All | Aggregation interval in seconds; cannot exceed duration |
| `--freq`, `-F` | `99` | CPU | Samples per second; Java maximum: 1000 |
| `--output-path` | Required | All | Local file, directory, or `stdout`; Unix socket for `remote-store`. End new directory paths with `/` |
| `--output-format` | `collapsed` | All | `collapsed`, `flamegraph`, `svg`, `json`, `speedscope`, `chrometrace`, or `remote-store`; `chrometrace` needs a time-based profile and is rejected for `--type=memory`; must be explicit together with `--output-path` |
| `--max-concurrent-procs` | `0` | Java, Python | Maximum concurrent collection child processes; `0` is unlimited |
| `--tool-path` | None | Java, Python | Shared root directory for external tools; required |
| `--binary-match-path` | None | Java, Python | Match target container processes by executable path |
| `--task-id` | Empty; generated internally for local output | All; required for `remote-store` | Stable collection task ID shared by toolstream and remote storage |
| `--enable-pprof` | `false` | The tool itself | Serve this process's Go runtime profiles on `127.0.0.1:6000` |
| `--version-format` | `text` | Version queries | Format for `--version`: `text`, `json`, or `short` |
| `--help`, `-h` | - | All | Show command help |
| `--version`, `-v` | - | All | Show version and build information |

These pprof endpoints describe the profiler process's own Go runtime, not the `--pid` target or Java/Python collector subprocesses. The listener is now restricted to loopback rather than all interfaces; an occupied port fails startup.

## Collection

Native on-CPU and memory collection require Linux `MEMBARRIER_CMD_GLOBAL` support (`CONFIG_MEMBARRIER` enabled and `NO_HZ_FULL` inactive). Ring swaps depend on this command providing a sched-RCU grace period on Linux 4.18 and a unified RCU grace period on Linux 5.0 and later; expedited membarrier commands cannot replace it. An RCU stall can delay a swap and collection shutdown.


| Parameter | Default | Applies To | Description |
| --- | --- | --- | --- |
| `--memory-mode` | None | Native and Java memory | Memory measurement; required with `--type memory` |
| `--cpu-list` | All CPUs | Native CPU | CPU list or ranges; off-CPU filtering uses the CPU where the task switches out |
| `--cpu-mode` | `oncpu` | Native CPU | `oncpu` samples by frequency; `offcpu` attributes blocked and runnable scheduling delays |
| `--require-hardware-pmu` | `false` | Native on-CPU | Require hardware PMU sampling; fail if unavailable without falling back to software CPU clock |
| `--offcpu-phase` | `all` | Native off-CPU | Accumulate `all`, `blocked`, or `runqueue` time |
| `--offcpu-min-duration-us` | `1000` | Native off-CPU | Discard phases shorter than this duration in microseconds |
| `--offcpu-stats` | `false` | Native off-CPU | Collect BPF diagnostic statistics; adds overhead to error and cleanup paths |
| `--enable-line <n>` | `0` | Native | The default (`0`) looks up files and lines in user space and resolves only symbols in the kernel. Mode `1` adds main-kernel files and lines. Mode `2` also expands available DWARF inline frames. |
| `--thread-group` | `false` | Native | Also collect other threads in the target PID's thread group |
| `--physical-memory-probability` | `100` | Native physical memory | Physical-memory event sampling probability from 1 to 100 |
| `--log-bpf-debug` | `false` | Native | Emit BPF debug events; not recommended for routine collection |

Native ELF and main-kernel lookups support DWARF 2–4 with `.debug_aranges` in little-endian x86-64 ELF files. The main kernel also requires a local `vmlinux` matching the running kernel’s GNU Build ID. Kernel modules use symbols only. For Go programs, the tool uses `pclntab` and returns at most one source location per address. Missing lines fall back to a function name or a hexadecimal address. Source lookup warnings go to stderr, independently of `--log-file`.

Each collection caches up to 256 PIDs, 32,768 mappings in total, and 14 user-space ELF files. Entries beyond these limits are looked up temporarily for the current stack. Cached mappings and files remain unchanged until the collection ends. PID reuse, a new executable, or a change in shared library mappings can cause missing or stale user-space symbols and lines. Start a new collection to read the updated mappings.

`svg` and `flamegraph` display the file and line after the function name. `speedscope`, `json`, and `remote-store` preserve source fields. `collapsed` and `chrometrace` show only frame names. When inline expansion would exceed 4,096 frames per stack or the sample text budget, the tool falls back per address to one source location, a function name, or the raw address. It preserves stack order and sample weight.

When the hardware PMU event or sampling is unsupported, the command exits with code `1` and identifies the error on stderr with `Error: hardware_pmu_unavailable:`. Permission and other startup errors do not use this marker.

`--cpu-list` replaces `--cpuid` without an alias. The IRQ tool also uses `--cpu-list`; its former `--target-cpu` option is removed. Upgrade calling scripts together with the tools.

## Logging

| Parameter | Default | Description |
| --- | --- | --- |
| `--log-level` | `error` | `trace`, `debug`, `info`, `warn`, or `error` |
| `--log-file` | `stdout` | Log file path or `stdout` |
| `--log-size` | `100` | Log rotation size in MB; `0` disables rotation. File output only |
| `--verbose` | `false` | Equivalent to `--log-level debug --log-file stdout`, overriding explicit log settings |
