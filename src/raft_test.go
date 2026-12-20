package src

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
)

type raftLab struct {
	spec        string
	cfg         SecurityConfig
	dirs        []string
	servers     []*CacheServer
	start, stop func(int)
	leader      func() int
	call        func(int, string, string, string, string, int) string
}

func newRaftLab(t *testing.T, count int, options RaftOptions) raftLab {
	t.Helper()
	var dirs, origins, parts []string
	servers := make([]*CacheServer, count)
	listeners := make([]net.Listener, count)
	handlers := make([]*http.Server, count)
	for i := range listeners {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[i] = l
		dirs = append(dirs, t.TempDir())
		origins = append(origins, "http://"+l.Addr().String())
		parts = append(parts, fmt.Sprintf("n%d=%s", i, origins[i]))
	}
	spec := strings.Join(parts, ",")
	cfg := SecurityConfig{PeerToken: "raft-test", AuthTokens: []string{"client-test"}}
	start := func(i int) {
		if listeners[i] == nil {
			l, err := net.Listen("tcp", strings.TrimPrefix(origins[i], "http://"))
			if err != nil {
				t.Fatal(err)
			}
			listeners[i] = l
		}
		cs, err := OpenRaftServerWithOptions(spec, fmt.Sprintf("n%d", i), dirs[i], cfg, options)
		if err != nil {
			t.Fatal(err)
		}
		servers[i] = cs
		srv := &http.Server{Handler: cs.Handler()}
		handlers[i] = srv
		go srv.Serve(listeners[i])
	}
	stop := func(i int) {
		if servers[i] != nil {
			handlers[i].Close()
			servers[i].Close()
			servers[i] = nil
		}
		if listeners[i] != nil {
			listeners[i].Close()
			listeners[i] = nil
		}
	}
	t.Cleanup(func() {
		for i := range servers {
			stop(i)
		}
	})
	leader := func() int {
		deadline := time.Now().Add(14 * time.Second)
		for time.Now().Before(deadline) {
			for i, cs := range servers {
				if cs != nil && cs.raft.node.State() == raft.Leader {
					ready := true
					for _, other := range servers {
						if other != nil && other.raft.isVoter(other.raft.id) {
							_, known := other.raft.node.LeaderWithID()
							ready = ready && string(known) == cs.raft.id
						}
					}
					if ready {
						return i
					}
				}
			}
			time.Sleep(60 * time.Millisecond)
		}
		t.Fatal("no stable leader")
		return -1
	}
	call := func(i int, method, path, body, token string, expected int) string {
		t.Helper()
		req, err := http.NewRequest(method, origins[i]+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if path == "/admin/raft/members" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			req.Header.Set("X-API-Key", token)
		}
		client := &http.Client{Timeout: 8 * time.Second}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != expected {
			t.Fatalf("%s node %d returned %d %s %v", path, i, res.StatusCode, b, err)
		}
		return string(b)
	}
	return raftLab{spec, cfg, dirs, servers, start, stop, leader, call}
}

func TestRaftRecovery(t *testing.T) {
	lab := newRaftLab(t, 3, RaftOptions{})
	dirs, cfg, spec, servers := lab.dirs, lab.cfg, lab.spec, lab.servers
	start, stop, leader, call := lab.start, lab.stop, lab.leader, lab.call
	for i := range servers {
		start(i)
	}
	first := leader()
	call(first, "GET", "/admin/raft/members", "", "client-test", 404)
	follower := (first + 1) % 3
	call(follower, "POST", "/internal/raft", "", "client-test", 403)
	call(follower, "GET", "/get?key=x", "", "", 401)
	call(follower, "POST", "/set", `{"key":"x","value":"preserved"}`, "client-test", 200)
	read := func(i int) {
		t.Helper()
		got := call(i, "GET", "/get?key=x", "", "client-test", 200)
		if !strings.Contains(got, "preserved") {
			t.Fatal(got)
		}
	}
	read(first)
	// Independent authenticated RESP clients enter through all three nodes.
	// Every increment must claim a distinct result even across coordinators.
	const count = 24
	replies := make(chan string, count)
	for i := range count {
		server := servers[i%3]
		go func() {
			var out bytes.Buffer
			sess := respSession{cs: server, ctx: context.Background(), authenticated: true, w: bufio.NewWriter(&out)}
			sess.execute([]string{"INCR", "sequence"})
			sess.w.Flush()
			replies <- out.String()
		}()
	}
	unique := map[string]bool{}
	for range count {
		unique[<-replies] = true
	}
	for i := 1; i <= count; i++ {
		if !unique[":"+strconv.Itoa(i)+"\r\n"] {
			t.Fatalf("counter %d missing from %v", i, unique)
		}
	}
	check := structureClient(t, servers[follower], QUORUM)
	check("+OK", "AUTH", "client-test")
	check(":1", "HSET", "profile", "name", "Ada")
	call(first, "GET", "/get?key=profile", "", "client-test", 409)
	if err := servers[first].raft.node.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	stop(first)
	second := leader()
	read(second)
	check("$3\r\nAda", "HGET", "profile", "name")
	check(":25", "INCR", "sequence")
	call(second, "POST", "/set", `{"key":"y","value":"second"}`, "client-test", 200)
	start(first)
	leader()
	read(first)
	stop(first)
	stop(3 - first - second)
	// A single survivor must reject reads as well as writes.
	time.Sleep(1300 * time.Millisecond)
	call(second, "GET", "/readyz", "", "client-test", 503)
	call(second, "GET", "/livez", "", "client-test", 200)
	call(second, "GET", "/get?key=x", "", "client-test", 503)
	call(second, "POST", "/set", `{"key":"x","value":"bad"}`, "client-test", 503)
	stop(second)
	for i := range servers {
		start(i)
	}
	leader()
	for i := range servers {
		read(i)
		if !strings.Contains(call(i, "GET", "/get?key=y", "", "client-test", 200), "second") {
			t.Fatal("missing committed update")
		}
	}
	stop(first)
	if bad, err := OpenRaftServer(spec, fmt.Sprintf("n%d", second), dirs[first], cfg); err == nil {
		bad.Close()
		t.Fatal("accepted a directory with another voter identity")
	}
}

func TestRaftDeterministicCapacity(t *testing.T) {
	c := NewCache(1)
	defer c.Stop()
	st := committedCache{cache: c, items: map[string]record{}}
	put := func(key string, when, expiry int64, term uint64) interface{} {
		data, err := json.Marshal(proposal{Term: term, Record: record{Key: []byte(key), Value: []byte("ok"),
			metadata: metadata{Version: version{Tick: when, Origin: "n"}, ExpiresAt: expiry}}})
		if err != nil {
			t.Fatal(err)
		}
		return st.Apply(&raft.Log{Term: 1, Data: data})
	}
	if put("x", 1, 100, 1) != nil || put("y", 99, 0, 1) != errRaftCapacity ||
		put("y", 100, 0, 2) != errRaftUnavailable || put("y", 100, 0, 1) != nil {
		t.Fatal("inconsistent application")
	}
	if err := st.Restore(io.NopCloser(bytes.NewBufferString("1\n{}\n"))); err == nil {
		t.Fatal("accepted invalid snapshot")
	}
	r, ok := st.get("y", true)
	if !ok || string(r.Value) != "ok" {
		t.Fatal("failed restore replaced state")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok, err := (&raftGroup{}).read(ctx, "y"); ok || err == nil {
		t.Fatal("cancellation ignored")
	}
}

func TestRaftRejectsBadGroups(t *testing.T) {
	for _, spec := range []string{
		"a=http://localhost:8001,b=http://localhost:8002",
		"a=http://localhost:1,b=http://localhost:1,c=http://localhost:3",
		"a=http://localhost:1,b=http://localhost:2,b=http://localhost:3",
		"a=http://localhost:1,b=http://localhost:2,c=http://example.org:3",
	} {
		if _, _, _, err := parseMembers(spec, "a"); err == nil {
			t.Fatalf("accepted %q", spec)
		}
	}
}
