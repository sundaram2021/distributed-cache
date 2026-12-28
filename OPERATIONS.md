# Operating Distributed Cache

[Quick start](README.md) · [Raft runbook](RAFT.md) · [Replica walkthrough](#watch-a-replica-catch-up) · [Commands](#redis-client-compatibility)

Build with `go build -o cache-server ./cmd` at the repository root. Keep client, administrator and peer credentials separate. Restrict access to hosts that need each listener. The browser lab is a disposable local demo. Run the server binary for a persistent deployment.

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

For a cluster, list each remote origin once in `-peers`. Use `https://` addresses when TLS is enabled. Every authenticated cluster needs a separate shared peer token for internal reads, repairs, forwarding, replication and election traffic. Peers outside loopback require HTTPS and a peer token. Development clusters without tokens trust processes on the same machine. Non-loopback HTTP and RESP listeners require both a TLS key pair and a client credential. For Raft use the [voter configuration](RAFT.md#run-three-voters) instead of `-peers`.

## Protect and restore a write-ahead log

For a **new standalone or replica store**, generate one secret key outside the data directory. The example creates a unique private directory. Preserve the key in your secret manager before relying on this data.

```sh
umask 077
keydir=$(mktemp -d)
openssl rand -hex 32 > "$keydir/wal.key"
./cache-server -node-id local -wal-dir ./data/protected -wal-key-file "$keydir/wal.key"
```

The key file contains 64 hexadecimal digits. Reuse the same file on restart. The server uses Go's AES-256-GCM with a random nonce per encrypted frame. The header checks the key before recovery. Compaction and library snapshots use the same encryption mode. Header and frame lengths remain visible. Protect file ownership and backups against deletion, truncation and rollback.

1. Stop writes and shut down the process cleanly. Copy `cache.wal` to protected backup storage. Back up the key separately.
2. Restore to an empty private directory under the same filename. Launch an isolated process with the original key and node ID, a new loopback port and no peers.
3. Check `/readyz` and read a known persistent key. Expiries use wall-clock time. Verify your backup under realistic data volumes before depending on it.
4. To enable encryption on an existing plaintext store or change keys, start a new directory and refill from the authoritative source. Existing files never convert in place. Do not delete an old store until the replacement has been verified.

Losing the key prevents recovery. A mismatched key or format stops startup. The library's `SecurityManager` now requires explicit keys for encryption. Its older demonstration ciphertext and unsalted password hashes require migration or reset. The server uses bearer tokens, independent of that password helper.

**Raft stores logs and snapshots separately.** Use encrypted disks and protected backups for `-raft-dir`. The WAL key option is rejected in Raft mode. Replace individual failed voters using [the membership procedure](RAFT.md#replace-a-voter-online).

## Configuration and limits

Supply `-config settings.json` for overrides. Omitted fields use defaults. Unknown fields fail startup. Durations in this JSON file are nanoseconds, while the HTTP `ttl` field uses seconds. Explicit listener and token flags take precedence. The following example configures a single node.

```json
{
  "server": {"port": "127.0.0.1:8080", "rate_limit_rps": 1000},
  "cache": {
    "max_items": 10000,
    "max_size_bytes": 104857600,
    "version_budget_bytes": 67108864,
    "eviction_policy": "LRU",
    "default_ttl": 3600000000000,
    "cleanup_interval": 60000000000,
    "enable_compression": true,
    "compression_threshold": 1024
  }
}
```

- For standalone and replica stores, choose `LRU`, `LFU`, `TTL` or `Random`. The value budget counts stored bytes. Compression keeps the original when gzip would increase its size. The separate version budget charges 192 bytes per revision fence plus key and origin lengths. These are logical budgets. Allow extra memory for maps, buffers, processes and active requests.
- A memory-only node without peers or a peer token releases revision metadata on delete, expiry cleanup and eviction. The live keys must still fit the configured metadata budget.
- Replicas, peer-token receivers and WAL-backed nodes keep revisions so a delayed write cannot restore a deleted key. When 4,096 inactive revisions accumulate or the budget comes under pressure, the cache moves batches of inactive revisions into an encrypted temporary bbolt index. It never discards a live key to make room for a revision. A write can still fail if the live metadata alone exceeds the budget or the index cannot be written.
- Put the system temporary directory (`TMPDIR` on Linux) on a writable volume with space for the historical keys. The index can grow with the number of distinct keys. Its mapped pages can count toward RSS. The index is disposable and uses a per-process key. The WAL rebuilds it on restart when enabled. Without a WAL, restart loses all local state. Watch `cache_indexed_revisions` alongside `cache_version_bytes` and free disk space. WAL compaction still needs temporary space for a per-key lookup table.
- Raft fixes capacity at 10,000 keys and 100 MiB combined key/value data and rejects writes beyond that capacity. Leader ordering is independent of local eviction choices.
- HTTP set, get and delete requests share a rate limit with RESP commands. Each command in a pipeline counts separately. Use connection limits, network controls and independent client quotas at your boundary. Keep untrusted traffic away from peer and administrator routes.

## Health and troubleshooting

| Symptom or signal | Operator action |
| --- | --- |
| `GET /livez` | A running instance answers 200. Shutdown returns 503. Use this for liveness. |
| `GET /readyz` | Checks local WAL availability. Raft voters check the leader and a majority. Replica readiness is local. Remove an unhealthy instance from client routing and investigate before restarting it. |
| `GET /health` or `/cluster/status` | Check log size, compaction, voter status and replication progress. Use `/readyz` for routing. |
| `GET /metrics` or `/metrics/json` | Scrape counters and gauges. Alert on increasing HTTP errors and evictions, metadata usage approaching its budget, low disk space or repeated leadership changes. |
| 401 or 403 | Check the credential role and the HTTPS origin. Use the client token for probes. |
| 429 | Reduce concurrency or tune `server.rate_limit_rps` for the measured workload. |
| 503 after a write | Check state before retrying. An acknowledgement may have been lost. Inspect the leader, quorum, capacity, disk and WAL health. |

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
