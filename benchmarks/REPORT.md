# Reader pipeline latency for big-payload chains (Base, Solana, ...)

Status: research only, no production code changed. Benchmarks live in this package
(`benchmarks/`) and next to the code they measure (`node-manager/consoleline`,
`node-manager/mindreader`); all are skipped unless their input/env var is set, so
`go test ./...` stays fast (see section 7). The frozen protocol 4.0 spec is `plans/latency/PROTOCOL_4_0.md`
(section 5 summarizes it).

Scope: chains with large per-block payloads and low block time. Real samples used: Solana head block (slot 481871000, 636 trx, **2.34 MB protobuf**, ~3.1 MB base64 line, 400 ms slots so ~2.5 blocks/s) and Base head
block #70384633 (41 trx, 337 calls): **350 KB protobuf, 467 KB `FIRE BLOCK` line**. Larger sizes
(2, 8, 32, 100 MB) are synthetic random payloads standing in for Solana-class blocks (real Solana
and Base samples are used where noted; the reader treats the payload as opaque, so only size matters
for every stage except tracer marshaling and zstd).

## 1. TL;DR

- **Reader critical path is fixed cost + ~0.8 ms per MB**, entirely single-copy-bound memory
  and page-cache work: Base real block 1.3 ms p50 / 4-7 ms p99; 8 MB 7.5 ms; 32 MB 26 ms;
  100 MB 80 ms p50 / 186 ms p99 (write(2) of the line by the node -> block stored locally).
- The **biggest single slice is the local store write** (60% of the path above 8 MB, 75% for
  Base-size blocks because of fixed per-file cost) and it happens **before** the block is
  pushed to the relayer. Pushing first removes it from live latency.
- Idea C (tracer emits bstream.Block) and D (faster transport) are not justified:
  `ReadBlock` is 0.4 µs; a pipe moves ~7 GB/s.
- Protocol 4.0 (no base64) is now **plausible but second tier**: ~15-20% of the path at 100 MB,
  ~5% at Base size, at the highest cost.
- The upload barrier (F) is a real bug independent of block size.

## 2. Measurements

Apple M4 Max (native) and linux/arm64 in a Docker VM (10 vCPU), plus one x86_64 server (2.6).
Server CPUs may be 1.5-3x slower. Page cache only, no real disk except in 2.6. Numbers move
~30% run to run (rerun spot checks agree within that).

### 2.1 End to end, one block through the reader, idle (no queueing)

`TestE2EReaderLatency`: node write(2) of the whole line to an OS pipe -> 32 KiB reads into
`Splitter` -> `consoleLines` channel -> `ConsoleReader.ReadBlock` + `ClampLibNum` -> `blocks`
channel -> `Archiver.StoreBlock` (local dir). Same goroutine layout as `MindReaderPlugin`.
p50 / p99, macOS native:

| Payload | write -> split done | split -> ReadBlock | ReadBlock -> stored | TOTAL |
|---|---|---|---|---|
| 342 KB (real Base) | 0.31 / 1.6 ms | 0.02 ms | 1.0 / 6.3 ms | **1.4 / 7.0 ms** |
| 2.28 MB (real Solana slot 481871000, 636 trx, 3.1 MB line, zstd 6:1) | 0.76 / 1.2 ms | 0.01 ms | 1.0 / 2.5 ms | **1.8 / 3.7 ms** |
| 400 real Solana mainnet blocks (avg 2.0 MB, range 1.0-4.3 MB, p99 3.8 MB) | 0.66 / 1.4 ms | 0.01 ms | 1.0 / 3.9 ms | **1.7 / 4.9 ms (max 5.9)** |
| 2 MB | 1.2 / 3.6 | 0.02 | 1.8 / 4.9 | 3.2 / 8.5 |
| 8 MB | 3.4 / 6.4 | 0.01 | 3.7 / 14 | 7.5 / 18 |
| 32 MB | 10 / 13 | 0.01 | 15 / 20 | 26 / 31 |
| 100 MB | 31 / 110 | 0.02 | 48 / 77 | **80 / 186** |

Notes: `write -> split` is pipe transfer overlapped with streaming base64 decode, so it is
already close to the transfer time (line = 4/3 of payload). It does not include tracer
render time (below). `ReadBlock -> stored` is almost all `StoreBlock`; the stage hop is ~µs.

### 2.2 Per-stage microbenchmarks

| Stage | 350 KB | 8-16 MB | 100 MB | Notes |
|---|---|---|---|---|
| Tracer render (vtproto marshal + base64 into reused buffer), real Base block | **0.064 ms** (467 KB line = 7 GB/s) | ~2-3 ms | ~20-25 ms | synthetic deep-ish blocks measured 5.8-7.8 GB/s of line. Done **before** the first byte is written (marshal needs the whole block, base64 needs the marshaled bytes). |
| OS pipe transfer alone | 0.07 ms | 1.1-1.4 ms | 15 ms | ~6.7-7.4 GB/s; 1 MiB reads == 32 KiB; F_SETPIPE_SZ 1 MiB slower (4.4 GB/s) |
| Unix socket / TCP loopback | | | 12 ms | 1.0-1.3x pipe on Linux |
| Splitter alone | 0.05 ms | 2.2 ms | 15 ms | 8-10 GB/s of line, ~2x the bare base64 decode |
| ReadBlock + ClampLibNum | 0.0004 ms | same | same | O(1), wraps bytes in `anypb.Any` |
| StoreBlock current | 0.40 ms | 2.5 ms | 29-59 ms | M4: 0.9-3.6 GB/s; Linux VM 58 ms @100 MB |
| StoreBlock direct (see 3.2) | 0.20 ms | 1.5 ms | 21 ms | 1.35-2x faster |
| PushBlock | µs | µs | µs | non-blocking channel send per subscriber; marshal + gRPC send is in the subscriber's goroutine. A subscriber whose channel is full is **closed** (`SubscriptionsClosedFull`). |
| Upload per file (zstd to local dir) | | 3.3 ms | | off the critical path |

### 2.3 Ceilings

Stage groups: A = os/exec copy + splitter, B = readOneMessage, C = consumeReadFlow (store +
callback + push). Rates for a reader pipelined across A/B/C (blocks/s) vs needed:

| Block | A | C (store) | Pipelined max | Serial max | At 10 blocks/s | At 2.5 blocks/s (Solana-like 400 ms) |
|---|---|---|---|---|---|---|
| 350 KB | 0.1 ms | 0.4 ms | >2000/s | ~1500/s | idle | idle |
| 32 MB | 12 ms | 15-20 ms | ~50/s | ~30/s | ok (30% duty) | ok |
| 100 MB | 37 ms | 48-59 ms | ~17-20/s | ~10/s | **at the limit when serial** (~100% duty), C first | 25% duty |

First ceiling is always the store (disk bandwidth: page cache numbers here; a cloud disk
under sustained 1 GB/s will be far below), second is stage A (~3.5 GB/s of line on one core).

### 2.4 Upload pass (`TestUploadPassSlowObject`)

One slow object (5 s) in a pass makes a 20 ms file written during that pass wait **4.8 s**.
Prod per-file timeout is 3 min. Each pass also walks the whole local dir every 500 ms.
Affects merger/one-block availability, not relayer live latency.

### 2.5 Existing metric trap

`readOneMessage` starts its timer, then `ReadBlock` blocks on `consoleLines` for the next
block: `read_block_avg_5m` in the 30 s "mindreader stats" log is ~ inter-block arrival time
when keeping up. Other samples (`store_block`, `on_block_written`, `push_block`,
`head_updater`) are true costs.

### 2.6 Measured on a server-class Linux host (48 vCPU x86_64, ext4 on NVMe)

Same binaries, same 400 real Solana blocks (avg 2.0 MB, max 4.3 MB), local store on the NVMe volume:

| | p50 | p99 | max |
|---|---|---|---|
| write -> split done | 0.67 ms | 1.74 ms | 2.1 ms |
| ReadBlock | 0.01 ms | 0.03 ms | 0.04 ms |
| ReadBlock -> stored | 0.99 ms | 2.29 ms | 2.5 ms |
| **TOTAL write -> stored** | **1.68 ms** | **4.0 ms** | **4.5 ms** |

Raw disk: 1 GiB write 3.8 GB/s (page cache), 2.4 GB/s with fsync. StoreBlock 2.3 MB 1.75 ms,
100 MB 51-63 ms (1.7-2.1 GB/s). Pipe 6.8-8.1 GB/s, pipe -> splitter 3.0-3.7 GB/s, splitter alone
10-14 GB/s up to 16 MB. Upload barrier reproduced (4.86 s wait for a 20 ms file).
Conclusion: server-class host == laptop numbers; **disk is not the limit** and the reader adds
< 5 ms at Solana block sizes. Direct StoreBlock helps small blocks (350 KB: 0.28 -> 0.13 ms)
but is **no gain at >= 8 MB on that host** (51 vs 50 ms @100 MB), so it is demoted.
Remaining latency for these chains is outside this reader path (node/plugin block assembly,
relayer, network, merger/one-block upload).

### 2.7 Compression experiment

Input: real serialized blocks, 1 thread, Apple M4 Max (native). Solana block = 2.3 MB
(636 trx), Base block = 350 KB (41 trx). Ratio = original / compressed. Speeds are
uncompressed MB/s; noise is ~10-20% run to run.

Solana block, 2.3 MB:

| Codec | Ratio | Compress | Decompress |
|---|---|---|---|
| s2 | 4.0 | 1.1 ms (2.0-2.3 GB/s) | 0.44 ms (5.3 GB/s) |
| s2-better | 5.1 | 2.3 ms (1.0-1.2 GB/s) | 0.45 ms (5.2 GB/s) |
| lz4 (block) | 3.2 | 2.8 ms (0.84 GB/s) | 0.27 ms (8.6 GB/s) |
| zstd fastest | 5.4 | 2.5 ms (0.9-0.95 GB/s) | 0.44-0.50 ms (4.6-5.3 GB/s) |
| zstd default | 6.0 | 3.3 ms (0.71 GB/s) | 0.47 ms (5.0 GB/s) |

Base block, 350 KB:

| Codec | Ratio | Compress | Decompress |
|---|---|---|---|
| s2 | 4.8 | 0.11 ms (3.3 GB/s) | 0.05 ms (7.5 GB/s) |
| s2-better | 5.0 | 0.28 ms (1.3 GB/s) | 0.05 ms (7.2 GB/s) |
| lz4 (block) | 4.6 | 0.23 ms (1.5 GB/s) | 0.04 ms (9.7 GB/s) |
| zstd fastest | 5.7 | 0.37-0.42 ms (0.84-0.96 GB/s) | 0.10 ms (3.3-3.6 GB/s) |
| zstd default | 6.0 | 0.58 ms (0.61 GB/s) | 0.12 ms (3.0 GB/s) |

Takeaways:

- s2 compresses ~2.3x faster than zstd-fastest for ~75% of its ratio on Solana (4.0 vs 5.4).
- lz4 is dominated by s2 (worse ratio, slower compression on Solana).
- Decompression is never the bottleneck (< 0.5 ms at 2.3 MB).
- On a same-host pipe (~7 GB/s, 0.3-0.4 ms for 2.3 MB) compression is a net loss; it only
  pays when the link is slower than ~1.7 GB/s (remote tracers, up to 10 GbE).
- Hence protocol 4.0 declares `ZSTD` and `S2` but the first reader implementation supports
  only `NONE`.

## 3. Ideas, for large payloads

Gains below are on the node-write -> relayer-push path unless stated.

### 3.1 Byte-bound the queues + per-block timeline metrics (do first)
`consoleLines` is 10 000 *items*; at 100 MB that is 1 TB, so a slow stage shows as RSS growth
and lag, never as node backpressure. Add queue bytes + queue age and a per-block
splitter-arrival -> read -> stored -> pushed timeline, fix `read_block_avg`. Small, core only.

### 3.2 Push to the relayer before the local store; make StoreBlock cheaper (E)
- Push first (ordered async writer, byte-bounded queue, `onBlockWritten` semantic kept):
  removes ~60% of the reader path above 8 MB (48 of 80 ms @100 MB, 15 of 26 ms @32 MB) and is
  the only protection against disk stalls reaching live latency. Small, core only. Risk: a
  relayer-visible block may not reach disk if the reader crashes in the window; the node
  re-emits after restart.
- StoreBlock itself: current = `proto.Marshal` (alloc + copy) + dbin via `io.Pipe` + goroutine
  + dstore temp file/mkdir/rename. Direct path (marshal into a reused buffer laid out as dbin,
  one write, rename) benchmarked 1.35-2x faster (0.40 -> 0.20 ms Base-size, 29 -> 21 ms
  @100 MB) and removes a block-sized allocation per block. Cost: bypasses the generic
  `dstore.WriteObject` for the local store; keep format byte-identical (test against
  `bstream.NewDBinBlockReader`).

### 3.3 Tracer side: async flush (A), and overlap render with write
- Async flush (`ConcurrentFlushQueue`, byte-bounded): frees the node execution goroutine
  from render + write. Per block: 0.06 ms Base, ~2-3 ms @8-16 MB, ~20-25 ms render + 15-50 ms
  pipe wait @100 MB. This is the **node-stall** win, the one that matters most on big
  blocks. Go + Rust tracers; flag first, default after soak.
- Chunked render+write: marshal is whole-block, but base64 + write can run in 1-4 MiB
  chunks so the reader decodes while the tracer encodes: saves ~encode time (~7 ms @100 MB),
  small. Only worth it with A not available.

### 3.4 Protocol 4.0 (binary framing, dedicated channel) (B)
Removes tracer base64 (~7 ms @100 MB), reader base64 decode (~8 ms) and 25% of pipe bytes
(~4 ms): ~15-20 ms of ~100 ms at 100 MB, ~5% (0.1 ms) for Base. Also fixes log
interleaving/corruption risk and enables byte-credit backpressure. Cost high: every tracer
(Go, Rust, monad, reth), firecore splitter/consolereader, firehose-ethereum console reader,
Battlefield, stdin mode; nodes and readers ship separately so readers must keep 3.x forever.
Do it **after** 3.1-3.3 if big-block chains still show A as the bottleneck. Design note in 5.

### 3.5 C, D, E2: reject
C: `ReadBlock` 0.4 µs (firecore and firehose-ethereum protocol-3 path only wrap bytes;
`firehose-near`/`firehose-aptos` codecs unmarshal protobuf, **not verified** to be on the
`FIRE BLOCK` path; firehose-solana has no console reader here). D: pipe 7 GB/s vs ~1 GB/s
worst case needed; socket ~1.3x; big pipe slower. E2 (decode worker pool): decode is
streamed and overlapped already.

### 3.6 Upload work queue (F)
Per-file workers, in-flight set, no per-pass barrier, shorter per-file timeout + retry,
oldest first. Same-fs rename only matters if the destination is local. Core only, small.

### 3.7 Smaller blocks (G)
All stages are linear in bytes; payload limits/dedupe is the highest-leverage long-term
lever for Solana-class blocks. Noted only.

## 4. Ranking for big-payload chains

| # | Item | Expected gain | Cost | Where |
|---|---|---|---|---|
| 0 | Byte-bounded queues + per-block timeline metrics | finds bottleneck, bounds RSS | S | core |
| 1 | Push before store (async ordered writer) | -60% reader latency >8 MB, immune to disk stalls | S | core |
| 2 | Tracer async flush, byte-bounded (+ Rust) | frees node goroutine (up to ~50-70 ms @100 MB) | S-M | tracers |
| 3 | Direct StoreBlock path | small blocks only (0.28 -> 0.13 ms), none >= 8 MB on server-class host | S | core (low priority) |
| 4 | Upload work queue | removes multi-second to 3 min one-block delay | S | core |
| 5 | Protocol 4.0 | ~15-20% @100 MB, ~5% Base | L, multi-repo | all |
| 6 | Payload limits/dedupe | linear in bytes | M | tracers |
| - | C, D, E2 | none | | |

## 5. Protocol 4.0 design note

- `FIRE INIT 4.0 <type> [node info]` on stdout (unchanged text grammar; old readers already
  fail loudly on unknown major).
- Channel chosen by the launcher: `FIREHOSE_BLOCK_FD=3` (`ExtraFiles`) or
  `FIREHOSE_BLOCK_SOCKET=<path>` (reader listens). Unset: tracer falls back to 3.x on stdout.
  stdout/stderr become pure logs. Not available for `reader-node-stdin` over plain pipes;
  keep 3.x there.
- Frame: `magic u32 | type u8 | header_len u16 | payload_len u64 | header | payload | crc32c u32`;
  header = existing 6/7 fields; payload raw chain block; crc detects truncation/interleave.
- Reader: new framer next to `Splitter` producing the same `consoleline.Block`, so
  `ConsoleReader`, mindreader, test mode, Battlefield see no change.
- Rollout: readers first, tracers opt-in, per-chain flip after all readers upgraded, 3.x kept.

## 6. Production, read-only checks

```bash
# node blocked on its stdout pipe?  (pipe_write => reader/pipe is the limit)
for t in /proc/$(pgrep -o <node-binary>)/task/*; do echo "$(cat $t/comm) $(cat $t/wchan)"; done | sort | uniq -c | sort -rn | head
iostat -x 1 10                      # device of <working-dir>/uploadable-oneblock: w_await, %util, wMB/s
ls <working-dir>/uploadable-oneblock | wc -l
pidstat -u -r 1 10 -p $(pgrep -o fireeth),$(pgrep -o <node-binary>)
grep "mindreader stats" <reader log> | tail -50   # trust store_block/push_block/channel_len, NOT read_block_avg_5m
# metrics: OneBlockUploadPendingFiles, OneBlockUploadOldestPendingSeconds, MaxReadBlockSize
```

## 7. Reproduce

Benchmarks in this package:

| Benchmark | Needs | Measures |
|---|---|---|
| `TestE2EReaderLatency` | `BENCH_E2E=1`; optional `BENCH_BLOCK_PB=<block.pb>` or `BENCH_DBIN_ZST=<blocks.dbin.zst>` | write(2) to pipe -> splitter -> ReadBlock -> StoreBlock, per-stage p50/p99. `BENCH_PIPE_SIZE` sets F_SETPIPE_SZ (Linux) |
| `BenchmarkReadBlock` | nothing | `ConsoleReader.ReadBlock` + `ClampLibNum`, O(1) in payload size |
| `BenchmarkEnvelopeUnmarshal` | nothing | copying vs zero-copy envelope decode |
| `BenchmarkCompress` | `/tmp/solana_head.pb`, `/tmp/base_head.pb` (serialized blocks) | zstd / s2 / lz4 compress and decompress |

Commands:

```bash
go test ./node-manager/consoleline -run xxx -bench 'Splitter|Base64|Transport|PipeToSplitter' -benchtime 10x
go test ./benchmarks -run xxx -bench 'ReadBlock|Envelope|Compress' -benchtime 20x   # Compress needs /tmp/{solana,base}_head.pb; see 2.7
go test ./node-manager/mindreader -run xxx -bench 'StoreBlock|PushLocalFile' -benchtime 10x
go test ./node-manager/mindreader -run TestUploadPassSlowObject -v
BENCH_E2E=1 go test ./benchmarks -run TestE2EReaderLatency -v                         # synthetic sizes
BENCH_E2E=1 BENCH_BLOCK_PB=/tmp/base_head.pb go test ./benchmarks -run TestE2EReaderLatency -v   # real block
BENCH_E2E=1 BENCH_DBIN_ZST=/tmp/solana-mainnet.dbin.zst go test ./benchmarks -run TestE2EReaderLatency -v   # 400 real blocks
```

`/tmp/base_head.pb` = the Base JSON converted to protobuf bytes (via the Go tracer module's
`pbeth.Block`, temporary test, nothing left in that repo). Tracer render numbers use the same
temporary approach. Limitations: page cache, ARM, synthetic payloads above 350 KB, no real
Solana block, relayer-side gRPC send not measured, GC cost of block-sized allocations not
isolated.
