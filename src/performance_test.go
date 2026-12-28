package src

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStandaloneRevisionChurn(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Cache.MaxItems = 8
	cfg.Cache.VersionBudget = 2048
	cs, err := OpenConfiguredCacheServer(nil, cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	c := cs.cache
	for i := range 20000 {
		k := fmt.Sprint(i)
		if _, _, err := c.change(k, replaceValue([]byte("value"), 0)); err != nil {
			t.Fatal(i, err)
		}
		switch i % 3 {
		case 0:
			if !c.Delete(k) {
				t.Fatal("delete missed", i)
			}
		case 1:
			c.Set(k, "expired", -time.Minute)
		}
	}
	if c.cold != nil || len(c.versions) != len(c.items) || len(c.items) > 8 || c.versionBytes > 2048 {
		t.Fatal("retained standalone history", c.GetStats())
	}
	for k := range c.items {
		c.Delete(k)
	}
	if c.versionBytes != 0 || len(c.versions) > 0 {
		t.Fatal("deletion leaked metadata")
	}
	// A public read must never alias a stored value.
	v := []byte("original")
	c.SetBytes("k", v, 0)
	v[0] = 'a'
	result, _ := c.GetBytes("k")
	result[0] = 'b'
	if got, _ := c.Get("k"); got != "original" {
		t.Fatal("cache buffer escaped", got)
	}
}

func TestColdRevisionsRepairAndRecovery(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Cache.MaxItems = 2
	cfg.Cache.VersionBudget = 1150
	cfg.Cluster.NodeID = "primary"
	cfg.Persistence = PersistenceConfig{Enabled: true, WALDir: dir, SnapshotEnabled: true, DataDir: dir}
	cfg.Security = SecurityConfig{PeerToken: "repair-token"}
	target := nodeWithAccess(t, "other", nil, cfg.Security)
	peer := serveNode(t, target)
	open := func() *CacheServer {
		node, err := OpenConfiguredCacheServer([]string{peer}, cfg, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(node.Close)
		return node
	}
	cs := open()
	var stale []record
	for i := range 150 {
		k := fmt.Sprintf("gone-%03d", i)
		if i == 0 {
			k = ""
		}
		if i == 1 {
			k = "\xff\x00"
		}
		r, _, err := cs.cache.change(k, replaceValue([]byte("old"), 0))
		if err != nil {
			t.Fatal(err)
		}
		if err = target.cache.applyReplica(r); err != nil {
			t.Fatal(err)
		}
		stale = append(stale, r)
		if i%2 == 0 {
			cs.cache.Delete(k)
		} else {
			cs.cache.Set(k, "expired", -time.Minute)
		}
	}
	if cs.cache.GetStats().IndexedRevisions < 128 {
		t.Fatal("expected multiple pages in cold index")
	}
	if err := cs.repairPeer(context.Background(), peer); err != nil {
		t.Fatal(err)
	}
	verify := func(n *CacheServer) {
		t.Helper()
		for _, r := range stale {
			if _, ok := n.cache.Get(string(r.Key)); ok {
				t.Fatalf("resurrected %q", r.Key)
			}
			if err := n.cache.applyReplica(r); !errors.Is(err, errStale) {
				t.Fatalf("accepted stale %q: %v", r.Key, err)
			}
		}
		stats := n.cache.GetStats()
		if stats.VersionBytes > stats.VersionBudget {
			t.Fatal(stats)
		}
	}
	verify(target)
	verify(cs)
	pm := cs.cache.persistenceManager
	if err := pm.CreateSnapshot(cs.cache); err != nil {
		t.Fatal(err)
	}
	if err := pm.CompactWAL(); err != nil {
		t.Fatal(err)
	}
	cs.Close()
	recovered := open()
	verify(recovered)
	recovered.Close()
	snapshots, err := filepath.Glob(filepath.Join(dir, "snapshot-*.wal"))
	if err != nil || len(snapshots) != 1 {
		t.Fatal(snapshots, err)
	}
	data, err := os.ReadFile(snapshots[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "cache.wal"), data, 0600); err != nil {
		t.Fatal(err)
	}
	restored := open()
	verify(restored)
	restored.cache.Set("", "fresh", 0)
	if err = restored.repairPeer(context.Background(), peer); err != nil {
		t.Fatal(err)
	}
	if v, _ := target.cache.Get(""); v != "fresh" {
		t.Fatal("disk entry shadowed a newer write", v)
	}
}

func TestColdEvictionAndFailedSpill(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Cache.MaxItems = 1
	cfg.Cache.VersionBudget = 425
	cfg.Security.PeerToken = "replica"
	cs, err := OpenConfiguredCacheServer(nil, cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	c := cs.cache
	initial, _, err := c.change("a", replaceValue([]byte("first"), 0))
	if err != nil {
		t.Fatal(err)
	}
	c.Set("b", "2", 0)
	c.Set("c", "3", 0)
	if c.cold == nil || cs.sample("a", false).Present {
		t.Fatal("expected an evicted revision")
	}
	if err := c.applyReplica(initial); err != nil {
		t.Fatal(err)
	}
	if v, _ := c.Get("a"); v != "first" {
		t.Fatal("equal revision failed to restore bytes", v)
	}
	if err := c.cold.db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.change("d", replaceValue(nil, 0)); err == nil {
		t.Fatal("ignored failed spill")
	}
	if v, _ := c.Get("a"); v != "first" {
		t.Fatal("failed spill modified live data")
	}
	if _, _, _, err := cs.Read(context.Background(), "missing", ONE); err == nil {
		t.Fatal("lost index treated as absence")
	}
}

func TestLocalPipelineBoundaries(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Security.AuthTokens = []string{"client"}
	cs, err := OpenConfiguredCacheServer(nil, cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cs.Close)
	c, err := net.Dial("tcp", startRESP(t, cs, ONE))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	checkWire(t, c, respWire("SET", "k", "bad")+respWire("AUTH", "client")+respWire("GET", "k"), noAuth+"\r\n+OK\r\n$-1\r\n")
	get := respWire("GET", "k")
	// A partial frame after a complete request must not hold its reply.
	checkWire(t, c, respWire("SET", "k", "v")+get[:len(get)-2], "+OK\r\n")
	checkWire(t, c, "\r\n"+respWire("SET", "k", "n")+get+respWire("DEL", "k")+get,
		"$1\r\nv\r\n+OK\r\n$1\r\nn\r\n:1\r\n$-1\r\n")
	checkWire(t, c, strings.Repeat(get, 33)+respWire("HSET", "k", "a", "b")+get,
		strings.Repeat("$-1\r\n", 33)+":1\r\n-"+errWrongType.Error()+"\r\n")
	big := strings.Repeat("z", 16384)
	checkWire(t, c, respWire("SET", "k", big)+get+respWire("DEL", "k"), "+OK\r\n$16384\r\n"+big+"\r\n:1\r\n")
}

func TestLocalPipelineRateLimit(t *testing.T) {
	cs := NewCacheServer(nil)
	t.Cleanup(cs.Close)
	cs.rateLimiter = NewRateLimiter(2, 0)
	c, err := net.Dial("tcp", startRESP(t, cs, ONE))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	checkWire(t, c, respWire("SET", "k", "x")+respWire("GET", "k")+respWire("DEL", "k"), "+OK\r\n$1\r\nx\r\n-ERR rate limit exceeded\r\n")
	if v, _ := cs.cache.Get("k"); v != "x" {
		t.Fatal("rejected command modified the cache")
	}
}

func TestRaftUnrelatedKeysProgress(t *testing.T) {
	lab := newRaftLab(t, 3, RaftOptions{})
	for i := range lab.servers {
		lab.start(i)
	}
	g := lab.servers[lab.leader()].raft
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	// Hold a real mutation between reading its key and proposing a write.
	blocked := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	done := make(chan error, 1)
	go func() {
		_, _, err := g.change(ctx, "busy", func(record, bool) (record, bool, error) {
			close(blocked)
			<-release
			return record{Value: []byte("one")}, true, nil
		})
		done <- err
	}()
	select {
	case <-blocked:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	key := "independent"
	stripe := func(k string) uint64 { return maphash.String(g.seed, k) % uint64(len(g.writers)) }
	for stripe(key) == stripe("busy") {
		key += "x"
	}
	completed := make(chan error, 1)
	go func() {
		if _, _, err := g.change(ctx, key, replaceValue([]byte("two"), 0)); err != nil {
			completed <- err
			return
		}
		r, ok, err := g.read(ctx, key)
		if !ok || string(r.Value) != "two" {
			err = fmt.Errorf("read after commit: %q %v", r.Value, err)
		}
		completed <- err
	}()
	select {
	case err := <-completed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("unrelated operation stalled")
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
