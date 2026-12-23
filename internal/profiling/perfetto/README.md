# Native OnCPU records

This package encodes short OnCPU captures as Perfetto trace packets.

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
