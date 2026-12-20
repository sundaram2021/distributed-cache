# Running a Raft cluster

Use the [interactive demo](README.md#watch-a-leader-fail) for a disposable cluster. This guide runs three independent servers with stable addresses and directories, so you can stop every process and recover the same keys.

## Run three voters

From the repository root, use a Bash terminal with Go 1.24.3 or newer, curl and OpenSSL. The examples use loopback, a private temporary directory and a distinct token for peer traffic. Set `-auth-token-file` on each node to also require client authentication.

```bash
go build -o cache-server ./cmd
lab=$(mktemp -d)
openssl rand -hex 32 > "$lab/peer.token"
members='a=http://127.0.0.1:18081,b=http://127.0.0.1:18082,c=http://127.0.0.1:18083'
start_voter() {
  ./cache-server -node-id "$1" -port "127.0.0.1:$2" -resp "127.0.0.1:$3" \
    -raft-members "$members" -raft-dir "$lab/$1" -peer-token-file "$lab/peer.token" \
    >"$lab/$1.log" 2>&1 &
  voter_pid=$!
}
start_voter a 18081 16381
a=$voter_pid
start_voter b 18082 16382
b=$voter_pid
start_voter c 18083 16383
c=$voter_pid
echo "State and logs are in $lab"
```

Wait for an election. Run this loop until `leader` agrees on all three nodes. Each response reports the local voter ID, role, term, commit index and applied index. A follower can be slightly behind while it applies the latest entries.

```bash
for port in 18081 18082 18083
do
  curl -fsS "http://127.0.0.1:$port/cluster/status"
done
```

Write through one server and read through another. The HTTP GET should return `{"value":"blue"}`. With `redis-cli` installed, the two increments should return `1` and `2`.

```bash
curl -fsS http://127.0.0.1:18081/set -H 'Content-Type: application/json' \
  -d '{"key":"release","value":"blue","ttl":600}'
curl -fsS 'http://127.0.0.1:18082/get?key=release'
redis-cli -p 16383 INCR builds
redis-cli -p 16381 INCR builds
```

Stop one voter. If it was the leader, wait for the election before reading from B. The remaining majority can still serve the value. Then stop C as well. B should return HTTP 503 to both reads and writes while isolated.

```bash
kill "$a"
wait "$a"
curl -fsS http://127.0.0.1:18082/cluster/status
curl -i 'http://127.0.0.1:18082/get?key=release'
kill "$c"
wait "$c"
curl -i 'http://127.0.0.1:18082/get?key=release'
```

Restart the stopped voters in the same shell. Use the same directories and addresses. Check the status loop again before reading.

```bash
start_voter a 18081 16381
a=$voter_pid
start_voter c 18083 16383
c=$voter_pid
```

After recovery, read the counter and shut down all three processes. The temporary directory remains available for another restart.

```bash
redis-cli -p 16382 GET builds
kill "$a" "$b" "$c"
wait "$a" "$b" "$c"
```

## What a successful request means

- A follower forwards a data operation once to the known leader. Authentication, connection setup and diagnostic routes stay local. Clients connected to a crashed process must reconnect to another address.
- The leader completes a barrier at the start of its term. It verifies majority contact before serving data. Single-key read-modify-write operations run in order on the leader. A write succeeds once its log entry commits on a majority and the leader applies it.
- The log carries the resulting key, value, type and absolute expiry. Followers replay the result without rerunning the original counter or conditional operation. Keep machine clocks synchronized for expiry across leadership changes.
- Expect temporary HTTP 503 or RESP `TRYAGAIN` errors during an election or loss of quorum. A timeout after submitting a write can leave its result unknown. Read the key before retrying a non-idempotent operation.
- Raft always uses a majority. `ONE` never downgrades it. `ALL` is rejected. Multi-key commands operate on one key at a time. A batch has no transaction boundary.

## Storage and operations

The server uses HashiCorp Raft, a synchronized bbolt log and file snapshots. A voter saves its identity and membership with its database. Restart it with the same configuration. Each voter needs its own persistent local directory. Protect this directory and its backups as plaintext data. Keep the log and snapshots together. The server periodically checks for a snapshot after 256 entries, keeps two snapshots and retains trailing log entries for catching up.

Use an odd number of at least three voters. Supply the same list and shared peer token everywhere. Never run two copies of one identity. Membership changes, disaster recovery after losing a majority of disks, and conversion of existing replica-mode WALs are outside this mode. Starting with fresh directories creates a new group.

HTTP and Raft share one listener. An authenticated HTTP/1.1 upgrade opens a binary stream between configured members. Use direct addresses and allow long-lived connections. Non-loopback origins require HTTPS. Follow [authentication and TLS](README.md#authentication-and-tls) and issue certificates covering the hostnames or IPs in the membership list. Restrict network access to trusted machines.

The in-memory state allows 10,000 keys and 100 MiB of combined key and value bytes. Expired keys are invisible on reads. They remain in stored counts until overwritten, deleted or reclaimed under pressure. If reclaiming expired entries cannot make enough room, a new write fails. This keeps eviction decisions independent of local access order. Collection updates log the whole encoded value. The leader serializes requests, so this mode is best suited to small records and workloads where ordering matters.
