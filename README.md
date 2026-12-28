<h1 align="center">Distributed Cache</h1>

<p align="center">A Go cache with HTTP, a Redis-compatible command subset and automatic failover with Raft.</p>

<p align="center">
  <a href="https://github.com/sundaram2021/distributed-cache/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/sundaram2021/distributed-cache/actions/workflows/ci.yml/badge.svg?branch=main"></a>
  <a href="go.mod"><img alt="Go 1.24.3 or newer" src="https://img.shields.io/badge/Go-1.24.3%2B-087eaa?logo=go&logoColor=white"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> · <a href="#performance">Performance</a> · <a href="RAFT.md">Raft guide</a> · <a href="OPERATIONS.md">Operations</a> · <a href="STRUCTURES.md">Commands</a>
</p>

## Watch a leader fail

![Raft Lab writes a value, stops Node C, elects Node A and reads the value through Node B after recovery](docs/failover.gif)

Run the three-node demo with Go 1.24.3 or newer.

```sh
git clone https://github.com/sundaram2021/distributed-cache.git
cd distributed-cache
go run ./cmd/demo
```

Open [Raft Lab](http://127.0.0.1:7070) and click **Test failover**. The demo writes through a follower, kills the leader and checks the value after the election. The stopped node then rejoins from disk. Press Ctrl+C to remove the disposable cluster.

## Quick start

From the repository root, start a single node with a write-ahead log.

```sh
go run ./cmd -port 127.0.0.1:18080 -resp 127.0.0.1:16379 -wal-dir ./data/one
```

In another terminal, write through HTTP and read the same key through either protocol.

```sh
curl -fsS http://127.0.0.1:18080/set -H 'Content-Type: application/json' \
  -d '{"key":"color","value":"indigo","ttl":120}'
curl -fsS 'http://127.0.0.1:18080/get?key=color'
redis-cli -p 16379 GET color
```

Both reads return `indigo`. Restart within two minutes to check recovery. The original expiry still applies.

## Performance

Median commands per second over three local runs with 128 clients. Both standalone servers used in-memory storage. The first three rows used pipelines of 64 commands and 128-byte values. The benchmark raised the default 1,000 commands/s limit and disabled compression.

| Workload | [Previous build](https://github.com/sundaram2021/distributed-cache/commit/2ffdad925487db169db7ffba6746f0c07716e760) | Distributed Cache | Redis 8.0.2 |
| --- | ---: | ---: | ---: |
| GET | 180,212 | 583,441 | 1,078,596 |
| SET | 82,555 | 406,386 | 1,221,161 |
| 90% GET, 10% SET | 140,366 | 580,445 | 1,023,804 |
| 90% GET, no pipeline | 95,696 | 119,372 | 105,776 |
| 90% GET, 4 KiB values | 45,453 | 245,351 | 221,705 |
| SET then DEL, unique keys | Failed | 633,531 | 1,367,396 |

Redis led on the small pipelined workloads. Distributed Cache handled **4.14×** as many mixed commands per second as the previous build. It also completed all 524,288 create/delete pairs at **17.1 MiB** median peak RSS. The previous build hit the revision limit in every round. Redis used less peak memory in all six tests.

**Three-node Raft** used 64 clients, durable logs and a majority check. Reads rose from 7,214 to **36,210 ops/s** (5.02×). Writes rose from 1,414 to **7,426 ops/s** (5.25×).

[See latency, memory, test settings and reproduction steps](bench/README.md) · [Raw runs](bench/results.jsonl)

## Choose a mode

| Mode | Use it when | What to expect |
| --- | --- | --- |
| Standalone | One process is enough | Optional write-ahead log, expiry and eviction |
| [Replica](OPERATIONS.md#watch-a-replica-catch-up) | Each request needs its own read or write threshold | `ONE`, `QUORUM` or `ALL`, with repair after outages. Concurrent writers can overwrite each other. |
| [Raft](RAFT.md) | Counters and conditional writes need one order across nodes | Three voters tolerate one outage. A minority refuses reads and writes. |

Memory-only standalone nodes release metadata as keys leave the cache. Replicas and nodes with a write-ahead log keep older revisions in an encrypted temporary index. [Plan for disk growth](OPERATIONS.md#configuration-and-limits) when keys change frequently.

HTTP writes default to one hour. Redis `SET` defaults to no expiry. See the [compatibility table](OPERATIONS.md#redis-client-compatibility) for supported commands. Multi-key operations run one key at a time.

Before exposing a listener, [configure TLS and separate tokens](OPERATIONS.md#authentication-and-tls). Use `/readyz` for routing and `/metrics` for monitoring.

## Development

```sh
go mod verify
go vet ./...
go build ./...
go test -race -count=1 -p 2 ./...
```
