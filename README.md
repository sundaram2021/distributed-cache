# Distributed Cache

Write a key over HTTP, read it from a Redis client, and restart the process without resetting its expiry. This Go cache also supports acknowledged writes across a static set of replicas. A returning node can catch up on values, expirations and deletes.

**Experimental.** Run on loopback or a trusted private network. The example listeners have no authentication or TLS. Use a fresh directory per node and run the same build on all peers.

## Try both protocols

Use Go 1.24.3 or newer. The server only needs the Go standard library.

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

Expect `OK` and `1`. Restart C with the same command. After a few seconds, inspect its own storage with the single-hop read header.

```sh
curl -i -H 'X-Forwarded-Get: true' 'http://127.0.0.1:18082/get?key=new'
curl -i -H 'X-Forwarded-Get: true' 'http://127.0.0.1:18082/get?key=old'
```

Expect the new value and a 404 for the deleted key. The second result verifies that C removed the copy it recovered from its local log.

## Write guarantees

Set `X-Consistency-Level` per HTTP write or `-resp-consistency` per RESP listener. Both default to `ONE`.

| Level | Required acknowledgements | 3 online | 2 online | 1 online |
| --- | --- | --- | --- | --- |
| `ONE` | Coordinator | 200 | 200 | 200 |
| `QUORUM` | More than half the configured nodes | 200 | 200 | 503 |
| `ALL` | Every configured node | 200 | 503 | 503 |

This table assumes three configured nodes, a reachable coordinator and successful storage on each online node. An HTTP set can forward once according to a consistent hash ring. RESP writes and HTTP deletes coordinate locally. The coordinator sends to every peer. An unavailable peer still counts toward the threshold.

**A failed write can leave copies behind.** HTTP 503 or a RESP write error means the requested result could not be confirmed. A partial write may spread during repair. Retrying a counter increment after a timeout can increment twice.

## Storage and repair

- **Recovery** · `-wal-dir` enables a per-node `cache.wal`. Each accepted mutation writes a checksummed frame and calls `fsync` before becoming visible locally. Restart replays revisions and absolute expiries. A truncated final frame is discarded. Damaged complete frames and unknown formats stop startup. The older experimental gob format cannot be opened.
- **Repair** · Every five seconds, peers compare keys and revisions in batches of 64. Only stale or missing records need a value transfer. Later revisions win. A node advances its timestamp past observed versions and breaks ties by node ID. Time synchronization matters. Use unique stable IDs. Set `-repair-interval 0` to disable periodic repair.
- **Limits** · There is no read quorum or global transaction ordering. Concurrent writers on different nodes can overwrite one another. RESP reads are local. HTTP reads can forward. Capacity eviction is local and a restart can restore evicted data. The log and per-key version metadata, including tombstones, can grow indefinitely. Compaction is a manual Go API. Only one process may use each WAL directory.

## Redis client compatibility

The optional TCP listener accepts arrays of bulk strings, pipelining and basic RESP2/RESP3 negotiation. Select database 0. Disable transaction wrapping when pipelining.

| Group | Supported commands |
| --- | --- |
| Connections | `PING`, `ECHO`, `HELLO 2/3`, `CLIENT SETINFO`, `SELECT 0`, `QUIT` |
| Strings | `SET` with `EX`, `PX`, `NX`, `XX`, plus `GET`, `MGET`, `SETEX`, `PSETEX`, `DEL`, `EXISTS` |
| Lifetime | `TTL`, `PTTL`, `EXPIRE`, `PEXPIRE`, `PERSIST` |
| Counters | `INCR`, `DECR`, `INCRBY`, `DECRBY` |

Conditional writes and counters are atomic at one coordinator. Multi-key operations process keys separately. Transactions, authentication, pub/sub, scripting and Redis Cluster routing are unsupported. Limits include 64 KiB per key, 8 MiB per value, 128 arguments and 128 RESP connections.

## Inspect and test

`GET /health`, `/stats`, `/metrics`, `/metrics/json` and `/cluster/status` expose process and membership information. The experimental election state does not order writes.

```sh
go test -race ./...
go vet ./...
go run ./cmd/benchmark -url http://127.0.0.1:18080 -c 10 -d 10s
```

Use disposable data for the benchmark. The [acknowledgement tests](src/server_test.go), [recovery and repair tests](src/recovery_test.go) and [TCP tests](src/resp_test.go) cover failures, stale replicas, concurrent increments, binary data and malformed requests.
