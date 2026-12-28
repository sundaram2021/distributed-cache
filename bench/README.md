# Cache benchmarks

[Overview](../README.md) · [Raw data](results.jsonl) · [Runner](run.py) · [RESP client](load/main.go)

The same client sent binary RESP2 commands to the [previous build](https://github.com/sundaram2021/distributed-cache/commit/2ffdad925487db169db7ffba6746f0c07716e760), this build and Redis 8.0.2. Raft has its own comparison because it persists a replicated log and checks a majority.

## Standalone results

Each cell is the median of three runs. Rates count individual commands. Latency is **milliseconds for the entire pipeline** from socket write through validation of the last reply. At depth 1 this is the latency of one command. Peak RSS is the Linux server process high-water mark in MiB, including startup and preloading.

| Workload | Server | Commands/s | p50 ms | p99 ms | Peak MiB |
| --- | --- | ---: | ---: | ---: | ---: |
| GET | Previous | 180,212 | 36.02 | 223.21 | 27.0 |
| GET | Distributed Cache | 583,441 | 10.94 | 71.82 | 26.6 |
| GET | Redis 8.0.2 | 1,078,596 | 6.25 | 19.33 | 10.1 |
| SET | Previous | 82,555 | 91.80 | 216.37 | 26.4 |
| SET | Distributed Cache | 406,386 | 19.10 | 60.32 | 26.5 |
| SET | Redis 8.0.2 | 1,221,161 | 5.91 | 13.62 | 9.1 |
| 90% GET, 10% SET | Previous | 140,366 | 47.77 | 212.43 | 26.4 |
| 90% GET, 10% SET | Distributed Cache | 580,445 | 11.94 | 56.46 | 26.2 |
| 90% GET, 10% SET | Redis 8.0.2 | 1,023,804 | 6.06 | 17.52 | 10.1 |
| 90% GET, no pipeline | Previous | 95,696 | 0.75 | 7.16 | 26.5 |
| 90% GET, no pipeline | Distributed Cache | 119,372 | 0.53 | 7.54 | 23.0 |
| 90% GET, no pipeline | Redis 8.0.2 | 105,776 | 1.08 | 4.26 | 9.2 |
| 90% GET, 4 KiB values | Previous | 45,453 | 32.60 | 164.32 | 99.0 |
| 90% GET, 4 KiB values | Distributed Cache | 245,351 | 6.09 | 38.01 | 91.7 |
| 90% GET, 4 KiB values | Redis 8.0.2 | 221,705 | 6.48 | 33.85 | 80.2 |
| SET then DEL, unique keys | Distributed Cache | 633,531 | 10.13 | 47.75 | 17.1 |
| SET then DEL, unique keys | Redis 8.0.2 | 1,367,396 | 5.46 | 18.41 | 7.2 |

The current build led on throughput for unpipelined mixed traffic and 4 KiB values. Redis had lower p99 latency in both cases and used less peak memory across all six workloads. See the [unique-key retest](#unique-key-retest) for a completed comparison with the previous build.

### Larger burst

One additional run sent **8,388,608 commands per server** with 128 clients and 128 commands per pipeline. This allows up to 16,384 outstanding commands. The workload used 90% GETs and 128-byte values. Both servers returned the expected replies.

| Server | Commands/s | Pipeline p99 ms | Peak MiB |
| --- | ---: | ---: | ---: |
| Distributed Cache | 449,609 | 120.05 | 26.2 |
| Redis 8.0.2 | 1,225,078 | 39.73 | 10.7 |

## Unique-key retest

Each run created and deleted **524,288 distinct keys**. The client checked every SET and DEL reply. The previous build retained a revision for every deleted key and exhausted its 64 MiB metadata budget in all three [original runs](results.jsonl). Those partial runs have no valid throughput score.

The [current build](https://github.com/sundaram2021/distributed-cache/commit/41d0d1344405597a79987c777ef5b1eba120b7a6) frees that metadata in standalone memory-only mode. It completed three more runs at the default 64 MiB. For a full comparison with the old build, we also ran both Go binaries at **128 MiB**. This setting limits revision metadata, not total process memory. Redis ran unchanged in each series.

| Series | Server | Commands/s | Pipeline p99 ms | Peak MiB |
| --- | --- | ---: | ---: | ---: |
| Default, 64 MiB | Distributed Cache | 365,519 | 94.04 | 17.4 |
| Default, 64 MiB | Redis 8.0.2 | 828,896 | 41.99 | 7.2 |
| Comparison, 128 MiB | Previous | 75,152 | 288.50 | 165.6 |
| Comparison, 128 MiB | Distributed Cache | 300,291 | 111.64 | 17.4 |
| Comparison, 128 MiB | Redis 8.0.2 | 536,869 | 82.41 | 7.3 |

Each row is the median of three completed runs. Throughput varied across sessions, including for Redis. Compare servers within a series. The [main table](../README.md#performance) uses the original six-workload run. [All 15 retest runs](churn.jsonl) are recorded separately.

## Three-node Raft

Three independent processes ran on one host. Each voter used a fresh directory. The client connected to the elected leader with 64 connections and one command in flight per connection. GETs checked a majority. SETs waited for log commitment and local application. Each run preloaded 256 keys. The following medians cover 16,384 GETs or 8,192 SETs per run.

| Operation | Previous ops/s | Current ops/s | Speedup | Previous p99 ms | Current p99 ms |
| --- | ---: | ---: | ---: | ---: | ---: |
| Raft GET | 7,214 | 36,210 | 5.02× | 22.74 | 5.53 |
| Raft SET | 1,414 | 7,426 | 5.25× | 120.56 | 36.87 |

## How the tests ran

- **Host** — Linux x86-64, Intel Xeon Platinum 8573C, 9 visible logical CPUs, about 9.7 GiB of RAM. Go 1.24.6, Redis 8.0.2 with jemalloc 5.3.0. All traffic used loopback TCP. Servers and the load generator shared the host.
- **Setup** — Fresh processes per run, rotating server order across rounds. The standalone comparison disabled persistence on both servers and disabled cache compression. The cache rate limit was raised to 100,000,000 commands/s for testing. The shipping default is 1,000/s. No client authentication or TLS on loopback. Raft used a separate peer token.
- **Workload** — 128 clients with pipelines of 64 commands. Each run issued 1,048,576 commands over 8,192 preloaded keys and 128-byte values. The single-command case issued 131,072 commands at depth 1. The 4 KiB case issued 262,144 at depth 16. Churn started empty and created then deleted 524,288 distinct keys.
- **Checks** — Deterministic per-client key selection. GETs check the exact bytes. SETs rewrite the deterministic value for their key and require `+OK`. Each DEL must remove one key. A mismatch or connection error aborts the run. Seeding and initial PINGs are outside the timer.
- **Scope** — This closed-loop test includes client work and scheduling delays. Some rounds lasted under a second. Compare the individual runs before sizing a deployment. WAN latency, long-term disk growth, replica-mode repair and failover during saturation need separate measurements.

## Reproduce

From the repository root, install Go, Python 3 and Redis Server. The runner uses only the Python standard library. It builds both Go executables, selects free loopback ports and removes the temporary server directories on exit.

```sh
redis-server --version
python3 bench/run.py --rounds 3 > runs.jsonl
python3 bench/run.py --case sustained --rounds 1 >> runs.jsonl
```

To include the previous version, build it outside your checkout and pass its binary to the runner.

```sh
before=$(mktemp -d)
git archive 2ffdad925487db169db7ffba6746f0c07716e760 | tar -x -C "$before"
(cd "$before" && go build -buildvcs=false -o cache ./cmd)
python3 bench/run.py --baseline "$before/cache" --rounds 3 > comparison.jsonl
```

To rerun just the unique-key test, use the two commands below. When you supply `--baseline`, the runner gives both Go builds 128 MiB for this workload only. The server default remains 64 MiB. An unexpected reply stops the run.

```sh
python3 bench/run.py --case churn --rounds 3
python3 bench/run.py --case churn --baseline "$before/cache" --rounds 3
```

To test a different revision limit, add `--churn-budget-mib N`. To reproduce the original write rejection, use `--churn-budget-mib 64` with the previous build.
