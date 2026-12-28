package src

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	bolt "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"
)

var errRaftUnavailable = errors.New("raft leader or majority unavailable")
var errRaftCapacity = errors.New("raft cache full")

type raftGroup struct {
	node        *raft.Raft
	store       *bolt.BoltStore
	net         *raft.NetworkTransport
	stream      *raftStream
	id          string
	snapshots   raft.SnapshotStore
	adminToken  string
	catalog     raft.Configuration
	catalogHash string
	state       *committedCache
	// Only the leader runs mutations. A barrier at the start of each term
	// commits an entry in this term and drains replay before serving clients.
	gate         sync.RWMutex // membership changes exclude all data operations
	seed         maphash.Seed
	writers      [256]sync.Mutex
	probe        sync.Mutex
	started      atomic.Uint64
	readyTerm    atomic.Uint64
	verifiedTerm uint64 // protected by probe
}

func parseMembers(spec, id string) (raft.Configuration, []string, string, error) {
	return parseCatalog(spec, id, "")
}

// Bootstrap IDs determine the cluster identity. Additional origins only
// authorize transport destinations. Their voting rights come from Raft.
func parseCatalog(spec, id, bootstrap string) (raft.Configuration, []string, string, error) {
	var membership raft.Configuration
	var peers []string
	var local string
	seenID, seenURL := map[string]bool{}, map[string]bool{}
	for _, pair := range strings.Split(spec, ",") {
		name, origin, found := strings.Cut(strings.TrimSpace(pair), "=")
		origin = strings.TrimSuffix(origin, "/")
		u, err := url.Parse(origin)
		if !found || !validServerID(name) || err != nil ||
			(u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.Port() == "" ||
			u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
			!loopback(u.Hostname()) && u.Scheme != "https" || seenID[name] || seenURL[strings.ToLower(origin)] {
			return membership, nil, "", errors.New("expected distinct id=http[s]://host:port Raft members, HTTPS outside loopback")
		}
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return membership, nil, "", errors.New("invalid Raft port")
		}
		seenID[name], seenURL[strings.ToLower(origin)] = true, true
		membership.Servers = append(membership.Servers, raft.Server{Suffrage: raft.Voter, ID: raft.ServerID(name), Address: raft.ServerAddress(origin)})
		if name == id {
			local = origin
		} else {
			peers = append(peers, origin)
		}
	}
	if local == "" || len(membership.Servers) < 3 || (bootstrap == "" && len(membership.Servers)%2 == 0) {
		return membership, nil, "", errors.New("include the local -node-id in an odd group of at least three voters")
	}
	sort.Slice(membership.Servers, func(i, j int) bool { return membership.Servers[i].ID < membership.Servers[j].ID })
	return membership, peers, local, nil
}

// IDs are also used as HTTP header values on internal requests.
func validServerID(name string) bool {
	return name != "" && len(name) <= 128 && strings.IndexFunc(name, func(r rune) bool {
		return r < '!' || r > '~' || r == ',' || r == '='
	}) < 0
}

func configHash(config raft.Configuration) string {
	members, _ := json.Marshal(config.Servers)
	return fmt.Sprintf("%x", sha256.Sum256(members))
}

// RaftOptions enables membership administration. The bootstrap group remains
// the same for the lifetime of the cluster, including after replacements.
type RaftOptions struct {
	Bootstrap  string
	AdminToken string
}

// OpenRaftServer starts an all-voter group with no administrative endpoints.
func OpenRaftServer(spec, id, dir string, security SecurityConfig) (*CacheServer, error) {
	return OpenRaftServerWithOptions(spec, id, dir, security, RaftOptions{})
}

// OpenRaftServerWithOptions starts a node using only Raft for persistence and
// replication. Nodes outside the initial group wait for an explicit join.
func OpenRaftServerWithOptions(spec, id, dir string, security SecurityConfig, opts RaftOptions) (*CacheServer, error) {
	catalog, peers, local, err := parseCatalog(spec, id, opts.Bootstrap)
	if err != nil {
		return nil, err
	}
	config, err := initialVoters(catalog, opts.Bootstrap)
	if err != nil {
		return nil, err
	}
	if security.PeerToken == "" || dir == "" {
		return nil, errors.New("Raft requires a shared peer token and a separate -raft-dir per voter")
	}
	if t := opts.AdminToken; t != "" && (t == security.PeerToken || slices.Contains(security.AuthTokens, t) ||
		strings.TrimSpace(t) != t || strings.ContainsAny(t, "\r\n")) {
		return nil, errors.New("Raft administration requires a distinct single-line token")
	}
	if strings.HasPrefix(local, "https://") != (security.TLSCertFile != "") {
		return nil, errors.New("local Raft origin must match the HTTP listener TLS settings")
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	cs := newCacheServer(peers, id)
	g := &raftGroup{
		id: id, seed: maphash.MakeSeed(), adminToken: opts.AdminToken, catalog: catalog, catalogHash: configHash(catalog),
		state: &committedCache{cache: cs.cache, items: make(map[string]record)},
	}
	cs.raft = g
	opened := false
	defer func() {
		if !opened {
			cs.Close()
		}
	}()
	if err = cs.configureSecurity(security); err != nil {
		return nil, err
	}
	g.store, err = bolt.New(bolt.Options{Path: filepath.Join(dir, "raft.db"), BoltOptions: &bbolt.Options{Timeout: 300 * time.Millisecond}})
	if err != nil {
		return nil, fmt.Errorf("opening raft.db: %w", err)
	}
	snaps, err := raft.NewFileSnapshotStore(dir, 2, os.Stderr)
	if err != nil {
		return nil, err
	}
	existing, err := raft.HasExistingState(g.store, g.store, snaps)
	if err != nil {
		return nil, err
	}
	g.snapshots = snaps
	groupID := configHash(config)
	identity := []byte(groupID + "/" + id)
	key := []byte("cache.voter.v1")
	saved, err := g.store.Get(key)
	if !existing && errors.Is(err, bolt.ErrKeyNotFound) {
		if err = g.store.Set(key, identity); err != nil {
			return nil, err
		}
	} else if err != nil || !bytes.Equal(saved, identity) {
		return nil, errors.New("raft.db belongs to a different node or membership")
	}
	// Older installations bound the address implicitly in the bootstrap hash.
	addressKey := []byte("cache.address.v1")
	savedAddress, err := g.store.Get(addressKey)
	if errors.Is(err, bolt.ErrKeyNotFound) {
		if err = g.store.Set(addressKey, []byte(local)); err != nil {
			return nil, err
		}
	} else if err != nil || string(savedAddress) != local {
		return nil, errors.New("raft.db belongs to a different origin")
	}
	g.stream = newRaftStream(local, groupID, cs.writeClient.Transport.(*peerTransport))
	g.net = raft.NewNetworkTransport(g.stream, 3, 3*time.Second, os.Stderr)
	cfg := raft.DefaultConfig()
	cfg.LocalID = raft.ServerID(id)
	cfg.LogLevel = "WARN"
	cfg.SnapshotThreshold = 256
	cfg.SnapshotInterval = 20 * time.Second
	cfg.TrailingLogs = 64
	// The original voters may start in any order. An empty joining node
	// never bootstraps, even if it restarts before its first replication.
	if _, seed := findServer(config, id); seed && !existing {
		if err = raft.BootstrapCluster(cfg, g.store, g.store, snaps, g.net, config); err != nil {
			return nil, err
		}
	}
	g.node, err = raft.NewRaft(cfg, g.state, g.store, g.store, snaps, g.net)
	if err != nil {
		return nil, err
	}
	active := g.node.GetConfiguration()
	if err = active.Error(); err != nil {
		return nil, err
	}
	for _, member := range active.Configuration().Servers {
		if allowed, ok := findServer(catalog, string(member.ID)); !ok || member.Address != allowed.Address {
			return nil, errors.New("persisted Raft membership conflicts with -raft-members")
		}
	}
	opened = true
	return cs, nil
}

func (g *raftGroup) close() {
	if g.net != nil {
		g.net.Close()
	}
	if g.node != nil {
		g.node.Shutdown().Error()
	}
	if g.store != nil {
		g.store.Close()
	}
}

func (g *raftGroup) status() map[string]any {
	_, leader := g.node.LeaderWithID()
	return map[string]any{"id": g.id, "mode": "raft", "state": g.node.State().String(), "leader": leader,
		"term": g.node.CurrentTerm(), "commit_index": g.node.CommitIndex(), "applied_index": g.node.AppliedIndex()}
}

func (g *raftGroup) serveStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(g.status())
}

// Requests that are already waiting when the next probe starts may share
// its result. A caller arriving during a probe must wait for a later one.
// No lease, cached time window or background verification is involved.
func (g *raftGroup) verify(ctx context.Context) (uint64, error) {
	seen := g.started.Load()
	g.probe.Lock()
	defer g.probe.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	term := g.node.CurrentTerm()
	if g.node.State() != raft.Leader {
		return 0, errRaftUnavailable
	}
	if term != g.readyTerm.Load() {
		if g.node.Barrier(2*time.Second).Error() != nil {
			return 0, errRaftUnavailable
		}
		g.readyTerm.Store(term)
		g.verifiedTerm = 0
	}
	if seen == g.started.Load() || g.verifiedTerm != term {
		g.started.Add(1)
		g.verifiedTerm = 0
		if g.node.VerifyLeader().Error() != nil {
			return 0, errRaftUnavailable
		}
		g.verifiedTerm = term
	}
	if !g.leads(term) {
		return 0, errRaftUnavailable
	}
	return term, ctx.Err()
}

func (g *raftGroup) leads(term uint64) bool {
	return g.node.State() == raft.Leader && g.node.CurrentTerm() == term
}

func (g *raftGroup) read(ctx context.Context, key string) (record, bool, error) {
	g.gate.RLock()
	defer g.gate.RUnlock()
	term, err := g.verify(ctx)
	if err != nil {
		return record{}, false, err
	}
	value, ok := g.state.get(key, true)
	if !g.leads(term) {
		return record{}, false, errRaftUnavailable
	}
	return value, ok, nil
}

func (g *raftGroup) change(ctx context.Context, key string, mutate mutation) (record, bool, error) {
	if err := ctx.Err(); err != nil {
		return record{}, false, err
	}
	// Keep per-key read/modify/write atomic through Apply. Different stripes
	// can fill the Raft log pipeline while waiting for disk and the network.
	lock := &g.writers[maphash.String(g.seed, key)%uint64(len(g.writers))]
	lock.Lock()
	defer lock.Unlock()
	g.gate.RLock()
	defer g.gate.RUnlock()
	term, err := g.verify(ctx)
	if err != nil {
		return record{}, false, err
	}
	previous, exists := g.state.get(key, false)
	next, write, err := mutate(previous, exists)
	if !g.leads(term) {
		return record{}, false, errRaftUnavailable
	}
	if err != nil || !write {
		return record{}, exists, err
	}
	next.Key = []byte(key)
	next.Version = version{Tick: time.Now().UnixNano(), Origin: g.id}
	if !next.valid() {
		return record{}, exists, errors.New("invalid Raft record")
	}
	data, err := json.Marshal(proposal{Term: term, Record: next})
	if err != nil {
		return record{}, exists, err
	}
	if ctx.Err() != nil {
		return record{}, exists, ctx.Err()
	}
	f := g.node.Apply(data, 2*time.Second)
	if f.Error() != nil {
		g.readyTerm.Store(0)
		return record{}, exists, errRaftUnavailable
	}
	if e, ok := f.Response().(error); ok {
		return record{}, exists, e
	}
	return next, exists, nil
}

// Apply receives immutable post-images. Counters and conditions are
// evaluated once on the leader, never re-evaluated on replay.
type proposal struct {
	Term   uint64
	Record record
}

type committedCache struct {
	cache         *Cache
	items         map[string]record // protected by cache.mu, byte slices immutable
	configuration atomic.Pointer[committedMembership]
}

func (s *committedCache) get(key string, touch bool) (record, bool) {
	c := s.cache
	c.mu.Lock()
	r, ok := s.items[key]
	ok = ok && !r.dead()
	if touch {
		c.stats.Gets++
		if ok {
			c.stats.Hits++
		} else {
			c.stats.Misses++
		}
	}
	c.mu.Unlock() // committed records are immutable
	if !ok {
		return record{}, false
	}
	r.Value = bytes.Clone(r.Value)
	return r, true
}

func weight(r record) int64 { return int64(len(r.Key) + len(r.Value)) }
func (s *committedCache) Apply(log *raft.Log) interface{} {
	var command proposal
	if err := json.Unmarshal(log.Data, &command); err != nil || !command.Record.valid() {
		// Serving a partially applied state would silently lose acknowledged writes.
		panic("invalid committed cache entry")
	}
	if command.Term != log.Term {
		return errRaftUnavailable
	}
	r := command.Record
	c := s.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	key := string(r.Key)
	defer func() { c.stats.CurrentItems = int64(len(s.items)) }()
	if r.Deleted {
		c.currentSize -= weight(s.items[key])
		delete(s.items, key)
		c.stats.Deletes++
		return nil
	}
	fits := func() bool {
		old, found := s.items[key]
		return (found || len(s.items) < c.maxItems) && c.currentSize-weight(old)+weight(r) <= c.maxSize
	}
	if !fits() {
		// All replicas use the leader's timestamp, never local access order,
		// process memory pressure or a follower's wall clock for eviction.
		for k, v := range s.items {
			if v.ExpiresAt != 0 && v.ExpiresAt <= r.Version.Tick {
				c.currentSize -= weight(v)
				delete(s.items, k)
				c.stats.Expired++
			}
		}
		if !fits() {
			return errRaftCapacity
		}
	}
	c.currentSize += weight(r) - weight(s.items[key])
	s.items[key] = r
	c.stats.Sets++
	return nil
}

type cacheSnapshot []record

func (s *committedCache) Snapshot() (raft.FSMSnapshot, error) {
	s.cache.mu.RLock()
	defer s.cache.mu.RUnlock()
	snap := make(cacheSnapshot, 0, len(s.items))
	for _, v := range s.items {
		snap = append(snap, v)
	}
	return snap, nil
}

func (snap cacheSnapshot) Persist(sink raft.SnapshotSink) error {
	enc := json.NewEncoder(sink)
	if err := enc.Encode(len(snap)); err != nil {
		sink.Cancel()
		return err
	}
	for _, r := range snap {
		if err := enc.Encode(r); err != nil {
			sink.Cancel()
			return err
		}
	}
	return sink.Close()
}
func (cacheSnapshot) Release() {}

func (s *committedCache) Restore(input io.ReadCloser) error {
	defer input.Close()
	c := s.cache
	dec := json.NewDecoder(input)
	var n int
	if err := dec.Decode(&n); err != nil || n < 0 || n > c.maxItems {
		return errors.New("invalid snapshot length")
	}
	next := make(map[string]record, n)
	var size int64
	for range n {
		var r record
		if err := dec.Decode(&r); err != nil || !r.valid() || r.Deleted {
			return errors.New("invalid snapshot entry")
		}
		if _, exists := next[string(r.Key)]; exists {
			return errors.New("duplicate snapshot key")
		}
		size += weight(r)
		if size > c.maxSize {
			return errRaftCapacity
		}
		next[string(r.Key)] = r
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing snapshot data")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// A restore replaces the local configuration as well as the cache.
	// Recover the configuration index from Raft snapshot metadata on demand.
	s.configuration.Store(nil)
	s.items = next
	c.currentSize = size
	c.stats.CurrentItems = int64(n)
	return nil
}
