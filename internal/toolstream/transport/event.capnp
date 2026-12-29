@0xc0aefe4459d6cfa3;

using Go = import "/go.capnp";
$Go.package("transport");
$Go.import("github.com/ccfos/huatuo/internal/toolstream/transport");

enum SyncMode {
    unspecified @0;
    async @1;
    sync @2;
}

# First frame sent by a client; carries connection-level metadata.
struct ConnectRequest {
    toolName     @0 :Text;
    version      @1 :Text;
    id           @2 :Text $Go.name("ID");
    protoVersion @3 :UInt32 = 1;
    serviceName  @4 :Text;   # required handler route; toolName is optional source metadata
    syncMode     @5 :SyncMode;
    metadata     @6 :Data;   # opaque connection metadata owned by the selected service
}

# Chunk is every subsequent data / control frame.
# Mirrors transport-design.md DataChunk.
struct Chunk {
    data        @0 :Data;    # opaque payload, handler decides how to parse
    commit      @1 :Bool;    # with end, requests successful result finalization
    end         @2 :Bool;    # true marks a normal end of stream
    error       @3 :Text;    # non-empty marks a fatal error from the tool
    containerID @4 :Text;    # tool-declared container ID for this chunk; daemon
                             # uses it for storage routing; empty = unassociated
}

# Message is the top-level envelope, one ConnectRequest followed by one or more Chunks.
struct Message {
    union {
        connect @0 :ConnectRequest;
        chunk   @1 :Chunk;
        ack     @2 :CommitAckFrame;
    }
}

enum CommitStatus {
    unknown    @0;
    committed  @1;
    incomplete @2;
    failed     @3;
}

struct CommitAckFrame {
    status           @0 :CommitStatus;
    failedDataFrames @1 :UInt64;
}
