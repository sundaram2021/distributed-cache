# Distributed Cache

[![CI](https://github.com/sundaram2021/distributed-cache/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/sundaram2021/distributed-cache/actions/workflows/ci.yml) [![Go](https://img.shields.io/badge/Go-1.24.3%2B-00ADD8?logo=go&logoColor=white)](go.mod)

A Go cache with an HTTP API, a Redis-compatible command subset and two replication models. Run a single binary for a local cache, choose replica thresholds per request or use Raft for leader-ordered writes and automatic elections.

[Quick start](#quick-start) · [Failover demo](#watch-a-leader-fail) · [Raft guide](RAFT.md) · [Operations](OPERATIONS.md) · [Collection commands](STRUCTURES.md)

## Quick start

Install Go 1.24.3 or later. The server binds to loopback by default. Start with a disposable directory and an optional RESP listener.

```sh
git clone https://github.com/sundaram2021/distributed-cache.git
cd distributed-cache
go build -o cache-server ./cmd
./cache-server -port 127.0.0.1:18080 -resp 127.0.0.1:16379 -wal-dir ./data/one
```

In another terminal, write through HTTP and read through either protocol.

```sh
curl -fsS http://127.0.0.1:18080/readyz
curl -fsS http://127.0.0.1:18080/set -H 'Content-Type: application/json' \
  -d '{"key":"color","value":"indigo","ttl":120}'
curl -fsS 'http://127.0.0.1:18080/get?key=color'
redis-cli -p 16379 GET color
```

Expect `{"value":"indigo"}` from HTTP and `indigo` from the optional Redis client. Restart the same server within two minutes to verify recovery. The expiry stays tied to the original write.

## Watch a leader fail

From the repository root, run

```sh
go run ./cmd/demo
```

Open [Raft Lab](http://127.0.0.1:7070) and wait for all three nodes to agree on a leader. Click **Test failover**. The demo writes through a follower, kills the leader, waits for the election, checks the saved value and restarts the stopped voter. Watch its applied index catch up.

For manual control, write a value in **Key inspector**, click **Stop leader**, then read it back after the election. Click a RESP port to copy a `redis-cli` command for that node. Try `INCR visits` or the [leaderboard example](STRUCTURES.md#a-five-minute-demo). The HTTP inspector reads strings.

The demo uses temporary directories, loopback listeners and a generated peer token. It requires no external database or client password. Ctrl+C stops the children and clears the disposable cluster. Use `go run ./cmd/demo -port 0` to choose an available port.

## Choosing a deployment

| Mode | Choose it for | Failure behavior |
| --- | --- | --- |
| [Standalone](#quick-start) | Local reads, optional write-ahead log and configurable eviction | Service pauses during restart. Persistent keys replay from the log. |
| [Replica](OPERATIONS.md#watch-a-replica-catch-up) | Per-request `ONE`, `QUORUM` or `ALL` thresholds and read repair | Local reads can continue through network outages. Concurrent coordinators can overwrite each other. |
| [Raft](RAFT.md) | Ordered single-key updates, majority-checked reads and online voter replacement | Three voters tolerate one outage. A minority refuses data operations. |

For a live Raft replacement, [join a nonvoter, verify catch-up, promote it and retire the old voter](RAFT.md#replace-a-voter-online). Changes require a surviving majority, preconfigured origins and a dedicated administrator token.

## API and compatibility

| Operation | HTTP | RESP |
| --- | --- | --- |
| Write | `POST /set` with string `key` and `value`, optional `ttl` in seconds | `SET color indigo EX 120` |
| Read | `GET /get?key=color` returns JSON or 404 | `GET color` |
| Delete | `DELETE /delete?key=color` or `POST /delete` with a JSON key | `DEL color` |
| Inspect | `GET /health`, `/cluster/status`, `/metrics` | `PING`, `TTL color`, `TYPE color` |

HTTP writes default to one hour. RESP `SET` defaults to a persistent value. Use RESP for binary values, [hashes, sets, lists and sorted sets](STRUCTURES.md). Keys are limited to 64 KiB and values to 8 MiB. Multi-key operations run one key at a time. Check the [command matrix](OPERATIONS.md#redis-client-compatibility) before switching clients. Transactions, scripting, pub/sub and Redis Cluster routing are unsupported.

## Deploying safely

- [Configure TLS and distinct tokens](OPERATIONS.md#authentication-and-tls) before remote access. The server refuses unauthenticated or plaintext non-loopback listeners.
- Use [encrypted WALs](OPERATIONS.md#protect-and-restore-a-write-ahead-log) for standalone and replica recovery. Protect Raft logs and snapshots with encrypted storage.
- Route traffic using `/readyz` and monitor `/livez` independently. [Check limits and failure responses](OPERATIONS.md#health-and-troubleshooting) before retrying writes. A timeout can leave the outcome unknown.
- Treat the cache as rebuildable. Test restart, failover and recovery with your expected working set on isolated infrastructure before rollout.

## Development

```sh
go mod verify
go vet ./...
go build ./...
go test -race -count=1 ./...
```

The [demo tests](cmd/demo/main_test.go) start real processes. The [membership suite](src/raft_membership_test.go) exercises voter replacement and unsafe configuration changes. [Storage tests](src/operations_test.go) check encrypted recovery, wrong keys, corruption, eviction and readiness.

## Contributing

[Report a bug](https://github.com/sundaram2021/distributed-cache/issues) with the Go version, deployment mode, a minimal reproduction and redacted logs. For patches, add a regression test, run `gofmt` on changed Go files, run the checks above and update the relevant protocol or operations guide. Keep credentials and customer data out of fixtures.
