---
title: profiler CLI Parameters
type: docs
author: HUATUO Team
date: 2026-10-21
weight: 6
---

This reference lists `profiler` parameters, defaults, and applicability. See [CLI Collection](/docs/best-practice/continuous-profiling_en.md#cli-collection) for prerequisites and examples, and [Output Formats](/docs/best-practice/continuous-profiling_en.md#output-formats) to choose a format.

Local collection defaults to collapsed stacks on stdout. Stream requires an explicit Unix socket.

## Observation output paths

The same path rules apply to profiler, irqtracing, iotracing, dropwatch, tcpshark retransmit, and sched-blame.

| `--output-path` value | Destination |
| --- | --- |
| `stdout`, `-`, `/dev/stdout`, `/dev/fd/1`, `/proc/self/fd/1` | Local formats write to stdout. With `tui`, these aliases open the [terminal viewer](#terminal-flame-graph-and-replay) without saving a gob report. |
| `stderr`, `/dev/stderr`, `/dev/fd/2`, `/proc/self/fd/2` | Reserved for diagnostics. Collection rejects these values. |
| `./stdout`, `./stderr`, other filenames | Write the local result to the named file. |
| `stdout/` or another directory | The tool generates a filename in the directory. A trailing slash also creates a missing directory. |

Paths are matched literally. Quote filenames containing spaces. For streaming, pass the Unix socket explicitly, for example `--output-format stream --output-path /var/run/huatuo-toolstream.sock`.

## General

| Parameter | Default | Applies To | Description |
| --- | --- | --- | --- |
| `--type`, `-t` | None | Collection | Observation type: `cpu` or `memory`; required |
| `--language`, `-l` | None | Collection | Target language: `c`, `c++`, `go`, `java`, or `python`; required |
| `--pid`, `-p` | None | Collection | Target PID; Java and Python accept comma-separated PIDs, native collection accepts at most one |
| `--container-id` | None | Collection | Target container ID; native CPU combines it with `--pid` as an AND filter using the host PID; otherwise mutually exclusive with `--pid` |
| `--duration`, `-d` | `10` | Collection | Total collection duration in seconds, minimum 1 |
| `--aggr-interval` | `10` | Collection | Aggregation interval in seconds; cannot exceed duration. Only native OnCPU `stream` output caps this interval at one second. |
| `--freq`, `-F` | `99` | CPU | Samples per second; Java maximum: 1000 |
| `--output-path` | `stdout` | Collection | Local file, directory, or `stdout`. Use a Unix socket for `stream`. End new directory paths with `/` |
| `--output-format` | `collapsed` | Collection | `collapsed`, `flamegraph`, `svg`, `tui`, `json`, `speedscope`, `chrometrace` or `stream`. `chrometrace` requires a time-based profile |
| `--output-sync-mode` | `sync` | stream | Wait for the storage acknowledgement |
| `--tui-open FILE` | None | Report replay | Open a saved terminal flame graph report |
| `--max-concurrent-procs` | `0` | Java, Python | Maximum concurrent collection child processes; `0` is unlimited |
| `--tool-path` | None | Java, Python | Shared root directory for external tools; required |
| `--binary-match-path` | None | Java, Python | Match target container processes by executable path |
| `--tracer-task-id` | Generated once per run | Collection | Collection task ID shared by toolstream and remote storage. Supply a non-zero, 20-character XID (lowercase base32hex, ending in `0` or `g`), or omit the flag to generate one. |
| `--enable-pprof` | `false` | Collection | Serve this process's Go runtime profiles on `127.0.0.1:6000` |
| `--version-format` | `text` | Version queries | Format for `--version`: `text`, `json`, or `short` |
| `--help`, `-h` | - | All | Show command help |
| `--version`, `-v` | - | All | Show version and build information |

These pprof endpoints describe the profiler process's own Go runtime, not the `--pid` target or Java/Python collector subprocesses. The listener is now restricted to loopback rather than all interfaces; an occupied port fails startup.

## Terminal flame graph and replay

`--output-format=tui` opens the flame graph in an interactive terminal after collection. Press `v` to cycle through the flame graph, the full frame list, and Top Table. Press `r` to return to the root of the current flame graph. Top Table sorts by descending `Self` by default. Press `s` to switch to descending `Total`.

The viewer shows the function, source path, and line when available, for example `leaf (/src/spin.c:5)`. It preserves the path reported by the resolver. The graph and Top Table count different source locations separately. Frames without a source location keep their original names.

The flame graph starts with call stacks alone. Press `g` (Group by) in the graph or frame list to enter a comma-separated list of `cpu`, `comm`, and `pid` fields, then press Enter to apply it. For example, `cpu,comm` groups by CPU, then by task name within each CPU. When replaying an IRQ report, you can also group by `irq_context`, `irq_type`, or `irq_vector`. A missing label appears as `field=?`. Press Ctrl+U then Enter to clear the grouping, or Esc to cancel editing.

Top Table covers the entire collection. `Self` counts weight at the stack leaf. `Total` counts weight for every occurrence of the function in a stack, including recursive calls.
Select a function and press Enter to find its call paths in the full frame list. Press `n` to jump to the next match.

With `--output-path` set to a file or directory, the profiler saves the gob report and prints its path before opening the viewer. A file path replaces the existing result. A symbolic link must point to an existing regular file, which is replaced while preserving the link. A directory gets an automatically named `profile_*.gob` file. Omit the path or use `stdout` or `-` for terminal viewing only. If the capture has no displayable samples, the command prints a notice and exits successfully without opening the viewer or modifying any existing report.

```sh
profiler --tui-open p.gob
```

`--tui-open p.gob` opens the report at `p.gob` in an interactive terminal. Use this option on its own. Replay requires a HuaTuo gob report and identifies it by its file header, regardless of the filename extension. The viewer displays known sample-loss counts by reason. Older reports show unknown completeness. Open reports only from trusted sources.

## Collection

Native on-CPU and memory collection require Linux `MEMBARRIER_CMD_GLOBAL` support (`CONFIG_MEMBARRIER` enabled and `NO_HZ_FULL` inactive). Ring swaps depend on this command providing a sched-RCU grace period on Linux 4.18 and a unified RCU grace period on Linux 5.0 and later; expedited membarrier commands cannot replace it. An RCU stall can delay a swap and collection shutdown.


| Parameter | Default | Applies To | Description |
| --- | --- | --- | --- |
| `--memory-mode` | None | Native and Java memory | Memory measurement; required with `--type memory` |
| `--cpu-list` | All CPUs | Native CPU | CPU list or ranges; off-CPU filtering uses the CPU where the task switches out |
| `--cpu-mode` | `oncpu` | Native CPU | `oncpu` samples by frequency; `offcpu` attributes blocked and runnable scheduling delays |
| `--with-hardware-pmu` | `false` | Native on-CPU | Require hardware PMU sampling; fail if unavailable without falling back to software CPU clock |
| `--offcpu-phase` | `all` | Native off-CPU | Accumulate `all`, `blocked`, or `runqueue` time |
| `--offcpu-min-duration-us` | `1000` | Native off-CPU | Discard phases shorter than this duration in microseconds |
| `--offcpu-stats` | `false` | Native off-CPU | Collect BPF diagnostic statistics; adds overhead to error and cleanup paths |
| `--file-name-line-with-kernel <n>` | `0` | Native | For the main kernel, `0` (default) resolves symbols only, `1` adds files and lines, and `2` also expands available inline frames. |
| `--thread-group` | `false` | Native | Also collect other threads in the target PID's thread group |
| `--physical-memory-probability` | `100` | Native physical memory | Physical-memory event sampling probability from 1 to 100 |
| `--log-bpf-debug` | `false` | Native | Emit BPF debug events; not recommended for routine collection |

Native ELF and main-kernel lookups use the Go standard library to read DWARF, including DWARF 5, in little-endian x86-64 ELF files. The `.debug_aranges` section is optional. If a user-space ELF lacks embedded DWARF, the profiler looks for a separate file with the same GNU Build ID under `/usr/lib/debug/.build-id/` on the host. For example, Build ID `12345678` maps to `/usr/lib/debug/.build-id/12/345678.debug`.

Main-kernel line lookup requires a local `vmlinux` matching the running kernel’s GNU Build ID. Kernel modules use symbols only. In all modes, user-space C and C++ stacks include available source lines and DWARF inline frames. Go uses `pclntab` and returns at most one source location per address. In an ELF containing both Go and native code, only addresses outside the Go function table’s range use DWARF. Missing lines fall back to a function name or a hexadecimal address.

Native stacks use the sampled address for the first frame and the byte before each return address to locate the call site for subsequent frames. Displayed kernel symbol offsets and addresses for unnamed user frames use the original sampled addresses, including return addresses. For unnamed user frames, `ELF 0x1040 [/usr/lib/libfoo.so]` identifies the virtual address in the ELF file. If translation fails, the tool shows the original runtime address, such as `PC 0x70001040`, followed by the mapped path when known.

Stripped Go 1.26 binaries can supply the code base through `.go.module`. Some older externally linked PIE binaries lose the named `pclntab` section and its bounding symbols when stripped, preventing Go source lookup.

If truncating a mapped ELF file in place causes a read fault, the profiler falls back to a symbol or address, but it cannot detect same-size rewrites that cause no fault.

Each collection caches up to 256 PIDs, 32,768 mappings in total, and 64 user-space ELF files including shared libraries. Of the 16 source line readers allowed at once, 14 can remain open for user-space files. One slot each is reserved for the main kernel and temporary lookups. When the ELF cache fills, it closes the least recently used file and its line reader. Later access reopens the file and checks its identity.

Each task caches results for up to 32,768 addresses and an estimated 16 MiB. Mode `0` assigns the full budget to user space. Modes `1` and `2` reserve 8,192 entries and 4 MiB of that budget for the main kernel. Lookups continue when a cache fills. Native On-CPU profiling also reuses resolved stacks across aggregation windows, up to 4,096 stacks and an estimated 4 MiB.

The tool caches process mappings by PID. If a stack contains an address outside all cached mappings, the tool can reread `/proc/<pid>/maps` once for that stack. It adds nonoverlapping code mappings only if the process start time and executable still match and the cache has space. If the reread detects a different start time or executable, the entire user stack shows raw addresses for that lookup. Existing mappings remain unchanged during collection. PID reuse, a new executable, or a remapped address can cause missing or stale user-space symbols and lines. Start a new collection to read the current mappings.

`svg` and `flamegraph` display the file and line after the function name. Within a call path, SVG merges frames at different offsets in the same main-kernel function when they map to the same file and line, and the TUI keeps the offsets distinct. `speedscope`, `json`, and `stream` preserve source fields. `collapsed` and `chrometrace` show only frame names. When inline expansion would exceed 4,096 frames per stack or the sample text budget, the tool falls back per address to one source location, a function name, or an address. It may omit the mapped path to fit the text budget. Stack order and sample weight stay the same.

When the hardware PMU event or sampling is unsupported, the command exits with code `1` and identifies the error on stderr with `Error: hardware_pmu_unavailable:`. Permission and other startup errors do not use this marker.

`--cpu-list` replaces `--cpuid` without an alias. The IRQ tool also uses `--cpu-list`; its former `--target-cpu` option is removed. Upgrade calling scripts together with the tools.

## Logging

| Parameter | Default | Description |
| --- | --- | --- |
| `--log-level` | `error` | `trace`, `debug`, `info`, `warn`, or `error` |
| `--log-file` | `stderr` | Log file path or any stderr alias listed above. Use `./stderr` for a file named `stderr` |
| `--log-size` | `100` | Log rotation size in MB; `0` disables rotation. File output only |
| `--verbose` | `false` | Set the log level to debug and use the configured log destination. |

Use separate files for results and diagnostics. For example, `--output-path profile.json 2>>profile.json` fails because both outputs refer to the same file.

If rotation cannot preserve the log owner, the process reports the error on stderr and keeps appending to the original file. Give the service ownership of the log to let rotation resume.
