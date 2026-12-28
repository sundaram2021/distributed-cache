package src

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestEncryptedWALRecoveryAndSnapshot(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "key")
	key := make([]byte, 32)
	rand.Read(key)
	save := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(file, []byte(hex.EncodeToString(key)+"\n"))
	cfg := PersistenceConfig{Enabled: true, WALDir: filepath.Join(root, "store"), EncryptionKeyFile: file, DataDir: root, SnapshotEnabled: true, CompactionSize: 1}
	open := func() *CacheServer {
		t.Helper()
		cs, err := OpenCacheServer(nil, "alpha", cfg, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cs.Close)
		return cs
	}
	cs := open()
	pm := cs.cache.persistenceManager
	payload := bytes.Repeat([]byte("\x00\xffhello"), 600)
	cs.cache.SetBytes("private", payload, time.Hour)
	cs.cache.Set("temporary", "hidden", time.Minute)
	cs.cache.Delete("temporary")
	expiry := cs.cache.versions["private"].ExpiresAt
	if err := pm.CompactWAL(); err != nil {
		t.Fatal(err)
	}
	if err := pm.CreateSnapshot(cs.cache); err != nil {
		t.Fatal(err)
	}
	cs.Close()
	logPath := filepath.Join(cfg.WALDir, "cache.wal")
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(data, []byte(encryptedMagic)) || bytes.Contains(data, []byte("cHJpdmF0ZQ==")) || bytes.Contains(data, []byte("Version")) {
			t.Fatal("plaintext record on disk")
		}
		return data
	}
	data := read(logPath)
	fail := func() {
		t.Helper()
		s, err := OpenCacheServer(nil, "alpha", cfg, 0)
		if err == nil {
			s.Close()
			t.Fatal("unexpected recovery success")
		}
	}
	cfg.EncryptionKeyFile = ""
	fail()
	cfg.EncryptionKeyFile = file
	save(file, []byte("invalid"))
	fail()
	save(file, []byte(strings.Repeat("a", 64)))
	fail()
	if !bytes.Equal(data, read(logPath)) {
		t.Fatal("changed WAL on wrong key")
	}
	save(file, []byte(hex.EncodeToString(key)))
	verify := func() {
		t.Helper()
		c := open()
		defer c.Close()
		if v, exists := c.cache.GetBytes("private"); !exists || !bytes.Equal(v, payload) || c.cache.versions["private"].ExpiresAt != expiry {
			t.Fatal("value or absolute TTL changed")
		}
		if _, ok := c.cache.Get("temporary"); ok || !c.cache.versions["temporary"].Deleted {
			t.Fatal("lost tombstone")
		}
	}
	verify()
	data[len(data)-1] ^= 1
	save(logPath, data)
	fail()
	snapshots, _ := filepath.Glob(filepath.Join(root, "snapshot-*.wal"))
	if len(snapshots) != 1 {
		t.Fatal("missing snapshot")
	}
	save(logPath, read(snapshots[0]))
	verify()
	save(logPath, []byte(walMagic))
	fail()
}

func TestSecurityManagerEnvelope(t *testing.T) {
	cfg := SecurityConfig{Enabled: true, EnableEncryption: true}
	if _, err := NewSecurityManager(&cfg); err == nil {
		t.Fatal("accepted missing key")
	}
	cfg.EncryptionKey = strings.Repeat("ab", 32)
	sm, err := NewSecurityManager(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	v := []byte("private")
	first, err := sm.Encrypt(v)
	if err != nil {
		t.Fatal(err)
	}
	second, err := sm.Encrypt(v)
	if err != nil || bytes.Equal(first, second) {
		t.Fatal("expected distinct ciphertexts")
	}
	decoded, err := sm.Decrypt(first)
	if err != nil || !bytes.Equal(v, decoded) {
		t.Fatal("encryption roundtrip")
	}
	first[len(first)-1] ^= 1
	if _, err = sm.Decrypt(first); err == nil {
		t.Fatal("accepted corrupt data")
	}
	hash := HashPassword("test")
	if !ComparePassword("test", hash) || ComparePassword("other", hash) {
		t.Fatal("password verifier")
	}
}

func TestStorageConfiguration(t *testing.T) {
	for _, policy := range []string{"LRU", "LFU", "TTL", "Random"} {
		t.Run(policy, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Cache.MaxItems = 2
			cfg.Cache.EvictionPolicy = policy
			cfg.Cache.VersionBudget = 600
			cfg.Cache.MaxSize = 8
			cs, err := OpenConfiguredCacheServer(nil, cfg, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			c := cs.cache
			c.Set("a", "1", 0)
			c.Set("b", "2", time.Hour)
			c.Get("a")
			cs.sample("a", true)
			c.Set("c", "3", 0)
			if policy != "Random" {
				if _, ok := c.Get("b"); ok {
					t.Fatal("wrong victim")
				}
			}
			if _, _, err = c.change("d", replaceValue(nil, 0)); err != nil || len(c.versions) != 2 || c.versionBytes != 386 {
				t.Fatal("standalone eviction did not release metadata", err)
			}
			if _, _, err = c.change(strings.Repeat("x", 220), replaceValue(nil, 0)); err == nil {
				t.Fatal("metadata budget ignored")
			}
			if _, _, err = c.change("a", replaceValue([]byte("123456789"), 0)); err == nil {
				t.Fatal("accepted oversized value")
			}
			c.Set("a", "1", 0)
			c.Delete("a")
			if policy == "LFU" && len(c.lfuHeap) != len(c.items) {
				t.Fatal("stale heap entries")
			}
		})
	}
}

func TestOperationalHTTP(t *testing.T) {
	if err := ValidateListeners(SecurityConfig{}, "127.0.0.1:8080", "[::1]:6379"); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{":8080", "[::]:8080", "10.0.0.1:6379", "invalid"} {
		if err := ValidateListeners(SecurityConfig{}, "127.0.0.1:8080", addr); err == nil {
			t.Fatalf("exposed %s", addr)
		}
	}
	cfg := DefaultConfig()
	cfg.Security.AuthTokens = []string{"client"}
	cfg.Persistence.Enabled = true
	cfg.Persistence.WALDir = t.TempDir()
	cfg.Cache.DefaultTTL = 0
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := cfg.SaveConfig(path); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		t.Fatal("unsafe settings permissions")
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := OpenConfiguredCacheServer(nil, cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	handler := cs.Handler()
	request := func(method, path, body string, status int, auth bool) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth {
			req.Header.Set("Authorization", "Bearer client")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s got %d, want %d: %s", method, path, rec.Code, status, rec.Body)
		}
		return rec.Body.String()
	}
	request("GET", "/readyz", "", 401, false)
	request("HEAD", "/readyz", "", 200, true)
	request("POST", "/livez", "", 405, true)
	request("GET", "/get", "", 400, true)
	for _, body := range []string{`{"key":"x"}`, `{"value":""}`, `{"key":"x","value":"v","ttl":-1}`, `{"key":"x","value":"v","ttll":5}`, `{"key":"x","value":"v"} {}`} {
		request(http.MethodPost, "/set", body, 400, true)
	}
	request("POST", "/set", `{"key":"x","value":""}`, 200, true)
	if cs.cache.versions["x"].ExpiresAt != 0 {
		t.Fatal("zero default TTL ignored")
	}
	request("POST", "/delete", `{"key":"x"} junk`, 400, true)
	request("GET", "/get?key=x", "", 200, true)
	request("DELETE", "/delete?key=x", "", 200, true)
	if !strings.Contains(request("GET", "/metrics", "", 200, true), "cache_deletes_total 1") {
		t.Fatal("missing counter")
	}
	if err := cs.cache.persistenceManager.Close(); err != nil {
		t.Fatal(err)
	}
	request("GET", "/readyz", "", 503, true)
	request("GET", "/livez", "", 200, true)
	cs.Close()
	request("GET", "/livez", "", 503, true)
}
