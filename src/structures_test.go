package src

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func structureClient(t *testing.T, cs *CacheServer, level ConsistencyLevel) func(string, ...string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", startRESP(t, cs, level), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return func(want string, args ...string) { t.Helper(); checkWire(t, c, respWire(args...), want+"\r\n") }
}

func TestRESPHashBinaryAndWrongType(t *testing.T) {
	cs := writeServer(t)
	check := structureClient(t, cs, ONE)
	check(":2", "HSET", "h", "\xff\x00", "a\r\nb", "counter", "10")
	check("+hash", "TYPE", "h")
	check(":0", "HSETNX", "h", "counter", "99")
	check(":9", "HINCRBY", "h", "counter", "-1")
	check("*3\r\n$4\r\na\r\nb\r\n$-1\r\n$1\r\n9", "HMGET", "h", "\xff\x00", "none", "counter")
	check(":2", "HLEN", "h")
	check(":4", "HSTRLEN", "h", "\xff\x00")
	check(":1", "HEXISTS", "h", "\xff\x00")
	check(":1", "EXPIREAT", "h", "4102444800")
	for _, cmd := range []string{"GET h", "LPOP h", "SADD h a", "ZADD h 2 b", "GETSET h x", "APPEND h x", "GETRANGE h 0 5", "GETEX h PERSIST", "GETDEL h", "INCR h", "SET h y GET"} {
		check("-"+errWrongType.Error(), strings.Fields(cmd)...)
	}
	check("*2\r\n$-1\r\n$-1", "MGET", "h", "absent")
	w := httptest.NewRecorder()
	cs.GetHandler(w, httptest.NewRequest(http.MethodGet, "/get?key=h", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("HTTP GET collection status %d", w.Code)
	}
	check(":4102444800", "EXPIRETIME", "h")
	check(":0", "SETNX", "h", "no")
	check("+OK", "SET", "h", "yes", "XX", "KEEPTTL")
	check(":4102444800", "EXPIRETIME", "h")
	check("+string", "TYPE", "h")
	check("$3\r\nyes", "GET", "h")
	check(":1", "DEL", "h")
	check(":1", "HSET", "h", "n", "9223372036854775807")
	check("-ERR increment or decrement would overflow", "HINCRBY", "h", "n", "1")
	check("$19\r\n9223372036854775807", "HGET", "h", "n")
	check(":1", "HDEL", "h", "n", "n")
	check("+none", "TYPE", "h")
}

func TestRESPListAndSetBoundaries(t *testing.T) {
	check := structureClient(t, writeServer(t), ONE)
	check(":0", "LPUSHX", "l", "x")
	check("*-1", "LPOP", "l", "5")
	check(":3", "LPUSH", "l", "a", "b", "c")
	check(":4", "RPUSHX", "l", "d")
	check("$1\r\nd", "LINDEX", "l", "-1")
	check("+OK", "LSET", "l", "-1", "D")
	check("*2\r\n$1\r\nb\r\n$1\r\na", "LRANGE", "l", "-3", "-2")
	check("*0", "LRANGE", "l", "-9", "-5")
	check("*2\r\n$1\r\nD\r\n$1\r\na", "RPOP", "l", "2")
	check("+OK", "LTRIM", "l", "0", "0")
	check(":1", "LLEN", "l")
	check("$1\r\nc", "LPOP", "l")
	check("+none", "TYPE", "l")
	check(":2", "SADD", "l", "x", "x", "z")
	check(":1", "SISMEMBER", "l", "z")
	check("*3\r\n:1\r\n:0\r\n:1", "SMISMEMBER", "l", "x", "y", "z")
	check(":2", "SCARD", "l")
	check(":2", "SREM", "l", "x", "x", "z")
	check(":0", "EXISTS", "l")
	check(":1", "RPUSH", "l", "again")
	check(":1", "EXPIRE", "l", "0")
	check(":1", "SADD", "l", "fresh")
	check(":-1", "TTL", "l")
}

func TestRESPLeaderboardAndAtomicScoreValidation(t *testing.T) {
	check := structureClient(t, writeServer(t), ONE)
	check(":3", "ZADD", "scores", "1.5", "b", "1.5", "a", "2", "c")
	check(":0", "ZADD", "scores", "NX", "99", "a")
	check(":0", "ZADD", "scores", "CH", "GT", "0", "b")
	check("-ERR value is not a valid float", "ZADD", "scores", "9", "a", "nan", "z")
	check("$3\r\n1.5", "ZSCORE", "scores", "a")
	check("*3\r\n$1\r\na\r\n$1\r\nb\r\n$1\r\nc", "ZRANGE", "scores", "0", "-1")
	check("*2\r\n$1\r\nb\r\n$3\r\n1.5", "ZRANGE", "scores", "+inf", "-inf", "BYSCORE", "REV", "LIMIT", "1", "1", "WITHSCORES")
	check(":1", "ZCOUNT", "scores", "(1.5", "+inf")
	check(":1", "ZREVRANK", "scores", "b")
	check("*2\r\n:0\r\n$3\r\n1.5", "ZRANK", "scores", "a", "WITHSCORE")
	check("$1\r\n3", "ZINCRBY", "scores", "1.5", "a")
	check("*2\r\n$1\r\na\r\n$1\r\n3", "ZPOPMAX", "scores")
	check(":1", "ZREM", "scores", "c")
	check("*2\r\n$1\r\nb\r\n$3\r\n1.5", "ZPOPMIN", "scores", "2")
	check("+none", "TYPE", "scores")
}

func TestRESP3CollectionReplyShapes(t *testing.T) {
	cs := writeServer(t)
	var b strings.Builder
	session := respSession{ctx: t.Context(), cs: cs, resp3: true, level: ONE, w: bufio.NewWriter(&b)}
	for _, cmd := range []string{"HSET h a b", "HGETALL h", "SADD s x", "SMEMBERS s", "ZADD z 1.5 a", "ZRANGE z 0 -1 WITHSCORES", "ZPOPMIN z", "LPOP l 2"} {
		session.execute(strings.Fields(cmd))
	}
	session.w.Flush()
	want := ":1\r\n%1\r\n$1\r\na\r\n$1\r\nb\r\n:1\r\n~1\r\n$1\r\nx\r\n:1\r\n*1\r\n*2\r\n$1\r\na\r\n,1.5\r\n*2\r\n$1\r\na\r\n,1.5\r\n_\r\n"
	if b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
}

func TestCollectionsReplicateCompactAndRecover(t *testing.T) {
	dir := t.TempDir()
	cfg := SecurityConfig{PeerToken: "local-collection-test"}
	peer, err := OpenCacheServerWithSecurity(nil, "peer", PersistenceConfig{Enabled: true, WALDir: dir}, 0, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.Close)
	cs := nodeWithAccess(t, "writer", []string{serveNode(t, peer)}, cfg)
	check := structureClient(t, cs, ALL)
	check(":1", "HSET", "h", "visits", "1")
	check(":1", "EXPIREAT", "h", "4102444800")
	check(":2", "HINCRBY", "h", "visits", "1")
	check(":2", "RPUSH", "l", "\xff", "b")
	check(":2", "SADD", "s", "x", "y")
	check(":1", "ZADD", "z", "-2.5", "z")
	check(":1", "HSET", "gone", "a", "b")
	check(":1", "HDEL", "gone", "a")
	if err := peer.cache.persistenceManager.CompactWAL(); err != nil {
		t.Fatal(err)
	}
	peer.Close()
	restored := durableNode(t, dir)
	check = structureClient(t, restored, ONE)
	check("$1\r\n2", "HGET", "h", "visits")
	check(":4102444800", "EXPIRETIME", "h")
	check("$1\r\n\xff", "LINDEX", "l", "0")
	check(":2", "SCARD", "s")
	check("$4\r\n-2.5", "ZSCORE", "z", "z")
	check("+none", "TYPE", "gone")
}

func TestCollectionBoundsAndMalformedValues(t *testing.T) {
	for _, tc := range []struct{ kind, data string }{
		{"set", "\xff"}, {"hash", "\x01a"}, {"hash", "\x01a\x00\x01a\x00"},
		{"zset", "\x01x\x03NaN"}, {"list", "\x01"}, {"list", ""},
	} {
		r := record{metadata: metadata{Kind: tc.kind}, Value: []byte(tc.data)}
		if _, err := decodeCollection(tc.kind, r, true); err != badCollection {
			t.Errorf("accepted %q %q", tc.kind, tc.data)
		}
	}
	c := collection{keys: make([]string, maxElements+1)}
	if _, err := c.encode("list"); err != collectionLimit {
		t.Fatalf("count limit: %v", err)
	}
	c.keys = []string{strings.Repeat("x", maxValueBytes)}
	if _, err := c.encode("list"); err != collectionLimit {
		t.Fatalf("size limit: %v", err)
	}
}

func TestConcurrentHashIncrements(t *testing.T) {
	cs := writeServer(t)
	addr := startRESP(t, cs, ONE)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Second))
			r := bufio.NewReader(c)
			for j := 0; j < 25; j++ {
				if _, err = io.WriteString(c, respWire("HINCRBY", "stats", "n", "1")); err != nil {
					t.Error(err)
					return
				}
				line, err := r.ReadString('\n')
				if err != nil || !strings.HasPrefix(line, ":") {
					t.Errorf("increment: %q %v", line, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	structureClient(t, cs, ONE)("$3\r\n100", "HGET", "stats", "n")
}
