![Distributed Cache. One Go binary for HTTP and Redis clients. A Raft leader replicates writes to two followers.](docs/cluster.svg)

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#raft-failover">Live demo</a> ·
  <a href="#performance">Benchmarks</a> ·
  <a href="OPERATIONS.md#redis-client-compatibility">Commands</a> ·
  <a href="OPERATIONS.md">Operations</a>
</p>

Start with one node, [choose how many replicas must reply](OPERATIONS.md#replica-read-and-write-consistency), or [use Raft](RAFT.md) for automatic failover.

## Quick start

With [Go 1.24.3+](go.mod), start a local server with HTTP and a Redis-compatible port.

```sh
git clone https://github.com/sundaram2021/distributed-cache.git
cd distributed-cache
go run ./cmd -resp 127.0.0.1:16379
```

In another terminal, write a key over HTTP. Both reads should return `indigo`.

```sh
curl -fsS http://127.0.0.1:8080/set \
  --json '{"key":"color","value":"indigo"}'
curl -fsS 'http://127.0.0.1:8080/get?key=color'
redis-cli -p 16379 GET color
```

Add [`-wal-dir ./data`](OPERATIONS.md#protect-and-restore-a-write-ahead-log) to recover keys after a restart. [Configure TLS and tokens](OPERATIONS.md#authentication-and-tls) before opening remote access.

## Raft failover

Run `go run ./cmd/demo` from the repository root. Open [Raft Lab](http://127.0.0.1:7070) and click **Test failover**.

<p align="center">
  <img src="docs/failover.gif" width="660" alt="Node C stops, Node A becomes leader, and Node B returns the saved value after the cluster recovers.">
</p>

The demo stops the leader, reads the saved value through a follower after the election, then restarts the old leader. Press Ctrl+C to remove the demo data.

## Performance

Median commands per second from three local runs with 128 clients. Both servers ran in memory. The cache rate limit was raised and compression was off.

| Workload | Distributed Cache | Redis 8.0.2 |
| --- | ---: | ---: |
| GET | 583,441 | **1,078,596** |
| SET | 406,386 | **1,221,161** |
| 90% reads, 10% writes | 580,445 | **1,023,804** |
| Mixed, no pipeline | **119,372** | 105,776 |
| Mixed, 4 KiB values | **245,351** | 221,705 |
| SET then DEL on unique keys | 633,531 | **1,367,396** |

Redis used less peak memory across all six workloads. In the separate **three-node Raft** test, the leader handled **36,210 reads/s** or **7,426 writes/s** with 64 clients.

[Latency & memory](bench/README.md) · [Key churn](bench/README.md#unique-key-retest) · [Reproduce](bench/README.md#reproduce)
