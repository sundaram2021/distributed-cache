# Distributed Cache

A Go cache you can run as three local processes to see what happens when a replica goes offline. Set a time-to-live on a key, choose how many nodes must acknowledge a write, and watch the result through the HTTP API.

**Status** · Experimental, in-memory storage. Use a trusted network. Each process starts with an empty cache.

## Store a value

Use Go 1.24.3 or newer. Build once from the repository root.

```sh
go build -o cache-server ./cmd
./cache-server -port 127.0.0.1:18080
```

In a second terminal, write a value that expires in 60 seconds.

```sh
curl -i http://127.0.0.1:18080/set \
  -H 'Content-Type: application/json' \
  -d '{"key":"color","value":"indigo","ttl":60}'
curl 'http://127.0.0.1:18080/get?key=color'
```

Expect HTTP 200 followed by `{"value":"indigo"}`. Reading the same key after expiry returns 404. Keys and values are strings. The default TTL is one hour.

## Try a three-node cluster

Stop the single server with Ctrl+C. Run one command in each of three terminals. List each other node exactly once and leave the local address out of its own peer list.

```sh
./cache-server -port 127.0.0.1:18080 -peers http://127.0.0.1:18081,http://127.0.0.1:18082
```

```sh
./cache-server -port 127.0.0.1:18081 -peers http://127.0.0.1:18080,http://127.0.0.1:18082
```

```sh
./cache-server -port 127.0.0.1:18082 -peers http://127.0.0.1:18080,http://127.0.0.1:18081
```

Run this check with all three processes up. Then stop port 18082, wait about 12 seconds for health checks, and repeat.

```sh
for level in ONE QUORUM ALL; do
  curl -sS -o /dev/null -w "$level %{http_code}\n" \
    -H "X-Consistency-Level: $level" -H 'Content-Type: application/json' \
    -d "{\"key\":\"test-$level\",\"value\":\"ok\",\"ttl\":60}" \
    http://127.0.0.1:18080/set
done
```

| Write level | Acknowledgements required | 3 online | 2 online | 1 online |
| --- | --- | --- | --- | --- |
| `ONE` (default) | Coordinator only | 200 | 200 | 200 |
| `QUORUM` | More than half of configured nodes | 200 | 200 | 503 |
| `ALL` | Every configured node | 200 | 503 | 503 |

**A 503 can leave partial writes.** The coordinator stores the value locally before contacting replicas. It returns once enough acknowledgements arrive or the threshold becomes impossible. A timeout never counts as an acknowledgement. A slow or newly unreachable forwarding target can also cause a 503 before health checks update.

## How requests travel

1. A consistent hash ring with virtual nodes selects candidates for the key. A request can forward once to a coordinator.
2. The coordinator sends a copy to every configured peer. The requested write level determines when it can respond. A failed peer still counts toward the size of the cluster.
3. Each process manages its own TTLs, compression and LRU eviction. A read can return a local copy or a peer's response.

Write acknowledgements do not guarantee fresh reads or durability. There is no read quorum, conflict resolution, automatic repair after rejoining, or consensus-backed ordering. Discovery and write-ahead-log compaction are unfinished. The server uses static peers and in-memory defaults.

## Inspect and test

| Request | Result |
| --- | --- |
| `GET /health` | Process health, cache stats and healthy node count |
| `GET /stats` | Cache hits, misses, size and evictions |
| `GET /metrics` and `GET /metrics/json` | Text and JSON metrics |
| `GET /cluster/status` | Experimental membership and election state |

```sh
go test -race ./...
go vet ./...
go run ./cmd/benchmark -url http://127.0.0.1:18080 -c 10 -d 10s
```

Run the benchmark against a local process with disposable data. The [HTTP tests](src/server_test.go) exercise failures, timeouts, duplicates, redirects and concurrent requests. Start with [request handling](src/server.go), [cache storage](src/cache.go) and [the hash ring](src/hash.go) to follow a write.
