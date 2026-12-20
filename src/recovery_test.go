package src

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func durableNode(t *testing.T, dir string) *CacheServer {
	t.Helper()
	cs, err := OpenCacheServer(nil, "node-a", PersistenceConfig{Enabled: true, WALDir: dir}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cs.Close)
	return cs
}

func TestWALReplayAndTornTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.wal")
	cs := durableNode(t, dir)
	cache := cs.cache
	value := bytes.Repeat([]byte{0, 0xff, 'z'}, 2048)
	cache.SetBytes("binary", value, time.Hour)
	cache.Set("deleted", "stale", time.Hour)
	cache.Delete("deleted")
	cache.Set("expiry", "stale", time.Hour)
	cache.Set("expiry", "replacement", time.Nanosecond)
	if _, _, err := cache.change("forever", replaceValue([]byte("ok"), 0)); err != nil {
		t.Fatal(err)
	}
	originalExpiry := cache.versions["binary"].ExpiresAt
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	cache.Set("torn", "incomplete", time.Hour)
	cs.Close()
	if err := os.Truncate(path, before.Size()+15); err != nil {
		t.Fatal(err)
	}
	cs = durableNode(t, dir)
	after, err := os.Stat(path)
	if err != nil || after.Size() != before.Size() {
		t.Fatal("recovery must truncate only the torn frame and must not append")
	}
	if got, ok := cs.cache.GetBytes("binary"); !ok || !bytes.Equal(got, value) {
		t.Fatal("compressed binary value changed on replay")
	}
	if cs.cache.versions["binary"].ExpiresAt != originalExpiry {
		t.Fatal("replay changed TTL")
	}
	for _, k := range []string{"deleted", "expiry", "torn"} {
		if _, ok := cs.cache.Get(k); ok {
			t.Fatalf("resurrected %s", k)
		}
	}
	cs.cache.Set("append", "v", time.Hour)
	cs.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write([]byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cs = durableNode(t, dir)
	for key, want := range map[string]string{"append": "v", "forever": "ok"} {
		if got, ok := cs.cache.Get(key); !ok || got != want {
			t.Errorf("key %s after second replay = %q", key, got)
		}
	}
}

func TestWALChecksumAndAppendFailure(t *testing.T) {
	dir := t.TempDir()
	cs := durableNode(t, dir)
	cs.cache.Set("a", "keep", time.Hour)
	pm := cs.cache.persistenceManager
	if err := pm.Close(); err != nil {
		t.Fatal(err)
	}
	if status := writeStatus(cs, "ONE"); status != 503 {
		t.Fatalf("write to closed WAL returned %d", status)
	}
	if _, ok := cs.cache.Get("k"); ok {
		t.Fatal("failed WAL write became visible")
	}
	cs.Close()
	path := filepath.Join(dir, "cache.wal")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 1
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = OpenCacheServer(nil, "node-a", PersistenceConfig{Enabled: true, WALDir: dir}, 0)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("corruption should stop startup, got %v", err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, b) {
		t.Fatal("corrupt WAL must remain available for inspection")
	}
}

func TestCompactWALPreservesTombstoneAndAppends(t *testing.T) {
	dir := t.TempDir()
	cs := durableNode(t, dir)
	stale, _, err := cs.cache.change("gone", replaceValue([]byte("old"), 0))
	if err != nil {
		t.Fatal(err)
	}
	cs.cache.Delete("gone")
	if err := cs.cache.persistenceManager.CompactWAL(); err != nil {
		t.Fatal(err)
	}
	cs.cache.Set("later", "value", time.Hour)
	cs.Close()
	cs = durableNode(t, dir)
	if err := cs.cache.applyReplica(stale); !errors.Is(err, errStale) {
		t.Fatalf("old value crossed tombstone after compaction: %v", err)
	}
	if v, _ := cs.cache.Get("later"); v != "value" {
		t.Fatal("lost write after compaction")
	}
}

func TestAutomaticRepairAfterOutage(t *testing.T) {
	target := writeServer(t)
	var online atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/set", target.SetHandler)
	mux.HandleFunc("/internal/repair", target.RepairHandler)
	link := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			http.Error(w, "offline", 503)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer link.Close()
	source, err := OpenCacheServer([]string{link.URL}, "source", PersistenceConfig{}, 15*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ctx := context.Background()
	online.Store(true)
	for _, key := range []string{"deleted", "overwritten", "expired"} {
		if _, _, err := source.coordinate(ctx, key, replaceValue([]byte("before"), 0), ALL); err != nil {
			t.Fatal(err)
		}
	}
	online.Store(false)
	for key, fn := range map[string]mutation{
		"deleted":     deleteValue,
		"overwritten": replaceValue([]byte("after"), 0),
		"expired":     replaceValue([]byte("temporary"), time.Now().Add(-time.Second).UnixNano()),
		"new":         replaceValue([]byte("added"), 0),
	} {
		if _, _, err := source.coordinate(ctx, key, fn, ALL); err == nil {
			t.Fatal("offline server acknowledged write")
		}
	}
	if got, _ := target.cache.Get("deleted"); got != "before" {
		t.Fatal("outage simulation did not isolate peer")
	}
	online.Store(true)
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, exists := target.cache.Get("deleted")
		_, expiredExists := target.cache.Get("expired")
		val, _ := target.cache.Get("overwritten")
		newVal, _ := target.cache.Get("new")
		if !exists && !expiredExists && val == "after" && newVal == "added" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("repair timeout: deleted=%v expired=%v overwrites=%q new=%q", exists, expiredExists, val, newVal)
		}
		time.Sleep(time.Millisecond * 10)
	}
	if _, _, err := target.cache.change("overwritten", replaceValue([]byte("newest"), 0)); err != nil {
		t.Fatal(err)
	}
	if err := source.repairPeer(ctx, link.URL); err != nil {
		t.Fatal(err)
	}
	if got, _ := target.cache.Get("overwritten"); got != "newest" {
		t.Fatal("repair overwrote newer peer state")
	}
}

func TestRevisionTieOrderingAndIdempotence(t *testing.T) {
	cs := writeServer(t)
	r := record{Key: []byte("key"), Value: []byte("v"), metadata: metadata{Version: version{Tick: 3, Origin: "a"}}}
	if err := cs.cache.applyReplica(r); err != nil {
		t.Fatal(err)
	}
	if err := cs.cache.applyReplica(r); err != nil || cs.cache.GetStats().Sets != 1 {
		t.Fatal("duplicate should be a no-op")
	}
	del := record{Key: r.Key, metadata: metadata{Version: version{Tick: 3, Origin: "b"}, Deleted: true}}
	if err := cs.cache.applyReplica(del); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(cs.cache.applyReplica(r), errStale) {
		t.Fatal("older write revived deleted key")
	}
}

func TestHTTPDeleteAndNoStaleFallback(t *testing.T) {
	stale := writeServer(t)
	stale.cache.Set("known", "old", time.Hour)
	peer := peerServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/get" {
			stale.GetHandler(w, r)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	cs := writeServer(t, peer)
	cs.cache.Set("known", "new", time.Hour)
	req := httptest.NewRequest(http.MethodPost, "/delete", strings.NewReader(`{"key":"known"}`))
	req.Header.Set(consistencyHeader, "ALL")
	w := httptest.NewRecorder()
	cs.DeleteHandler(w, req)
	if w.Code != 503 {
		t.Fatalf("delete failed to enforce ALL, got %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/get?key=known", nil)
	req.Header.Set(consistencyHeader, "QUORUM")
	w = httptest.NewRecorder()
	cs.GetHandler(w, req)
	if w.Code != 503 {
		t.Errorf("unavailable quorum should fail, got %d", w.Code)
	}
	req.Header.Set(consistencyHeader, "ONE")
	w = httptest.NewRecorder()
	cs.GetHandler(w, req)
	if w.Code != 404 {
		t.Errorf("stale replica revived local delete, got %d", w.Code)
	}
}
