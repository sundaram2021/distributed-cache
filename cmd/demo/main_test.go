package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const demoAddr = "127.0.0.1:7070"

func TestConsoleGuards(t *testing.T) {
	h := newLab(t.TempDir()).handler(demoAddr)
	for _, tc := range []struct {
		host, origin, content, body string
		want                        int
	}{
		{"external.test", "http://" + demoAddr, "application/json", "{}", 403},
		{demoAddr, "http://external.test", "application/json", "{}", 403},
		{demoAddr, "", "application/json", "{}", 403},
		{demoAddr, "http://" + demoAddr, "text/plain", "{}", 403},
		{demoAddr, "http://" + demoAddr, "application/json", `{"url":"http://external.test"}`, 400},
		{demoAddr, "http://" + demoAddr, "application/json", "{}{}", 400},
		{demoAddr, "http://" + demoAddr, "application/json", `{"op":"restart","node":"other"}`, 409},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/api/action", strings.NewReader(tc.body))
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Content-Type", tc.content)
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%+v: got %d", tc, w.Code)
		}
	}
}

func TestElectionRoutes(t *testing.T) {
	nodes := []status{
		{member: member{ID: "a"}, Ready: true, State: "Leader", Term: 4, Leader: "a"},
		{member: member{ID: "b"}, Ready: true, State: "Follower", Term: 3, Leader: "a"},
		{member: member{ID: "c"}, Ready: true, State: "Follower", Term: 4, Leader: "a"},
	}
	if l, f := routes(nodes); l != 0 || f != 2 {
		t.Fatal(l, f)
	}
	nodes[2].State = "Leader"
	if l, f := routes(nodes); l != -1 || f != -1 {
		t.Fatal("routed during election")
	}
	nodes[2].Ready = false
	if _, f := routes(nodes); f != -1 {
		t.Fatal("routed via stale follower")
	}
}

func TestDemoFailover(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs three cache processes")
	}
	l := newLab(t.TempDir())
	defer l.close()
	cmd := exec.Command("go", "build", "-o", filepath.Join(l.dir, "cache"), "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := l.boot(); err != nil {
		t.Fatal(err)
	}
	h := l.handler(demoAddr)
	send := func(a action, want int) result {
		t.Helper()
		b, _ := json.Marshal(a)
		r := httptest.NewRequest(http.MethodPost, "http://"+demoAddr+"/api/action", strings.NewReader(string(b)))
		r.Header.Set("Origin", "http://"+demoAddr)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s returned %d: %s", a.Op, w.Code, w.Body)
		}
		var res result
		if want == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
		}
		return res
	}
	await := func(count int) status {
		t.Helper()
		var nodes []status
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			nodes = l.poll(context.Background())
			if leader, follower := routes(nodes); follower >= 0 {
				n := 0
				for _, s := range nodes {
					if s.Ready && s.Leader == nodes[leader].ID && s.Term == nodes[leader].Term && s.Applied >= nodes[leader].Commit {
						n++
					}
				}
				if n == count {
					return nodes[leader]
				}
			}
			time.Sleep(80 * time.Millisecond)
		}
		t.Fatalf("cluster did not converge: %+v", nodes)
		return status{}
	}
	first := await(3)
	key := "demo + #/%?"
	value := "kept across a crash"
	if !send(action{Op: "read", Key: key}, 200).Missing {
		t.Fatal("unexpected initial key")
	}
	if send(action{Op: "write", Key: key, Value: value}, 200).Node == first.ID {
		t.Fatal("expected a write via a follower")
	}
	// Exercise concurrent proposals through real RESP listeners. Kill the
	// leader only after every client has received its acknowledgement.
	const clients, depth = 12, 8
	replies := make(chan error, clients)
	for i := range clients {
		go func() {
			replies <- writePipeline(l.members[i%len(l.members)].RESP, i, depth)
		}()
	}
	for range clients {
		if err := <-replies; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	send(action{Op: "stop", Node: "unknown"}, 409)
	send(action{Op: "stop", Node: first.ID}, 200)
	second := await(2)
	if second.ID == first.ID || second.Term <= first.Term {
		t.Fatal("election failed")
	}
	send(action{Op: "stop", Node: second.ID}, 409)
	r := send(action{Op: "read", Key: key}, 200)
	if r.Value != value || r.Node == second.ID {
		t.Fatalf("failed to read via follower: %+v", r)
	}
	for i := range clients * depth {
		var item struct{ Value string }
		_, err := l.request(context.Background(), second.member, fmt.Sprintf("/get?key=batch-%d", i), nil, &item)
		if err != nil || item.Value != fmt.Sprintf("value-%d", i) {
			t.Fatalf("acknowledged write %d after failover: %q, %v", i, item.Value, err)
		}
	}
	send(action{Op: "restart", Node: first.ID}, 200)
	await(3)
	if send(action{Op: "read", Key: key}, 200).Value != value {
		t.Fatal("key missing after restart")
	}
}

func writePipeline(addr string, worker, depth int) error {
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	var commands strings.Builder
	for j := range depth {
		id := worker*depth + j
		key, value := fmt.Sprintf("batch-%d", id), fmt.Sprintf("value-%d", id)
		fmt.Fprintf(&commands, "*3\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(key), key, len(value), value)
	}
	if _, err = io.WriteString(conn, commands.String()); err != nil {
		return err
	}
	want := strings.Repeat("+OK\r\n", depth)
	got := make([]byte, len(want))
	if _, err = io.ReadFull(conn, got); err != nil {
		return err
	}
	if string(got) != want {
		return fmt.Errorf("pipeline through %s: %q", addr, got)
	}
	return nil
}
