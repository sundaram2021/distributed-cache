# Redis collections

Use a Redis client against the cache's RESP listener to store profiles, queue jobs, track membership and build a leaderboard. All examples use a disposable server on loopback.

```sh
go build -o cache-server ./cmd
./cache-server -port 127.0.0.1:18080 -resp 127.0.0.1:16379 -wal-dir ./data/demo
```

## A five-minute demo

In another terminal, run the following with `redis-cli`. Use a fresh directory on the first run so the sample keys start empty.

```sh
redis-cli -p 16379 HSET profile:7 name Ada points 40
redis-cli -p 16379 HINCRBY profile:7 points 2
redis-cli -p 16379 HGETALL profile:7

redis-cli -p 16379 RPUSH jobs compile test publish
redis-cli -p 16379 LPOP jobs
redis-cli -p 16379 LRANGE jobs 0 -1

redis-cli -p 16379 SADD online ada grace ada
redis-cli -p 16379 SCARD online

redis-cli -p 16379 ZADD scores 42 ada 39 grace
redis-cli -p 16379 ZINCRBY scores 5 grace
redis-cli -p 16379 ZRANGE scores 0 1 REV WITHSCORES
```

Ada has 42 points. Popping `compile` leaves `test` and `publish` queued. The set has two members. Grace leads the leaderboard with 44 points. Stop the process, start it again with the same directory, and repeat the last command. The scores survive restart.

Try these operations on the restarted server.

```sh
redis-cli -p 16379 TYPE scores
redis-cli -p 16379 GET scores
redis-cli -p 16379 EXPIRE scores 60
redis-cli -p 16379 ZINCRBY scores 1 ada
redis-cli -p 16379 TTL scores
```

`TYPE` returns `zset`. `GET` returns `WRONGTYPE`. The increment keeps the original expiry, so the remaining lifetime decreases. To repeat the demo immediately, remove only the sample keys from this disposable server with `redis-cli -p 16379 DEL profile:7 jobs online scores`.

## Command reference

| Type | Writes | Reads |
| --- | --- | --- |
| Hash | `HSET`, `HMSET`, `HSETNX`, `HINCRBY`, `HDEL` | `HGET`, `HMGET`, `HEXISTS`, `HLEN`, `HSTRLEN`, `HKEYS`, `HVALS`, `HGETALL` |
| List | `LPUSH`, `RPUSH`, `LPUSHX`, `RPUSHX`, `LPOP`, `RPOP`, `LTRIM`, `LSET` | `LINDEX`, `LRANGE`, `LLEN` |
| Set | `SADD`, `SREM` | `SCARD`, `SISMEMBER`, `SMISMEMBER`, `SMEMBERS` |
| Sorted set | `ZADD`, `ZINCRBY`, `ZREM`, `ZPOPMIN`, `ZPOPMAX` | `ZRANGE`, `ZREVRANGE`, `ZRANGEBYSCORE`, `ZREVRANGEBYSCORE`, `ZCOUNT`, `ZCARD`, `ZRANK`, `ZREVRANK`, `ZSCORE`, `ZMSCORE` |

- `LPOP` and `RPOP` accept a count. List ranges and rank ranges use inclusive endpoints. Negative indices count from the end.
- `ZADD` accepts `NX`, `XX`, `GT`, `LT`, `CH` and `INCR` in compatible combinations. Scores use binary64. Equal scores sort by member bytes.
- `ZRANGE` supports `REV`, `WITHSCORES` and `BYSCORE` with optional `LIMIT offset count`. Score bounds can use `-inf`, `+inf` and exclusive bounds such as `(42`. For example, `ZRANGE scores +inf (42 BYSCORE REV LIMIT 0 5` selects the five highest scores above 42. Quote `'(42'` in a shell.
- RESP3 clients receive native maps, sets and doubles. Hash and set iteration order is unspecified. Members, fields and values support arbitrary bytes.

## Storage and operation limits

- All types share one key space. Expiry applies to the entire key. Removing the last item deletes the key. Bare `SET` replaces any collection with a string. `MGET` reports a null for a collection. HTTP `GET /get` returns 409 for collections. Use a Redis client to inspect members.
- Each mutation encodes and replicates one complete collection, including its type and expiry, through the same coordinator used for strings. This favors small, bounded collections. Reads decode the collection, and ordered sorted-set queries also sort the members. A queue pop removes an entry immediately. There is no delivery acknowledgement or automatic job retry.
- Each collection supports up to 65,536 elements and 8 MiB including encoded lengths and scores. `HMGET` limits the combined field values in a reply to 8 MiB. Existing key, request and argument limits apply.
- Upgrade every node before writing collections. Existing string WAL entries remain readable. Older builds cannot interpret collection metadata.
- The supported subset excludes blocking pops, cross-key collection operations, lexicographic sorted-set ranges and per-field expiration.

## Verify

```sh
go test -race -count=1 ./src -run 'Test(RESP|Collection|ConcurrentHash)'
```

The tests exercise wire replies, concurrent increments, wrong-type protection, malformed records, replica transfer, WAL compaction and restart.
