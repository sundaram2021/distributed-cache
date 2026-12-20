package src

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func startRESP(t *testing.T, cs *CacheServer, level ConsistencyLevel) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cs.ServeRESP(ctx, l, level) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("RESP shutdown blocked")
		}
	})
	return l.Addr().String()
}

func respWire(args ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, v := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(v), v)
	}
	return b.String()
}

func checkWire(t *testing.T, c net.Conn, send, want string) {
	t.Helper()
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, send); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(want))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != want {
		t.Fatalf("got %q, want %q, err %v", buf, want, err)
	}
}

func TestRESPSharedCacheAndPipeline(t *testing.T) {
	cs := writeServer(t)
	c, err := net.Dial("tcp", startRESP(t, cs, ALL))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	checkWire(t, c, respWire("PING")+respWire("SET", "color", "indigo")+respWire("GET", "color")+respWire("TTL", "color"), "+PONG\r\n+OK\r\n$6\r\nindigo\r\n:-1\r\n")
	w := httptest.NewRecorder()
	cs.GetHandler(w, httptest.NewRequest(http.MethodGet, "/get?key=color", nil))
	if w.Body.String() != "{\"value\":\"indigo\"}\n" {
		t.Fatal("HTTP did not see RESP write")
	}
	if writeStatus(cs, "ONE") != 200 {
		t.Fatal("HTTP write failed")
	}
	checkWire(t, c, respWire("MGET", "k", "missing"), "*2\r\n$1\r\nv\r\n$-1\r\n")
	checkWire(t, c, respWire("SET", "k", "replacement", "NX"), "$-1\r\n")
	checkWire(t, c, respWire("SET", "num", "2", "EX", "60")+respWire("INCRBY", "num", "10")+respWire("DECR", "num"), "+OK\r\n:12\r\n:11\r\n")
	checkWire(t, c, respWire("PERSIST", "num")+respWire("EXPIRE", "num", "0")+respWire("EXISTS", "num", "color"), ":1\r\n:1\r\n:1\r\n")
	checkWire(t, c, respWire("DEL", "color", "k", "missing")+respWire("GET", "k"), ":2\r\n$-1\r\n")
	checkWire(t, c, respWire("SET", "k", "v", "PX", "0"), "-ERR invalid expire time\r\n")
	checkWire(t, c, respWire("QUIT"), "+OK\r\n")
}

func TestRESPBinaryReplicatesAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	peer := durableNode(t, dir)
	cs := writeServer(t, peerServer(t, peer.SetHandler))
	c, err := net.Dial("tcp", startRESP(t, cs, QUORUM))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	key, value := "bin\x00\xff", "v\r\n\xff"
	checkWire(t, c, respWire("SET", key, value), "+OK\r\n")
	checkWire(t, c, respWire("SET", "gone", "v")+respWire("DEL", "gone"), "+OK\r\n:1\r\n")
	checkWire(t, c, respWire("SET", "soon", "v", "PX", "25"), "+OK\r\n")
	peer.Close()
	time.Sleep(40 * time.Millisecond)
	restored := durableNode(t, dir)
	if v, ok := restored.cache.Get(key); !ok || v != value {
		t.Fatal("binary key or value changed")
	}
	for _, k := range []string{"gone", "soon"} {
		if _, ok := restored.cache.Get(k); ok {
			t.Fatalf("restored %q", k)
		}
	}
}

func TestRESPRequiredReplicaAndFraming(t *testing.T) {
	cs := writeServer(t, peerServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	c, err := net.Dial("tcp", startRESP(t, cs, ALL))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	checkWire(t, c, respWire("SET", "k", "v"), "-ERR write failed or insufficient acknowledgements\r\n")
	checkWire(t, c, "*2\r\n$3\r\nGET\r\n$999999999\r\n", "-ERR invalid or oversized request\r\n")
	for _, raw := range []string{"*0\r\n", "*-1\r\n", "*129\r\n", "*1\r\n$1\r\nx\n\n", "*1\r\n$-1\r\n"} {
		if _, err := readRESP(bufio.NewReader(strings.NewReader(raw))); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestRESPConcurrentIncrements(t *testing.T) {
	cs := writeServer(t)
	addr := startRESP(t, cs, ONE)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			stream := bufio.NewReader(c)
			for n := 0; n < 20; n++ {
				if _, err := io.WriteString(c, respWire("INCR", "counter")); err != nil {
					t.Error(err)
					return
				}
				line, err := stream.ReadString('\n')
				if err != nil || !strings.HasPrefix(line, ":") {
					t.Errorf("increment = %q %v", line, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if v, _ := cs.cache.Get("counter"); v != "160" {
		t.Fatalf("lost writes, got %s", v)
	}
}
