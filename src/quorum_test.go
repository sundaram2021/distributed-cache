package src

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func nodeWithAccess(t *testing.T, id string, peers []string, cfg SecurityConfig) *CacheServer {
	t.Helper()
	cs, err := OpenCacheServerWithSecurity(peers, id, PersistenceConfig{}, 0, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cs.Close)
	return cs
}

func serveNode(t *testing.T, cs *CacheServer) string {
	t.Helper()
	s := httptest.NewServer(cs.Handler())
	t.Cleanup(s.Close)
	return s.URL
}

func TestReadQuorumAndAllRepairVersions(t *testing.T) {
	cfg := SecurityConfig{PeerToken: "peer-only"}
	a := nodeWithAccess(t, "a", nil, cfg)
	b := nodeWithAccess(t, "b", nil, cfg)
	c := nodeWithAccess(t, "c", []string{serveNode(t, a), serveNode(t, b)}, cfg)
	const key = "k\x00\xff"
	makeRecord := func(n int64, v string) record {
		return record{Key: []byte(key), Value: []byte(v), metadata: metadata{Version: version{Tick: n, Origin: "a"}}}
	}
	for _, node := range []*CacheServer{a, b, c} {
		if err := node.cache.applyReplica(makeRecord(1, "old")); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := b.cache.applyReplica(makeRecord(2, "new")); err != nil {
		t.Fatal(err)
	}
	v, _, ok, err := c.Read(ctx, key, ALL)
	if err != nil || !ok || string(v) != "new" {
		t.Fatalf("all read = %q %v %v", v, ok, err)
	}
	for _, node := range []*CacheServer{a, b, c} {
		if got, _ := node.cache.Get(key); got != "new" {
			t.Errorf("stale replica %q", got)
		}
	}
	latest := makeRecord(3, "")
	latest.Deleted = true
	for _, node := range []*CacheServer{a, b} {
		if err := node.cache.applyReplica(latest); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, ok, err := c.Read(ctx, key, QUORUM); err != nil || ok {
		t.Fatalf("delete lost: %v %v", ok, err)
	}
	if _, ok := c.cache.Get(key); ok {
		t.Error("local delete not repaired")
	}
	if err := c.cache.applyReplica(makeRecord(2, "old")); !errors.Is(err, errStale) {
		t.Fatal("old revision crossed tombstone")
	}

	current := makeRecord(4, "newer")
	current.ExpiresAt = time.Now().Add(time.Hour).UnixNano()
	if err := a.cache.applyReplica(current); err != nil {
		t.Fatal(err)
	}
	v, expiry, ok, err := c.Read(ctx, key, ALL)
	if err != nil || !ok || string(v) != "newer" || expiry.UnixNano() != current.ExpiresAt {
		t.Fatalf("new write lost to stale tombstone: %q %v %v", v, expiry, err)
	}
	expired := makeRecord(5, "")
	expired.ExpiresAt = time.Now().Add(-time.Minute).UnixNano()
	if err := b.cache.applyReplica(expired); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := c.Read(ctx, key, ALL); err != nil || ok {
		t.Fatalf("expired revision returned: %v %v", ok, err)
	}
	if _, ok := a.cache.Get(key); ok {
		t.Fatal("expired version did not repair stale live peer")
	}
}

func TestReadThresholdsAndMalformedVotes(t *testing.T) {
	cfg := SecurityConfig{PeerToken: "only-peers"}
	healthy := nodeWithAccess(t, "good", nil, cfg)
	good := serveNode(t, healthy)
	bad := peerServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "{}") })
	node := nodeWithAccess(t, "local", []string{good, bad}, cfg)
	mux := node.Handler()
	get := func(level string) int {
		req := httptest.NewRequest("GET", "/get?key=missing", nil)
		req.Header.Set(consistencyHeader, level)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w.Code
	}
	if code := get("QUORUM"); code != 404 {
		t.Fatalf("missing key should receive affirmative absent votes, got %d", code)
	}
	if code := get("ALL"); code != 503 {
		t.Fatalf("malformed success cannot count as a valid vote, got %d", code)
	}
	if code := get("bogus"); code != 400 {
		t.Fatalf("unsupported threshold returned %d", code)
	}
	node.cache.Set("missing", "a", time.Hour)
	if code := get("ALL"); code != 503 {
		t.Fatalf("local hit bypassed ALL, got %d", code)
	}
	if code := get("ONE"); code != 200 {
		t.Fatalf("local hit should satisfy ONE, got %d", code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := node.Read(ctx, "k", QUORUM); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled context ignored")
	}
}

func TestReadQuorumDoesNotBlockOnSlowMinority(t *testing.T) {
	cfg := SecurityConfig{PeerToken: "peer"}
	fast := nodeWithAccess(t, "fast", nil, cfg)
	fast.cache.Set("key", "ready", time.Minute)
	release := make(chan struct{})
	slow := peerServer(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	defer close(release)
	node := nodeWithAccess(t, "coordinator", []string{serveNode(t, fast), slow}, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	v, _, ok, err := node.Read(ctx, "key", QUORUM)
	if err != nil || !ok || string(v) != "ready" {
		t.Fatalf("minority stalled quorum: %v %v %q", ok, err, v)
	}
}

func TestPeerTLSAndAccessBoundary(t *testing.T) {
	cfg := SecurityConfig{AuthTokens: []string{"public-client"}, PeerToken: "internal-vote"}
	peer := nodeWithAccess(t, "peer", nil, cfg)
	s := httptest.NewTLSServer(peer.Handler())
	defer s.Close()
	cfg.TLSCAFile = filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(cfg.TLSCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	cs := nodeWithAccess(t, "local", []string{s.URL}, cfg)
	if writeStatus(cs, "ALL") != 200 {
		t.Fatal("authenticated HTTPS write failed")
	}
	peer.cache.Set("k", "new", time.Minute)
	v, _, _, err := cs.Read(context.Background(), "k", ALL)
	if err != nil || string(v) != "new" {
		t.Fatalf("read with HTTPS peer: %q %v", v, err)
	}
	cs.cache.Set("push", "v", time.Hour)
	if err := cs.repairPeer(context.Background(), s.URL); err != nil {
		t.Fatal(err)
	}
	if v, ok := peer.cache.Get("push"); !ok || v != "v" {
		t.Fatal("automatic repair route missed auth")
	}
	if !cs.cluster.requestVote("peer", s.URL, 10) {
		t.Fatal("cluster RPC credentials missing")
	}
	request := func(path, token, internal string, flag bool) int {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(`{"key":"x","value":"v"}`)))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if internal != "" {
			req.Header.Set(peerHeader, internal)
		}
		if flag {
			req.Header.Set(replicationHeader, "true")
		}
		w := httptest.NewRecorder()
		peer.Handler().ServeHTTP(w, req)
		return w.Code
	}
	for _, p := range []string{"/get", "/set", "/stats", "/metrics", "/metrics/json", "/cluster/status", "/delete", "/health"} {
		if code := request(p, "", "", false); code != 401 {
			t.Errorf("unauthenticated %s: %d", p, code)
		}
	}
	for _, p := range []string{"/internal/read", "/internal/repair", "/cluster/vote", "/cluster/heartbeat"} {
		if code := request(p, "public-client", "", false); code != 403 {
			t.Errorf("client reached %s: %d", p, code)
		}
	}
	if request("/set", "public-client", "", true) != 403 {
		t.Fatal("client spoofed a replica")
	}
	if request("/set", "", "internal-vote", true) != 200 {
		t.Fatal("peer rejected")
	}
	if request("/set", "public-client", "", false) != 200 {
		t.Fatal("bearer rejected")
	}
	cfg.PeerToken = "wrong"
	wrong := nodeWithAccess(t, "wrong", []string{s.URL}, cfg)
	if _, _, _, err := wrong.Read(context.Background(), "k", ALL); !errors.Is(err, ErrReadQuorum) {
		t.Errorf("wrong peer token counted: %v", err)
	}
	if writeStatus(wrong, "ALL") != 503 {
		t.Fatal("write counted untrusted reply")
	}
}

func TestConcurrentReadRepairNeverOverwritesNewerWrite(t *testing.T) {
	cfg := SecurityConfig{PeerToken: "secret"}
	a := nodeWithAccess(t, "a", nil, cfg)
	b := nodeWithAccess(t, "b", []string{serveNode(t, a)}, cfg)
	var wg sync.WaitGroup
	for i := 1; i < 40; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, _, _, err := b.Read(context.Background(), "key", ALL); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			r := record{Key: []byte("key"), Value: []byte{byte(i)}, metadata: metadata{Version: version{Tick: int64(i), Origin: "a"}}}
			if err := a.cache.applyReplica(r); err != nil && !errors.Is(err, errStale) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if _, _, _, err := b.Read(context.Background(), "key", ALL); err != nil {
		t.Fatal(err)
	}
	for _, node := range []*CacheServer{a, b} {
		if got, _ := node.cache.GetBytes("key"); !bytes.Equal(got, []byte{39}) {
			t.Fatalf("stale update won %v", got)
		}
	}
}

func TestWALAutomaticCompactionAndOwnership(t *testing.T) {
	dir := t.TempDir()
	cfg := PersistenceConfig{Enabled: true, WALDir: dir, CompactionSize: 1024}
	cs, err := OpenCacheServer(nil, "owner", cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for i := 0; i < 48; i++ {
		cs.cache.Set("k", strings.Repeat("x", 256), time.Hour)
		if i == 4 {
			cs.cache.Delete("gone")
		}
	}
	pm := cs.cache.persistenceManager
	if pm.compactions < 2 {
		t.Fatalf("expected automatic compaction, got %d", pm.compactions)
	}
	if info, err := os.Stat(filepath.Join(dir, "cache.wal")); err != nil || info.Size() > 4096 {
		t.Fatalf("repeated writes failed to compact: %v %v", info, err)
	}
	if second, err := OpenCacheServer(nil, "other", cfg, 0); err == nil {
		second.Close()
		t.Fatal("second owner accepted after rotation")
	}
	cs.Close()
	restored := durableNode(t, dir)
	if value, ok := restored.cache.Get("k"); !ok || len(value) != 256 {
		t.Fatal("missing compacted key")
	}
	if !restored.cache.versions["gone"].Deleted {
		t.Fatal("lost compacted tombstone")
	}
}

func TestPeerRejectsBadConfiguration(t *testing.T) {
	for _, cfg := range []SecurityConfig{
		{RequireAuth: true},
		{AuthTokens: []string{"x"}},
		{AuthTokens: []string{"x"}, PeerToken: "x"},
		{TLSCertFile: "single-file"},
		{TLSCAFile: "/does/not/exist"},
	} {
		if cs, err := OpenCacheServerWithSecurity([]string{"http://127.0.0.1:1234"}, "a", PersistenceConfig{}, 0, cfg); err == nil {
			cs.Close()
			t.Fatal("invalid security configuration accepted")
		}
	}
}

func TestInternalReadsDoNotExposePublicData(t *testing.T) {
	cs := writeServer(t)
	body, _ := json.Marshal([]byte("k"))
	req := httptest.NewRequest("POST", "/internal/read", bytes.NewReader(body))
	w := httptest.NewRecorder()
	cs.Handler().ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("untrusted read returned %d", w.Code)
	}
}

func TestReadDoesNotHideLocalRepairFailure(t *testing.T) {
	cfg := SecurityConfig{PeerToken: "peer-only"}
	peer := nodeWithAccess(t, "a", nil, cfg)
	cs, err := OpenCacheServerWithSecurity([]string{serveNode(t, peer)}, "local", PersistenceConfig{Enabled: true, WALDir: t.TempDir()}, 0, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	cs.cache.Set("key", "old", time.Hour)
	peer.cache.Set("key", "new", time.Hour)
	if err := cs.cache.persistenceManager.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := cs.Read(context.Background(), "key", ALL); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("repair I/O error ignored: %v", err)
	}
}
