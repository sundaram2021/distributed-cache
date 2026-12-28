# Running a Raft cluster

Use Raft when a counter, conditional write or read needs one order across servers. Three voters tolerate one failure. Five tolerate two. Without a majority the cache rejects data operations, including reads. See the [project overview](README.md) for a disposable demo and the alternative replica mode.

## Run three voters

Use Bash, Go 1.24.3 or newer, curl and OpenSSL. This lab allows unauthenticated clients on loopback. It uses separate random secrets for Raft traffic and administration. The fourth address is reserved for a replacement. Only A, B and C bootstrap the cluster.

```bash
go build -o cache-server ./cmd
lab=$(mktemp -d)
openssl rand -hex 32 > "$lab/peer.token"
openssl rand -hex 32 > "$lab/admin.token"
members='a=http://127.0.0.1:18081,b=http://127.0.0.1:18082,c=http://127.0.0.1:18083,d=http://127.0.0.1:18084'
start_node() {
  ./cache-server -node-id "$1" -port "127.0.0.1:$2" -resp "127.0.0.1:$3" \
    -raft-members "$members" -raft-bootstrap a,b,c -raft-dir "$lab/$1" \
    -peer-token-file "$lab/peer.token" -raft-admin-token-file "$lab/admin.token" \
    >>"$lab/$1.log" 2>&1 &
  node_pid=$!
}
start_node a 18081 16381
a=$node_pid
start_node b 18082 16382
b=$node_pid
start_node c 18083 16383
c=$node_pid
echo "State and logs are in $lab"
```

Wait for an election. Each node reports its ID, leader, term, commit index and applied index. A voter is ready when it can reach a leader that verifies a majority. A standby or nonvoter can be live without being ready for client requests.

```bash
for port in 18081 18082 18083
do
  curl -fsS --retry 10 --retry-all-errors --retry-delay 1 "http://127.0.0.1:$port/readyz"
  curl -fsS "http://127.0.0.1:$port/cluster/status"
done
```

Write through one server and read through another. Expect `{"value":"blue"}`. If you have `redis-cli`, the two increments should return `1` and `2`.

```bash
curl -fsS http://127.0.0.1:18081/set -H 'Content-Type: application/json' \
  -d '{"key":"release","value":"blue","ttl":600}'
curl -fsS 'http://127.0.0.1:18082/get?key=release'
redis-cli -p 16383 INCR builds
redis-cli -p 16381 INCR builds
```

## Replace a voter online

Continue in the same shell. The example moves leadership to D and retires A. It also works if A has already failed and B and C can still communicate. Use Python 3 to read JSON. The shell functions route administrative requests directly to the leader and read the secret from a file. An administrator credential is never forwarded.

```bash
start_node d 18084 16384
d=$node_pid
curl -fsS --retry 5 --retry-all-errors --retry-delay 1 http://127.0.0.1:18084/livez

membership() {
  local leader port
  leader=$(curl -fsS http://127.0.0.1:18082/cluster/status |
    python3 -c 'import json,sys; print(json.load(sys.stdin)["leader"])') || return 1
  case "$leader" in
    a) port=18081 ;; b) port=18082 ;; c) port=18083 ;; d) port=18084 ;;
    *) echo 'Wait for a stable leader' >&2; return 1 ;;
  esac
  printf 'Authorization: Bearer %s\n' "$(cat "$lab/admin.token")" |
    curl -fsS -H @- "http://127.0.0.1:$port/admin/raft/members" "$@"
}
change_member() {
  local index
  index=$(membership | python3 -c 'import json,sys; print(json.load(sys.stdin)["index"])') || return 1
  membership -H 'Content-Type: application/json' \
    -d "{\"action\":\"$1\",\"id\":\"$2\",\"index\":$index}"
}
membership
change_member join d
membership
```

D should appear as a `nonvoter`. It receives a snapshot or replays log entries without affecting the voting majority. Compare the commit and applied indexes on D with those on the leader. Run the next commands **one at a time**. Wait for each change to appear before continuing. A successful change returns HTTP 204 with an empty body.

```bash
curl -fsS http://127.0.0.1:18084/cluster/status
change_member promote d
membership
curl -fsS http://127.0.0.1:18084/readyz
change_member transfer d
membership
change_member remove a
membership
```

Promotion and transfer require an online target in the leader's current term, with the same allowlist and all committed entries replicated and applied through the reported index. If writes keep D behind, pause writers briefly. Four voters require three votes, so finish the replacement promptly.

Once the leader confirms that only B, C and D are voters, stop A and take it out of client routing. A removed voter can retain an outdated configuration on its disk. Never restart it as an active server. Read the original value through D.

```bash
kill "$a"
wait "$a"
curl -fsS 'http://127.0.0.1:18084/get?key=release'
redis-cli -p 16384 GET builds
```

### Administrative API

Enable the endpoint with `-raft-admin-token-file` on each potential leader. Without this flag the endpoint is absent. Use `Authorization: Bearer <admin-token>` over HTTPS or local loopback. Client and peer tokens cannot authorize administrative requests.

- `GET /admin/raft/members` returns the current configuration index, leader ID and members with `id`, `address` and `role`. The configuration index stays stable across data writes.
- `POST /admin/raft/members` accepts one JSON object such as `{"action":"join","id":"d","index":1}`. Supply the actual index just read. A successful membership change advances it. Leadership transfer leaves the membership unchanged.

| Action | Target | Result |
| --- | --- | --- |
| `join` | Fresh standby at a preconfigured origin | Starts replication without a vote |
| `promote` | Caught-up nonvoter | Adds one vote |
| `transfer` | Caught-up voter other than the leader | Requests a leadership handoff |
| `remove` | Any member except the leader | Removes its membership, preserving at least three voters |

A change needs the current majority and a reachable majority in the proposed voter set. HTTP 409 means the leader, supplied index, target role or replication position needs attention. Check `/cluster/status` and re-read membership. A timeout or HTTP 503 can leave the outcome unknown. Inspect the current configuration before retrying. A request cannot introduce an arbitrary URL.

## Verify failure and recovery

After replacing A, stop D and wait for B and C to elect a leader. Then stop C. Expect HTTP 503 for reads, writes and readiness on isolated B, while `/livez` remains available.

```bash
kill "$d"
wait "$d"
curl -fsS --retry 10 --retry-all-errors --retry-delay 1 http://127.0.0.1:18082/readyz
curl -fsS 'http://127.0.0.1:18082/get?key=release'
kill "$c"
wait "$c"
curl -i 'http://127.0.0.1:18082/get?key=release'
curl -i http://127.0.0.1:18082/readyz
curl -i http://127.0.0.1:18082/livez
kill "$b"
wait "$b"
```

Restart the three remaining processes using their original directories and arguments. The bootstrap IDs **stay A, B and C**. The restored membership should be B, C and D.

```bash
start_node b 18082 16382
b=$node_pid
start_node c 18083 16383
c=$node_pid
start_node d 18084 16384
d=$node_pid
curl -fsS --retry 10 --retry-all-errors --retry-delay 1 http://127.0.0.1:18082/readyz
membership
redis-cli -p 16382 GET builds
kill "$b" "$c" "$d"
wait "$b" "$c" "$d"
```

## Deployment checklist

- Give every node a unique ID, stable origin and private persistent directory. Keep `raft.db` and its snapshots together. Protect disks and backups as plaintext data. The server checks for a snapshot after 256 entries, keeps two snapshots and retains trailing logs for catch-up.
- Use an odd bootstrap set of at least three voters. Omitting `-raft-bootstrap` makes all listed addresses original voters. To extend an existing cluster, explicitly name its original IDs, append the new origins to `-raft-members` on every node and roll the configuration out one voter at a time. Check readiness and replication after each restart. Complete the rollout before issuing membership changes.
- Keep the original bootstrap IDs and their addresses in the allowlist permanently, including retired seeds. Use fresh non-seed IDs for replacements. Never start a previously used seed on empty storage. Never run two instances with one identity. Membership changes require a surviving majority. Loss of a majority of disks requires a separate recovery plan.
- Set distinct client, peer and administrator secrets. Secure files with owner-only permissions. Keep the peer token unique to this cluster. The trusted peer network uses shared credentials. Isolate retired nodes and revoke their access to secrets. Changing membership alone does not revoke a shared credential.
- HTTP and Raft share a listener. Use directly reachable origins, allow HTTP/1.1 upgrades and long-lived connections, and issue certificates covering the advertised hostnames or IPs. Non-loopback listeners require TLS and a client token. Use `-tls-cert`, `-tls-key`, `-tls-ca` and `-auth-token-file`. See [Operations](OPERATIONS.md#authentication-and-tls) for listener configuration.
- Check voter readiness and monitor leader changes, disk space and replication lag. Use `go test -race -count=1 ./src -run '^TestRaft'` to exercise elections, snapshots, quorum loss, membership changes and restart locally.

## What a successful request means

A follower forwards each data operation once to the known leader. The leader completes a barrier at the start of its term, checks majority contact and orders single-key operations. A successful write has committed on a majority and applied on the leader. Followers replay the resulting key, value, type and absolute expiry. Keep machine clocks synchronized.

Different keys can have writes in flight at once. The leader holds one of 256 locks per write until Raft applies it. Operations on the same key, or keys assigned to the same lock, still serialize. Membership changes wait for data operations. Concurrent requests can share a majority check only when they arrived before the check began. A later request needs another check, even within the same term.

Raft always uses a majority. `ONE` cannot lower it. `ALL` is rejected. Multi-key commands operate on one key at a time. During elections or loss of quorum, expect HTTP 503 or RESP `TRYAGAIN`. A timeout after a write can leave the result unknown. Check state before retrying a non-idempotent operation.

Each node keeps up to 10,000 keys and 100 MiB of combined key and value bytes in memory. Expired keys are invisible to reads and remain in stored counts until overwritten, deleted or reclaimed under pressure. A write that still exceeds capacity fails. Collection updates log the entire encoded value. Use small records and measure throughput under your expected load. Replica-mode WALs cannot be mixed with Raft storage.
