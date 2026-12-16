# Firehose reader protocol 4.0 (draft for decision)

Status: DECISIONS TAKEN (section 7), nothing implemented.
Origin: end-to-end latency work for large-payload chains (see REPORT.md). Goals: tracer
emits the bstream envelope directly (extensible metadata, timing fields), zero-copy and
streaming friendly, declared (not negotiated) transport, optional binary channel and
compression.

## 1. Principles

1. **Declaration, not negotiation.** The node announces what it sends; the reader supports it
   or fails fast (fatal, precise message). No reader-to-node handshake, no env offer.
2. **The envelope is `pbbstream.Block`.** The tracer fills it. The payload is the chain block
   in `payload` (`Any`); `payload.type_url` is the authoritative block type.
3. **Mandatory vs optional is explicit in the proto** (proto3 `optional`, `*_UNSPECIFIED = 0`
   enums, comments, and one shared `Validate()` in `bstream`). No protovalidate for now.
4. **Rollout: readers first**, then tracers (opt-in by tracer config), protocols 1.0/3.0/3.1 stay
   supported by readers indefinitely. Old readers already fail loudly on an unknown
   `FIRE INIT` major version.

## 2. INIT line

```
FIRE INIT 4.0 <ProtocolInit as ProtoJSON, single line>
```

- `4.0` is positional and first (a reader can reject it without parsing the rest).
- No block type in INIT (it travels in each block's `payload.type_url`).

```proto
// sf.bstream.v1, in the bstream repo next to Block
message ProtocolInit {
  // What the reader MUST understand. Parsed strictly: an unknown field, enum name or oneof
  // member is fatal. Adding a feature is a minor version bump (4.1).
  Features features = 1;

  // What the reader MAY ignore (logs). Parsed leniently: unknown fields are dropped, new
  // info fields can be added at any time without a version bump.
  Info info = 2;
}

message Features {
  // Where the blocks that follow are written. Nothing set = inline.
  oneof transport {
    Inline inline = 1;  // same stream as this INIT line (stdout, stdin, a FIFO / named pipe)
    Fd     fd     = 2;  // another inherited fd, only when the reader spawned the node
  }
  Encoding    encoding    = 3;  // default BASE64
  Compression compression = 4;  // default NONE
  Checksum    checksum    = 5;  // default CRC32C, only used by the BINARY encoding
}
message Inline {}
message Fd { int32 number = 1; }   // REQUIRED within Fd; inherited file descriptor, e.g. 3
enum Encoding    { BASE64 = 0; BINARY = 1; }          // zero value = default
enum Compression { NONE = 0; ZSTD = 1; S2 = 2; }      // zero value = default
enum Checksum    { CRC32C = 0; NONE_CHECKSUM = 1; }   // zero value = default; NONE omits the crc field

message Info {
  optional NodeInfo node = 1;
}
message NodeInfo {
  string          name    = 1;  // REQUIRED within NodeInfo when present
  string          version = 2;  // REQUIRED within NodeInfo when present
}
```

On the wire (ProtoJSON omits default values, so `{}` is a valid, fully default INIT):
```
FIRE INIT 4.0 {}
FIRE INIT 4.0 {"info":{"node":{"name":"geth","version":"1.10.17-fh+hotfix (deadbeef)"}}}
FIRE INIT 4.0 {"features":{"fd":{"number":3},"encoding":"BINARY","compression":"S2"}}
```

Defaults: nothing says "inline, base64, no compression". `features` is parsed strictly
(`protojson` without `DiscardUnknown`) and `info` leniently. Reason (tested): with
`DiscardUnknown: true` Go silently maps an unknown enum name to the zero value, and drops an
unknown oneof member, so a newer tracer declaring a codec or transport the reader does not
know would be read as the default and produce garbage. Splitting lets informational fields
grow freely while anything affecting how bytes are read stays exact.

One INIT per stream: INIT is always in-band, at the start of the stream a reader reads. A node
feeding several readers (for example two named pipes, one per reader, as Solana and Injective
do today) writes its own INIT at the start of each pipe; each stream is self-describing and
nothing else changes. `inline` is the default and covers stdout, stdin and FIFOs; `fd`
only exists for the spawned-node case where blocks go to a different channel than INIT.

How the `fd` transport works (no reconnect): when it spawns the node, the reader creates a
second pipe and passes its write end to the node as an extra inherited fd (`ExtraFiles`,
fd 3). The node writes blocks to that fd instead of stdout; stdout/stderr stay pure logs.
Nothing to reconnect: if the node dies the pipe closes. Future transports extend the oneof
(for example `unix_socket { path }`) without a bump of the existing ones.

Validation rules (all fatal on the reader):
- `encoding = BINARY` requires a **dedicated** channel: the `fd` transport, or `inline` on
  an input the operator declared dedicated (a FIFO / named pipe input). A spawned node's
  stdout and a plain stdin are shared with logs and are rejected. `BASE64` is allowed
  anywhere.
- `fd` transport requires that fd to be open in the reader (the reader always provides fd 3
  when it spawns the node; in stdin mode a declared `fd` fails).
- A compression other than `NONE` must be supported by the reader build.

## 3. Block envelope

`pbbstream.Block` with these changes (bstream repo; mirror in `BlockMeta` per its comment):

```proto
// REQUIRED (tracer): number, id, parent_id, parent_num, timestamp, lib_num, payload.
// OPTIONAL: partial_index, last_partial (default 0/false), timings.
// Fields 17-29 stay free for ordinary additions. 30 is the TRAILER: it stays the highest
// field number, new ordinary fields must use numbers below it.
optional BlockTimings timings = 30;

message BlockTimings {
  google.protobuf.Timestamp started_at  = 1;  // tracer: block execution start (OnBlockStart)
  google.protobuf.Timestamp emitted_at  = 2;  // tracer: start of render, before marshal
  google.protobuf.Timestamp received_at = 3;  // reader ONLY: set when the full block is received
}
```

- Partial (flash) blocks use `partial_index` / `last_partial`; the `+1000` header hack is gone
  for 4.0.
- No ordering precondition. The reader's decoder visits every field and records the byte
  range of field 30 wherever it is; storing writes the buffer in one or two segments skipping
  that range (no re-marshal, no copy). Canonical ascending order (the normal output of Go,
  vtproto and Buffa) just makes it a single slice.
- `received_at` is never on the tracer wire. The reader stamps it on every block it decodes
  (its own clock, once the full block is received), so it is fed fresh per block and per
  reader. It travels only on the live path next to the other timings (field 30 is stripped
  before one-block storage), so downstream hops can compute reader-relative latency.
- Before storing one-block files the reader **removes field 30** (files stay byte-stable
  across redundant readers/nodes). They travel only on the live path (relayer, firehose,
  substreams). Test mode ignores them.
- Missing timing fields are fine: the reader skips latency metrics for that block.
- Block type = `payload.type_url`; a change of type mid-stream is logged at error level (once per change).

## 4. Block framing

### 4.1 `BASE64` encoding (text, line oriented)
```
FIRE BLOCK <envelope_len> <base64(envelope)>\n
```
- `envelope_len` = decimal byte length of the envelope **after decompression**. The reader
  allocates exactly one buffer of that size, decodes straight into it (no pieces, no final
  copy), and fails if the decoded size differs.
- With compression != NONE: `base64(compress(envelope))`, `envelope_len` stays the
  uncompressed length.
- No per-line integrity check (as today); the length check is the guard.

### 4.2 `BINARY` encoding (FD only)
Big endian, one frame per block:
```
magic u32 = 0x46424C4B ("FBLK") | flags u8 | wire_len u32 | envelope_len u32 | wire bytes | crc32c u32 (omitted when checksum = NONE_CHECKSUM)
```
- `flags` bit0 = payload compressed (tracer may send small blocks uncompressed even when
  INIT declares a codec). Other bits reserved, must be 0.
- `crc32c` covers the wire bytes and is on by default (hardware CRC, ~0.1 ms / 2 MB); it can
  be turned off through `features.checksum` (for example benchmarks). Bad magic, length or
  crc is fatal (no resync in v1). Allowed on a shared stdout too: bytes between frames are
  treated as text log lines, a frame corrupted by interleaving fails its magic/length/crc.
- Blocks up to 2 GiB - 1 (existing `dgrpc.MaxResponseSize` bound).

### 4.3 Compression
Declared per stream, applied per block, off by default. Codecs: `ZSTD` and `S2`
(snappy-compatible, klauspost). Measured on a real 2.3 MB Solana block (M4, 1 thread):

| Codec | Compress | Decompress | Ratio |
|---|---|---|---|
| S2 | 1.0 ms (2.3 GB/s) | 0.35 ms | 4.0 |
| S2 better | 2.0 ms (1.2 GB/s) | | 5.1 |
| zstd fastest | 2.4 ms (0.96 GB/s) | 0.39 ms | 5.4 |

S2 compresses 2.4x faster than zstd-fastest for 74% of its ratio. On a same-host pipe it is
still a net loss (1 ms compress vs 0.4 ms transfer); it pays when the link is slower than
about 1.7 GB/s (~14 Gbit/s), i.e. remote tracers or any network link up to 10 GbE.
First reader implementation supports only `NONE` and fails on the others. Rust S2 support is
out of scope for now.

## 5. Reader behaviour (summary)
- Decode envelope with a hand-written zero-copy `protowire` decoder in `bstream`
  (payload aliases the receive buffer; 0.4 µs and 352 B vs 190 µs / 2.3 MB for
  `proto.Unmarshal` on a 2.3 MB block). Test: equals `proto.Unmarshal`, plus a descriptor walk
  failing when a `Block` field has no decode case.
- Store = dbin header + length + envelope bytes minus the timing tail, written directly
  from the receive buffer (optionally streamed to a temp file while receiving, renamed on
  success). Partial blocks are never stored.
- `ClampLibNum`, finality tweak, head updater unchanged.
- Reuse (to measure, not verified): the same zero-copy and a header-only variant
  (`BlockMeta`-style, payload skipped without allocating) are candidates for the relayer's
  source, the merger reading one-block files, and firehose reading merged files, which
  today decode a full `Block` to read its header or to pass its bytes through.

## 6. Tracer behaviour (summary)
- Go and Rust tracers, config opt-in (default stays 3.1 until the fleet's readers are 4.0).
- Rust: ENCODE only matters (no Rust decode needed). Use Buffa (buffa 0.9: editions,
  proto3 JSON via serde) to encode `ProtocolInit` and the envelope. Spike needed to confirm a
  pre-encoded chain block can be embedded in the envelope without a copy.
- Render: `SizeVT()`, envelope prefix, chain block marshaled after it in one buffer, one
  base64 pass; later optional chunked/streamed render overlapping marshal with the pipe.
- Async flush (independent of 4.0, the main fix for node stall): the node's execution
  goroutine hands the finished block to one worker (render + write(2)) and continues with the
  next block, order preserved. The queue is bounded in BYTES (not block count: 10 blocks of
  100 MB is 1 GB), the node waits when full. Cons: blocks held in memory until written,
  blocks done but unwritten are lost if the node crashes, write errors happen in the worker
  and must still stop the node.

## 7. Decisions taken

1. Envelope trailer: `optional BlockTimings timings = 30` (started/emitted/received inside),
   17-29 kept free for ordinary fields. (No objection raised.)
2. BINARY allowed on any channel including a shared stdout; the operator keeps logs off it
   (as is already the case today). Bytes between frames are text log lines, corruption inside a
   frame is fatal.
3. `envelope_len` stays in the text line, mandatory. It cannot be derived in advance:
   the decoded size is exact from the base64 text, but only once the whole line has arrived,
   which is too late to decode into one exactly sized buffer or to write the dbin length
   prefix while streaming. Cost nil on the tracer side.
4. First reader implementation supports compression `NONE` only (ZSTD/S2 in the schema).
5. Binary frame: crc32c on by default and switchable off via `features.checksum`; no resync
   (fatal); big-endian, u32 lengths, 1 flags byte.
6. INIT split into strict `features` and lenient `info`.
7. Trailer strip: decoder always records field 30's byte range; one slice when it is last
   (canonical order, the normal case), two segments otherwise. No ordering rule, no re-marshal.
8. Rust: encode only, Buffa; no Rust decode, no Rust S2.
