# Distributed Cache

A Go cache with an HTTP API, Redis-compatible clients and two ways to replicate data. Write a key through a follower, kill the leader and read the same key from the surviving majority. The browser demo starts three real processes on your machine.

[Run the demo](#watch-a-leader-fail) · [Operate a Raft cluster](RAFT.md) · [Redis collections](STRUCTURES.md) · [Authentication and TLS](#authentication-and-tls) · [Tests](#inspect-and-test)

## Watch a leader fail

Use Go 1.24.3 or newer. From the repository root, run

```sh
go run ./cmd/demo
```

Open [Raft Lab](http://127.0.0.1:7070) and wait for all three nodes to agree on a leader. Click **Test failover**. The demo writes through a follower, kills the leader, waits for the election, checks the saved value and restarts the stopped voter. Watch its applied index catch up.

For manual control, write a value in **Key inspector**, click **Stop leader**, then read it back after the election. Click a RESP port to copy a `redis-cli` command for that node. Try `INCR visits` or the [leaderboard example](STRUCTURES.md#a-five-minute-demo). The HTTP inspector reads strings.

The demo uses temporary directories, loopback listeners and a generated peer token. It requires no external database or client password. Ctrl+C stops the children and clears the disposable cluster. Use `go run ./cmd/demo -port 0` to choose an available port.

## Pick the consistency model

| Mode | Behavior | Tradeoff |
| --- | --- | --- |
| [Raft](RAFT.md) | A leader orders single-key mutations. Any voter can receive requests. Reads check majority contact. | A three-voter group tolerates one outage. A minority refuses data operations. |
| [Replica mode](#watch-a-replica-catch-up) | Choose `ONE`, `QUORUM` or `ALL` per request. Replicas compare versions and repair missed updates. | A node can keep serving local reads during an outage. Concurrent coordinators can overwrite one another. |
| [Standalone](#try-both-protocols) | One server with an optional checksummed write-ahead log. | Easy to run locally, without failover. |

Use `-raft-members` and `-raft-dir` for Raft, or `-peers` and `-wal-dir` for replica mode. Keep their storage separate. The examples below use loopback. Set distinct client and peer credentials and enable TLS before connecting across a private network. This is an experimental implementation with fixed membership.

## Try both protocols

Build the server and start it with a local log directory.

```sh
go build -o cache-server ./cmd
./cache-server -port 127.0.0.1:18080 -resp 127.0.0.1:16379 -wal-dir ./data/one
```

In another terminal, use curl and optionally `redis-cli`.

```sh
curl -i http://127.0.0.1:18080/set -H 'Content-Type: application/json' \
  -d '{"key":"color","value":"indigo","ttl":120}'
redis-cli -p 16379 GET color
redis-cli -p 16379 TTL color
redis-cli -p 16379 SET city Delhi
curl 'http://127.0.0.1:18080/get?key=city'
```

Expect `indigo`, a decreasing count of seconds, `OK`, and `{"value":"Delhi"}`. Stop the server with Ctrl+C and run the same command again. The city survives. The color expires 120 seconds after the original write, even if the server was offline.

- HTTP `POST /set` accepts a JSON string key and value. The optional `ttl` uses seconds and defaults to one hour.
- HTTP `GET /get?key=...` returns JSON or 404. Send `POST /delete` with `{"key":"city"}` to remove a key. The result reports whether it existed locally.
- RESP `SET` has no expiry by default. Add `EX` for seconds or `PX` for milliseconds. Use RESP for binary keys or values.

## Watch a replica catch up

Stop the single server. Run each command below in a separate terminal. Each node lists the other two HTTP addresses. Only the first node needs a RESP listener.

```sh
./cache-server -port 127.0.0.1:18080 -node-id a -wal-dir ./data/a \
  -peers http://127.0.0.1:18081,http://127.0.0.1:18082 \
  -resp 127.0.0.1:16379 -resp-consistency QUORUM -repair-interval 2s
```

```sh
./cache-server -port 127.0.0.1:18081 -node-id b -wal-dir ./data/b \
  -peers http://127.0.0.1:18080,http://127.0.0.1:18082 -repair-interval 2s
```

```sh
./cache-server -port 127.0.0.1:18082 -node-id c -wal-dir ./data/c \
  -peers http://127.0.0.1:18080,http://127.0.0.1:18081 -repair-interval 2s
```

Write a key to all three nodes.

```sh
curl -i http://127.0.0.1:18080/set -H 'X-Consistency-Level: ALL' \
  -H 'Content-Type: application/json' -d '{"key":"old","value":"remove me"}'
```

Expect HTTP 200. Stop node C, then issue two writes through A.

```sh
redis-cli -p 16379 SET new 'written during outage'
redis-cli -p 16379 DEL old
```

Expect `OK` and `1`. Restart C with the same command. After a few seconds, inspect its own storage with local reads.

```sh
curl -i -H 'X-Consistency-Level: ONE' 'http://127.0.0.1:18082/get?key=new'
curl -i -H 'X-Consistency-Level: ONE' 'http://127.0.0.1:18082/get?key=old'
```

Expect the new value and a 404 for the deleted key. The second result verifies that C removed the copy it recovered from its local log.

## Replica read and write consistency

In replica mode, set `X-Consistency-Level` per HTTP operation or `-resp-consistency` per RESP listener. Both default to `ONE`.

```sh
curl -i -H 'X-Consistency-Level: QUORUM' 'http://127.0.0.1:18080/get?key=new'
curl -i -H 'X-Consistency-Level: ALL' 'http://127.0.0.1:18080/get?key=new'
```

| Level | Required responses | 3 online | 2 online | 1 online |
| --- | --- | --- | --- | --- |
| `ONE` | Coordinator | 200 | 200 | 200 |
| `QUORUM` | More than half the configured nodes | 200 | 200 | 503 |
| `ALL` | Every configured node | 200 | 503 | 503 |

The table assumes three configured nodes, a reachable coordinator, a present key and successful storage on each online node. Unavailable nodes still count toward membership.

**Reads.** `ONE` reads local state. `QUORUM` and `ALL` query peers concurrently and choose the newest revision among the responses. A confirmed absence counts as a response. The server returns 404 for an absent, expired or deleted key, and 503 when too few nodes respond. A read updates stale local state before returning and attempts to repair older respondents, including missed deletes. A quorum read can miss a write that reached just one node.

**Writes.** An HTTP set can forward once according to a consistent hash ring. RESP writes and HTTP deletes coordinate locally. The coordinator sends to every peer.

**A failed write can leave copies behind.** HTTP 503 or a RESP write error means the requested result could not be confirmed. A partial write may spread during repair. Retrying a counter increment after a timeout can increment twice.

## Replica storage and repair

- **Recovery** · `-wal-dir` enables a per-node `cache.wal`. Each accepted mutation writes a checksummed frame and calls `fsync` before becoming visible locally. Restart replays revisions and absolute expiries. A truncated final frame is discarded. Damaged complete frames and unknown formats stop startup. The older experimental gob format cannot be opened.
- **Repair** · Every five seconds, peers compare keys and revisions in batches of 64. Only stale or missing records need a value transfer. Later revisions win. A node advances its timestamp past observed versions and breaks ties by node ID. Time synchronization matters. Use unique stable IDs. Set `-repair-interval 0` to disable periodic repair.
- **Compaction** · Before the next append after 10 MiB of log growth, the server rewrites the latest revision of each key and replaces the log. Configure the threshold with `-wal-compact-bytes` or use `0` to disable it. This bounds redundant history. Live keys and deletion markers still require space. The two-pass rewrite pauses writers and needs temporary disk space for the compacted log.
- **Ownership** · The operating system holds an exclusive lock on `cache.lock` until process exit. A second writer fails to start. Keep the lock file in place. Use a local filesystem with locking and atomic replacement support.
- **Limits** · Concurrent coordinators can overwrite one another. This system does not provide global transaction ordering. Eviction is local and a restart or read repair may restore evicted data. Revision metadata and tombstones are retained for every distinct key.

## Authentication and TLS

Use a certificate whose SAN covers the hostnames or IPs in the peer list. Supply a server certificate and private key together. This enables TLS on both listeners. The CA file controls verification of outgoing HTTPS peer calls. Keep the private key and token files outside the repository.

```sh
./cache-server -port 127.0.0.1:18443 -resp 127.0.0.1:16380 \
  -auth-token-file /run/secrets/cache-client \
  -peer-token-file /run/secrets/cache-peer \
  -tls-cert /run/secrets/server.crt -tls-key /run/secrets/server.key \
  -tls-ca /run/secrets/ca.crt
```

The client file contains one token. HTTP accepts `Authorization: Bearer <token>` or `X-API-Key` on all public routes, including diagnostics. RESP clients authenticate with `AUTH` or `HELLO ... AUTH`. For example, query the server without placing the token in command-line arguments.

```sh
printf 'Authorization: Bearer %s\n' "$(cat /run/secrets/cache-client)" | \
  curl -H @- --cacert /run/secrets/ca.crt https://127.0.0.1:18443/health
REDISCLI_AUTH="$(cat /run/secrets/cache-client)" redis-cli --tls \
  --cacert /run/secrets/ca.crt -h 127.0.0.1 -p 16380 PING
```

For a cluster, list each remote origin once in `-peers`. Use `https://` addresses when TLS is enabled. Every authenticated cluster needs a separate shared peer token for internal reads, repairs, forwarding, replication and election traffic. Peers outside loopback require HTTPS and a peer token. Development clusters without tokens trust processes on the same machine. TLS protects traffic while WAL files remain plaintext.

## Redis client compatibility

Try the [45 collection commands](STRUCTURES.md#command-reference) for hashes, lists, sets and sorted sets. Connect a Redis client to the address in `-resp`. Use database 0 and disable transaction wrapping for pipelines. The listener accepts arrays of bulk strings, binary keys and values, pipelined commands and RESP2 or RESP3 replies. With authentication enabled, each connection must authenticate before reading or writing. Use the default user and the **client** token.

| Group | Supported commands |
| --- | --- |
| Connections | `PING`, `ECHO`, `AUTH`, `HELLO 2/3` with `AUTH` and `SETNAME`, `CLIENT SETINFO/SETNAME/GETNAME`, `SELECT 0`, `QUIT` |
| Strings | `SET` with `EX`, `PX`, `EXAT`, `PXAT`, `KEEPTTL`, `GET`, `NX` or `XX`. Also `GET`, `GETEX`, `GETDEL`, `GETSET`, `MGET`, `SETNX`, `SETEX`, `PSETEX`, `DEL`, `UNLINK`, `EXISTS`, `TYPE` |
| Bytes | `STRLEN`, `APPEND`, `SETRANGE`, `GETRANGE` and its alias `SUBSTR` |
| Lifetime | `TTL`, `PTTL`, `EXPIRETIME`, `PEXPIRETIME`, `PERSIST`, `EXPIRE`, `PEXPIRE`, `EXPIREAT`, `PEXPIREAT`. Expiration setters accept one of `NX`, `XX`, `GT` or `LT`. |
| Counters | `INCR`, `DECR`, `INCRBY`, `DECRBY` |

Try this sequence on the quick-start server. The last three commands return `blue`, `green` and a positive remaining lifetime.

```sh
redis-cli -p 16379 SET theme blue EX 120
redis-cli -p 16379 SET theme green GET KEEPTTL
redis-cli -p 16379 GETRANGE theme 0 -1
redis-cli -p 16379 TTL theme
```

In replica mode, `-resp-consistency` controls reads and writes. Conditional operations and counters refresh from replicas at `QUORUM` or `ALL` before updating the local copy. They serialize on one coordinator. Concurrent writers on separate nodes can still race. Multi-key operations process keys individually. `UNLINK` is a synchronous alias of `DEL`. An unavailable read threshold returns `TRYAGAIN`.

Limits are 64 KiB per key, 8 MiB per value, 128 arguments and 128 RESP connections. Aggregate `MGET` value bytes are limited to 32 MiB minus 4 KiB for framing. The supported subset includes strings, hashes, sets, lists and sorted sets. Transactions, pub/sub, scripting and Redis Cluster routing are outside its scope.

## Inspect and test

`GET /health`, `/stats`, `/metrics`, `/metrics/json` and `/cluster/status` expose process and membership information. With persistence enabled, `/health` also shows WAL bytes, compactions since startup and the next threshold. In Raft mode, `/cluster/status` reports the active leader, term, commit index and applied index. The separate replica-mode election status is advisory.

```sh
go test -race ./...
go vet ./...
go run ./cmd/benchmark -url http://127.0.0.1:18080 -c 10 -d 10s
```

Use disposable data for the benchmark. The [Raft tests](src/raft_test.go) cover concurrent increments, snapshot recovery, membership checks and loss of quorum. The [demo tests](cmd/demo/main_test.go) launch independent binaries. The [collection tests](src/structures_test.go) cover binary data, expiry, type errors and persistent replicas.

For replica mode, see [quorum and transport](src/quorum_test.go), [write acknowledgements](src/server_test.go), [recovery and repair](src/recovery_test.go), [RESP framing](src/resp_test.go) and [strings and authentication](src/strings_test.go).
