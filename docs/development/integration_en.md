---
title: Integration Tests
type: docs
description:
author: HUATUO Team
date: 2026-03-04
weight: 5
---

Integration and E2E tests verify Huatuo collection, service interfaces, and external dependencies. This guide covers running tests, configuring the test environment, and reading results.

## Run Tests

Run commands from the repository root. Tests require Linux and root privileges. Use a dedicated test node for cases involving containers, Pods, or block devices.

Build and run through the Makefile:

```bash
sudo make integration
sudo make e2e
sudo make test
```

`make test` includes unit, integration, and E2E tests. Alternatively, build first, then run scripts as root:

```bash
make build test-build
sudo bash integration/run.sh
sudo bash e2e/run.sh
```

### Single Cases and Repetitions

An optional count after the script name sets repetitions. It defaults to 1 and accepts 1–1,000. The number of selected tests multiplied by repetitions must not exceed 10,000.

```bash
sudo bash integration/run.sh test_metrics_exclude_filter.sh 10
sudo bash e2e/run.sh test_metrics.sh 2
```

You can also select E2E with `--suite e2e`:

```bash
sudo bash integration/run.sh --suite e2e test_metrics.sh 2
```

Invalid arguments return exit code 2 without creating a run directory or report.

### Parallel Runs

Integration tests default to one worker. `-j` accepts 1–8; `TEST_INTEGRATION_WORKERS` also sets the worker count:

```bash
sudo bash integration/run.sh -j 2
sudo env TEST_INTEGRATION_WORKERS=2 make integration
```

Some cases require exclusive execution, so actual concurrency may be lower. Run only one suite runner per host. E2E always runs serially and does not accept `-j` greater than 1.

E2E cases use a runner-started default bamai unless declared otherwise in `integration/lib_runner.sh`. A case that needs its own blacklist or configuration can add `["e2e/test_example.sh"]=script-self-managed` to `runner_test_bamai_startup` (`runner` is the default). The runner still initializes service addresses, but the case launches bamai with its own configuration and verifies each daemon's logs before replacement, including daemons in subdirectories. Cleanup retains strict checks for logs/PID files in the case workspace; skipping before startup does not require a daemon log. Integration tests continue to manage their own services.

## Environment Requirements

Run `make build test-build` before invoking scripts; missing build artifacts cause failures. Reports require `jq`. The test environment also needs `unshare`, `mount`, `flock`, `ss`, and `stat`. Individual cases check their required commands, kernel capabilities, services, and input files.

Missing root privileges or required namespace commands cause selected cases to report SKIP. Cases also report specific reasons for missing external dependencies. SKIP does not mean validation passed.

Common environment variables:

| Variable | Purpose |
| --- | --- |
| `TEST_INTEGRATION_WORKERS` | Integration worker count; default 1 |
| `KUBELET_CERT`, `KUBELET_KEY` | Client certificate and private key paths for the local kubelet |
| `TEST_PROFILER_TOOL_DIR` | Java/Python collection tool directory; default `_output/tools` |
| `TEST_APISERVER_NODE` | Local Kubernetes node name for the apiserver matrix |
| `TEST_APISERVER_NATIVE_IMAGE`, `TEST_APISERVER_GO_IMAGE`, `TEST_APISERVER_JAVA_IMAGE`, `TEST_APISERVER_PYTHON_IMAGE` | Apiserver matrix images. C/C++ uses the same pinned GCC image digest as CI by default. |
| `TEST_IO_DISK` | Dedicated scratch disk for IO tests; contents may be overwritten |

Pass overrides with `sudo env NAME=value ...` so sudo environment filtering does not discard them.

On a Kubernetes test node, run `sudo env TEST_KUBELET_SYNC_RBAC_MODE=Legacy bash integration/run.sh test_node_kubelet_service_account.sh` to verify ServiceAccount sync. The test requires a kubeconfig that can create Pods and RBAC resources, local kubelet Webhook authentication and authorization, a verifiable kubelet serving certificate, and `busybox:1.36.1` in the local CRI image store. It uses the cluster CA from kubeconfig by default. Set `TEST_KUBELET_SYNC_CA_FILE` to use a different CA file.

## Results and Logs

| Result | Meaning |
| --- | --- |
| PASS | Test and cleanup succeeded |
| SKIP | Missing dependencies, unstarted execution, or cancellation; see the report reason |
| FAIL | Test, service preparation, or cleanup failed |

After a failure, no new cases start. Unstarted and cancelled executions are SKIP. INT/TERM interruption returns 130/143. A run with only skipped cases can return success, so also inspect counts and skip reasons.

Each valid invocation creates `huatuo-test.XXXXXX/` under `TMPDIR`, which defaults to `/tmp`. To put intermediate files and reports on disk, select an existing writable directory with `sudo env TMPDIR=/path/to/disk/tmp bash integration/run.sh`. Relative `TMPDIR` paths are resolved from the directory that launches the runner. Integration runs remove this directory after every execution passes and the final summary is printed. Runs with skips, failures, or interruptions retain it for diagnosis. E2E runs retain it regardless of outcome. The run directory contains `test_run_results.json`; each execution directory contains `stdout.log`, `stderr.log`, and service logs, configuration, and response data. For a fully passing integration run, the printed `output_dir` and `results_path` refer to the directory removed at completion.

### Console Summary

The console shows individual results, a JSON summary, and then failed test logs:

| Field | Meaning |
| --- | --- |
| `status` | `passed`, `failed`, or `interrupted` |
| `output_dir`, `results_path` | Run directory and full report path |
| `runs_per_test` | Planned repetitions per test |
| `started_at`, `finished_at`, `duration_seconds` | Start time, finish time, and elapsed seconds |
| `execution_counts` | `total`, `passed`, `failed`, `skipped`, including repeated and unstarted executions |
| `skipped_tests` | Names of skipped tests |
| `failed_tests` | Failed test names, execution indexes, reasons, and logs |
Each `failed_tests` entry contains `name`, `run_index`, `reason`, and `logs`. The `logs` array contains paths relative to `output_dir`.

Logs include nonempty `.log`, `.err`, `.out`, `.json`, and `.conf` text files under the failed execution directory. Binary files, `test_run_results.json`, and `reason.*.log` are excluded. Each failed execution has a `Failed: ... (run N/M)` heading after the JSON summary, followed by file headings and contents. Files larger than 64 KiB show a `(64KB)` heading and their last 64 KiB; full content remains in the original file. Start diagnosis with `reason` and `stderr.log`, then inspect related service logs and responses.

Log contents are printed as text, including JSON files. Explicit failure reasons take precedence. Unhandled command failures record the script, line, command, and exit code. Failures without a recorded cause retain the exit-code fallback; caught child errors are not treated as the test failure.

### Full Report

`test_run_results.json` uses `schema_version: 1`:

| Field | Meaning |
| --- | --- |
| `suite`, `runs_per_test` | Suite and planned repetitions per test |
| `status` | `running`, `completed`, `aborted`, `interrupted` |
| `exit_code`, `reason` | Run exit code and reason for early termination |
| `started_at`, `finished_at`, `duration_seconds` | Start time, finish time, and elapsed seconds |
| `execution_counts` | Execution counts |
| `test_executions` | One record for each planned execution of each test |

Each execution contains `test_name`, `run_index`, `result`, `exit_code`, `reason`, timestamps and duration, and `logs.stdout` / `logs.stderr` paths relative to the report directory. Results are `passed`, `failed`, or `skipped`; unfinished executions use `null`. Unstarted executions have no timestamps or logs. Unknown process exit codes are `null`. Cleanup failure can make an execution `failed` even if its process exited with code 0.

A report with `status: running` is incomplete and must not be treated as final. Forced termination or report write failures can leave this state.

Inspect failed or skipped executions:

```bash
jq '.test_executions[] | select(.result == "failed" or .result == "skipped") | {test_name, run_index, result, reason, logs}' /tmp/huatuo-test.XXXXXX/test_run_results.json
```

## Common Test Cases

### CPU Metrics and Autotracing

```bash
sudo bash e2e/run.sh test_metrics_cpu_util.sh
sudo bash e2e/run.sh test_metrics_cpu_stat.sh
sudo bash e2e/run.sh test_metrics_cpu_runqlat_tracing.sh
sudo bash e2e/run.sh test_autotracing_cpuidle.sh
sudo bash e2e/run.sh test_autotracing_dload.sh
sudo bash e2e/run.sh test_autotracing_dload_debug.sh
sudo bash e2e/run.sh test_autotracing_dload_profiling.sh
sudo bash e2e/run.sh test_autotracing_dload_recovery.sh
```

These cases need local Kubernetes/kubelet access. The reference environment is a VM with 4 CPUs and 8 GB of memory. Install `stress-ng`. CPU util/stat also require `sysstat`. The container runtime must be able to obtain workload images. CPU reference collection and cpuidle also require Docker.

CPU metrics support cgroup v1/v2. Runqlat and cpuidle require the relevant kernel sampling capabilities. The Dload functional, profiling, and recovery tests require Legacy cgroups, taskstats, dm-delay, `dmsetup`, `losetup`, `mkfs.ext4`, `modprobe`, `nsenter`, mount privileges, and an available loop device. The Dload Debug test requires cgroup v2 and running containers visible to the kubelet. The Debug, profiling, and recovery tests use Docker to start Elasticsearch. The profiling test also requires Python 3 and starts an apiserver to check flame graph queries and Grafana link configuration.

The startup configuration and non-Legacy cgroup tests run without Kubernetes or block devices.

```bash
sudo bash integration/run.sh test_autotracing_dload_config.sh
sudo bash integration/run.sh test_autotracing_dload_cgroup.sh
```

### Apiserver

```bash
sudo bash integration/run.sh test_apiserver_profile_disabled.sh
sudo bash integration/run.sh test_apiserver_profiling.sh
sudo bash e2e/run.sh test_apiserver_profiling.sh
sudo bash e2e/run.sh test_apiserver_profiling_matrix.sh
```

Integration cases cover authentication, capabilities, parameters, and invalid requests. E2E covers profile results, pagination, flamegraphs, and the language/sampling matrix. Run `test_apiserver_profiling_{stop,concurrent,recovery,node_recovery}.sh` separately for stopping, concurrency, and recovery scenarios.

API checks without storage do not need Docker, perf, or a compiler. Sampling tests need Docker, curl, jq, ss, timeout, perf settings that allow sampling, and built collection tools. Native host workloads also need gcc.

The matrix additionally requires Python 3, ip, kubectl administration access, crictl, local kubelet credentials, and asprof/py-spy. `TEST_APISERVER_NODE` can select the local node. Otherwise, the test matches it automatically and fails if the match is ambiguous.

C/C++ uses a pinned GCC image digest. The other default images are `golang:1.24`, `eclipse-temurin:17-jdk`, and `python:3.11-slim`. Override them with the corresponding `TEST_APISERVER_*_IMAGE` variables. Image access is required at runtime. The workspace `summary.tsv` records each matrix combination's result.

### Profiling

```bash
sudo bash integration/run.sh test_profiler_native_cpu.sh
sudo bash integration/run.sh test_profiler_native_cpu_offcpu.sh
sudo bash integration/run.sh test_profiler_native_memory_virtual_alloc.sh
sudo bash integration/run.sh test_profiler_native_memory_physical_usage.sh
sudo bash integration/run.sh test_profiler_java_cpu_multi_pid.sh
sudo bash integration/run.sh test_profiler_java_memory_usage_alloc.sh
sudo bash integration/run.sh test_profiler_python_cpu_multi_pid.sh
```

Java/Python cases need the corresponding collection tools in `TEST_PROFILER_TOOL_DIR`. Container, thread-group, and CPU-specific tests are `test_profiler_native_cpu_container.sh`, `test_profiler_native_cpu_thread_group.sh`, and `test_profiler_native_cpu_list.sh`.

### Storage and Resource Limits

These storage tests do not require Elasticsearch:

| Test | Checks |
| --- | --- |
| `test_basic_storage_elasticsearch_config.sh` | Elasticsearch configuration completeness and startup behavior |
| `test_basic_storage_localfile_rotation.sh` | LocalFile rotation, retention count, and event data |

LocalFile rotation needs kernel BTF, the `skb/kfree_skb` tracepoint, and built Dropwatch tools.

```bash
sudo bash integration/run.sh test_node_runtime_limits.sh
```

The resource-limit test checks CPU and memory configuration during startup and normal operation. It needs writable CPU and memory controllers; cgroup v2 also needs accessible systemd. Run on both v1/hybrid and v2 environments to establish coverage of both hierarchies. A busy environment or missing capabilities produces SKIP. This case does not test CPU throughput or OOM behavior.

### IO

IO cases cover public metrics, container attribution, automatic diagnostics,
health events and device evidence. Run on a dedicated Linux test node with
BPF/BTF support. Build as an ordinary user, then run the harness as root:

```bash
make build test-build
sudo bash integration/run.sh test_metrics_io_wait.sh
sudo env TEST_IO_DISK=/dev/vdb bash integration/run.sh test_metrics_blk_iotrace.sh
```

`TEST_IO_DISK` defaults to `/dev/disk/by-id/virtio-huatuo-ci-io`. It must be a
dedicated scratch disk whose contents may be overwritten. When the default
device is missing, cases that require it are skipped. A missing device at a
different configured path, a non-block device, or a mounted or partitioned disk
fails the case. MD, loop and NVMe-loop backing files also
use this disk. Cases requiring SCSI driver controls create separate
`scsi_debug` devices. Container cases use the local Kubernetes node and
existing kubelet credentials.

`make unit` checks Go configuration, compatibility selection, decoding and metric conversion.
Host and container metric cases verify real blk_iotrace output; they do not
independently verify complete tracepoint argument counts on each kernel or
exercise every remap path.

Health evidence cases invoke real `smartctl` and `nvme`, requiring
`smartmontools` and `nvme-cli`, respectively. Controlled tool responses cover
command failures.

### SchedBlame

```bash
sudo bash integration/run.sh test_sched_blame.sh
```

Use an isolated Linux 4.18–6.5 test environment with BTF, scheduler and cgroup hooks, a local Kubernetes node, kubelet authentication, and a cached `BUSINESS_POD_IMAGE`. Unsupported kernels or missing capabilities produce SKIP.

Success prints `sched-blame live collection verified`. Failed runs retain CSV data, command logs, and Pod diagnostics in the workspace. This case verifies live collection and contention scenarios, not exact resource accounting.
