# Benchmarks

Reader pipeline latency experiments for big-payload chains. The analysis and ranking live in
[`plans/latency/REPORT.md`](../plans/latency/REPORT.md), the protocol design in
[`plans/latency/PROTOCOL_4_0.md`](../plans/latency/PROTOCOL_4_0.md). This package holds the
benchmarks that need the root package or several packages; stage benchmarks sit next to the
code they measure (`node-manager/consoleline`, `node-manager/mindreader`).

Everything here is skipped (or only logs a skip) unless its input is available, so
`go test ./...` stays fast.

| Benchmark | Needs | Measures |
|---|---|---|
| `TestE2EReaderLatency` | `BENCH_E2E=1`; optional `BENCH_BLOCK_PB=<block.pb>` or `BENCH_DBIN_ZST=<blocks.dbin.zst>` | write(2) to pipe -> splitter -> ReadBlock -> StoreBlock, per-stage p50/p99. `BENCH_PIPE_SIZE` sets F_SETPIPE_SZ (Linux) |
| `BenchmarkReadBlock` | nothing | `ConsoleReader.ReadBlock` + `ClampLibNum`, O(1) in payload size |
| `BenchmarkEnvelopeUnmarshal` | nothing | copying vs zero-copy envelope decode |
| `BenchmarkCompress` | `/tmp/solana_head.pb`, `/tmp/base_head.pb` (serialized blocks) | zstd / s2 / lz4 compress and decompress |

## Compression experiment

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

## Other results

See `plans/latency/REPORT.md` section 2 for the end-to-end, per-stage and server-class
measurements, and section 7 for the commands to reproduce them.
