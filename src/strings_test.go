package src

import (
	"bufio"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRESPAuthentication(t *testing.T) {
	cs, err := OpenCacheServerWithSecurity(nil, "protected", PersistenceConfig{}, 0, SecurityConfig{RequireAuth: true, AuthTokens: []string{"test-pass"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cs.Close)
	addr := startRESP(t, cs, ONE)
	connect := func() net.Conn {
		c, e := net.DialTimeout("tcp", addr, time.Second)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	conn := connect()
	for _, cmd := range [][]string{{"PING"}, {"HELLO", "3"}, {"GET", "key"}, {"SET", "key", "value"}} {
		checkWire(t, conn, respWire(cmd...), noAuth+"\r\n")
	}
	checkWire(t, conn, respWire("AUTH", "wrong"), wrongPass+"\r\n")
	checkWire(t, conn, respWire("AUTH", "other", "test-pass"), wrongPass+"\r\n")
	checkWire(t, conn, respWire("HELLO", "3", "AUTH", "default", "test-pass", "x"), syntax+"\r\n")
	checkWire(t, conn, respWire("PING"), noAuth+"\r\n")
	checkWire(t, conn, respWire("AUTH", "test-pass")+respWire("GET", "key"), "+OK\r\n$-1\r\n")
	checkWire(t, conn, respWire("AUTH", "default", "test-pass"), "+OK\r\n")
	checkWire(t, conn, respWire("CLIENT", "SETNAME", "runner")+respWire("CLIENT", "GETNAME"), "+OK\r\n$6\r\nrunner\r\n")
	checkWire(t, conn, respWire("AUTH", "bad")+respWire("PING"), wrongPass+"\r\n"+noAuth+"\r\n")
	other := connect()
	checkWire(t, other, respWire("HELLO", "3", "AUTH", "default", "bad"), wrongPass+"\r\n")
	other.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := other.Write([]byte(respWire("HELLO", "3", "AUTH", "default", "test-pass", "SETNAME", "abc") + respWire("GET", "missing") + respWire("CLIENT", "GETNAME"))); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(other)
	var reply strings.Builder
	for !strings.HasSuffix(reply.String(), "$3\r\nabc\r\n") {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		reply.WriteString(line)
	}
	if !strings.HasPrefix(reply.String(), "%") || !strings.Contains(reply.String(), "_\r\n$3\r\nabc") {
		t.Fatal("expected RESP3 map, null and name", reply.String())
	}
}

func TestRESPStringSemantics(t *testing.T) {
	cs := writeServer(t)
	c, err := net.Dial("tcp", startRESP(t, cs, ONE))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	check := func(want string, args ...string) { t.Helper(); checkWire(t, c, respWire(args...), want+"\r\n") }
	check(":1", "SETNX", "key", "a")
	check(":0", "SETNX", "key", "x")
	check("+string", "TYPE", "key")
	check(":4", "APPEND", "key", "bcd")
	check(":4", "STRLEN", "key")
	check("$3\r\nbcd", "GETRANGE", "key", "-3", "-1")
	check("$0\r\n", "GETRANGE", "key", "4", "5")
	check("$1\r\na", "GETRANGE", "key", "-9", "-7")
	check("$0\r\n", "GETRANGE", "key", "-7", "-9")
	check(":6", "SETRANGE", "key", "5", "!")
	check("$6\r\nabcd\x00!", "GETSET", "key", "new")
	check("$3\r\nnew", "SET", "key", "next", "PXAT", "4102444800000", "GET")
	check("$4\r\nnext", "SET", "key", "no", "NX", "GET")
	check(":4102444800", "EXPIRETIME", "key")
	check("+OK", "SET", "key", "new", "KEEPTTL", "XX")
	check(":4102444800000", "PEXPIRETIME", "key")
	check(":0", "EXPIRE", "key", "100", "GT")
	check(":1", "EXPIREAT", "key", "4000000000", "LT")
	check(":0", "PEXPIRE", "key", "100", "NX")
	check("$3\r\nnew", "GETEX", "key", "PERSIST")
	check(":-1", "TTL", "key")
	check(":0", "EXPIRE", "key", "100", "XX")
	check("$3\r\nnew", "GETDEL", "key")
	check("$-1", "GETDEL", "key")
	check("+none", "TYPE", "key")
	check(":0", "SETRANGE", "missing", "2", "")
	check(":0", "EXISTS", "missing")
	check(":2", "APPEND", "key", "ok")
	check("-ERR string exceeds maximum size", "SETRANGE", "key", "8388608", "x")
	check("-ERR offset is out of range", "SETRANGE", "key", "-1", "x")
	check(syntax, "SET", "key", "different", "KEEPTTL", "PX", "99")
	check(badExpiry, "GETEX", "key", "EXAT", "9223372036854775807")
	check("$2\r\nok", "GET", "key")
	check(":1", "UNLINK", "key")
}

func TestRESPReadsRespectQuorum(t *testing.T) {
	cs := writeServer(t, peerServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	c, err := net.Dial("tcp", startRESP(t, cs, ALL))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cs.cache.change("k", replaceValue([]byte("1"), 0))
	for _, args := range [][]string{{"GET", "k"}, {"TTL", "k"}, {"EXISTS", "k"}, {"INCR", "k"}, {"APPEND", "k", "a"}, {"GETDEL", "k"}, {"SET", "k", "other", "GET"}} {
		checkWire(t, c, respWire(args...), readFailure+"\r\n")
	}
	if value, _ := cs.cache.Get("k"); value != "1" {
		t.Fatal("failed conditional read modified data")
	}
}
