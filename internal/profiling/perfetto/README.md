# Native OnCPU records

This package encodes short OnCPU captures as Perfetto trace packets.
The [profiler CLI](../../../docs/reference/profiler-cli_en.md#native-on-cpu-recordings)
can deliver a recording for later selection and aggregation.

The producer gives `perfetto.NewOnCPUEncoder` an `io.Writer` and a fixed sampling
rate. The recording task checks each batch's size, frequency and loss reasons
before enqueueing it. Call `WriteBatch(hits, dropped)` synchronously with the
read-only `[]oncpu.Hit` and collection loss count, including a possible final
loss-only delivery. `Finish` takes `*oncpu.Metadata` with the actual capture
bounds, task, host and boot IDs, and any clock readings. The caller owns the
writer and must discard incomplete output after an error.

After checking delivery integrity, call `perfetto.DecodeOnCPU(ctx, data, maxHits)`
on the complete record. The resulting `*oncpu.Recording` retains delivery
order and the original weights checked against the sampling rate. Filter on
`KernelObservedNS` using a half-open interval and use `WeightNS` for CPU time.
Frames can be shared within a batch. Treat them as immutable.

## Huatuo OnCPU v1

- Each nonempty batch resets the incremental state of sequence 1 and defines
  its own task, CPU, frame and callstack IDs. Frames run from root to leaf,
  with native user frames followed by kernel frames. A kind-zero
  `[stack unavailable]` marker preserves the weight of an unresolved stack in
  Trace Processor. The Huatuo reader returns empty frame lists for this marker.
- `ProcessTree.Thread` precedes a thread's first hit in a batch and any hit
  with a changed name. Resolve names in packet order before sorting hits.
  Joining the SQL thread table alone can lose historical names. Linux may
  truncate a task name inside a UTF-8 character. The native collector keeps
  valid names unchanged and renders invalid ones as `[comm bytes: 0x...]`
  using all captured bytes before NUL. This form exceeds the kernel name
  limit even for one byte. The same label works in summaries and recordings.
- `StackSample` stores both the estimated CPU time in nanoseconds and the
  original count as a follower counter. Use integer arithmetic for
  `count * floor(1e9 / frequencyHz)`. A sampling point does not establish
  how long the sampled activity lasted.
- File time equals the kernel monotonic reading. Clock snapshots pair these
  clocks and include a realtime midpoint when the two surrounding realtime
  reads are ordered. Both raw readings are retained, including backwards
  steps. Missing snapshots leave the local timeline usable.
- A final `TraceAttributes` packet identifies `huatuo.oncpu.v1`, the capture
  and its coverage, frequency, hit count and collection losses. The loss
  total is a decimal string to preserve the full unsigned range. It cannot
  be attributed to an arbitrary subrange. This footer does not replace a
  transport checksum or a publication acknowledgement.

The private [schema](internal/tracepb/trace.proto) projects the fields used
from [Perfetto v59.1](https://github.com/google/perfetto/tree/v59.1/protos/perfetto).
It includes instructions for regenerating the Go bindings. The reader only
accepts this producer's layout. Check compatibility independently with
Trace Processor when changing the projection or packet layout.

The provider tests named `TestNativeOnCPUPerfetto*` check selection, stack
ownership, clocks, losses and failures. Compare `BenchmarkNativeOnCPUHandoff`
with `BenchmarkNativeOnCPUPerfetto` using the same batch size and Go version.

## Agent delivery

An optional [Elasticsearch recording index](../../../docs/configuration/huatuo-bamai-configuration_en.md#61-elasticsearchopensearch)
enables the Toolstream receiver in `huatuo-bamai`. The profiler sends only
windows unless explicitly invoked with `--result-kind recording`.

The native collector bounds capture time immediately before the first attach
attempt and after detach. Each CPU may be active for a shorter interval.
The recording includes the hostname visible to the profiler, Linux boot ID,
and realtime readings bracketing monotonic time at both ends and once per
second when available. Hostnames alone do not uniquely identify hosts.

A recording task queues at most 32 immutable batches, each holding up to
256 hits and 1 MiB of accounted text. An overflowing queue, more than
1,000,000 hits or over 64 MiB of encoded bytes including the footer fails
the capture before commit. The final batch may contain just loss reports.
The task drains its queue and commits after a clean stop. The original
summary path retains blocking delivery.

1. Connect to `profiling_recording_service` with tool `profiler`, business
   version `1` and the platform task's canonical UUID.
2. Send the encoded bytes with `Client.SendBytes` in frames of 1 to 65,536
   bytes. After `Finish`, use `Client.Send` with both `End` and `Commit` to
   send a JSON `profiling.RecordingCommit`. Its `total_bytes` and lowercase
   hex `sha256` cover all body frames including the footer. A capture with
   only reported losses still has a body. If all clock snapshots allow a
   common offset, `time_range` stores the earliest possible `start_unix_ns`
   and latest possible `end_unix_ns` (inclusive). These bounds are for
   navigation only. Selections use the clocks in the verified original.
3. The Agent creates blocks at `<uuid>:native.oncpu:1:block:<n>` starting
   at zero. Each block holds 1 MiB before Base64 encoding except for a
   possible short tail. On successful verification the Agent creates
   `<uuid>:native.oncpu:1:published` with the block count, byte count and
   digest plus the optional time range, then acknowledges the commit.
   A duplicate ID requires matching
   stored content. A missing acknowledgement leaves publication uncertain.
4. Use `store.NewRecordingStore` and `ReadOnCPU(ctx, taskID, maxBytes)` to
   check the publication size before fetching blocks by ID. No summary or
   index refresh is required. Abandoned blocks without a publication are
   unreadable through this API. Plan for their retention separately.
   The store verifies the bytes. Consumers
   still need to decode the capture and check the embedded task identity.

After building Huatuo, run `bash integration/run.sh test_profiler_oncpu_recording.sh`
in an isolated Linux test environment with Docker, Go and Agent privileges.
The [test](../../../integration/testdata/oncpu_recording/recording_test.go)
starts the Agent on the default Toolstream socket, uses the runner's
Elasticsearch service and removes its own test indices.

The [result access test](../../../integration/testdata/oncpu_recording/access_test.go)
seeds SQLite Jobs with controlled Node outcomes, sends synthetic results through
the real Agent, then reads them via the authenticated Apiserver HTTP routes
after the Agent exits. It blocks reads on each index separately and checks
missing, malformed and mismatched recordings. See the
[API reference](../../../docs/reference/profiling-api_en.md#read-a-recording)
for access rules.

The [platform check](../../../integration/testdata/oncpu_recording/verify_platform.py)
runs live captures through the API, blocks writes to each index in turn
and checks both default and explicit summary jobs. After the Agent exits
it opens the recording link in Grafana and selects progressively smaller
time ranges while the summary index is unreadable.
