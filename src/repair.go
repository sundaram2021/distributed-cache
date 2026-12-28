package src

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// OpenCacheServer completes recovery before exposing a node or starting
// health checks. WALDir must belong to exactly one running server.
func OpenCacheServer(peers []string, id string, persistence PersistenceConfig, interval time.Duration) (*CacheServer, error) {
	return OpenCacheServerWithSecurity(peers, id, persistence, interval, SecurityConfig{})
}

func OpenCacheServerWithSecurity(peers []string, id string, persistence PersistenceConfig, interval time.Duration, security SecurityConfig) (*CacheServer, error) {
	cfg := DefaultConfig()
	cfg.Cluster.NodeID = id
	cfg.Persistence = persistence
	cfg.Security = security
	return OpenConfiguredCacheServer(peers, cfg, interval)
}

// OpenConfiguredCacheServer applies storage limits before replaying the WAL.
func OpenConfiguredCacheServer(peers []string, cfg *Config, interval time.Duration) (*CacheServer, error) {
	id, persistence, security := cfg.Cluster.NodeID, cfg.Persistence, cfg.Security
	c := cfg.Cache
	if c.MaxItems < 1 || c.MaxSize < 1 || c.VersionBudget < 1 || c.CleanupInterval <= 0 || c.CompressionThreshold < 0 || cfg.Server.CompressionLevel < -2 || cfg.Server.CompressionLevel > 9 {
		return nil, errors.New("invalid cache limits, cleanup interval or compression parameter")
	}
	switch c.EvictionPolicy {
	case "LRU", "LFU", "TTL", "Random":
	default:
		return nil, errors.New("eviction_policy must be LRU, LFU, TTL or Random")
	}
	if interval < 0 {
		return nil, errors.New("negative repair interval")
	}
	if len(id) > 1024 {
		return nil, errors.New("node ID too long")
	}
	cs := configuredServer(peers, id, cfg)
	if err := cs.ApplyRuntimeConfig(cfg); err != nil {
		cs.Close()
		return nil, err
	}
	if err := cs.configureSecurity(security); err != nil {
		cs.Close()
		return nil, err
	}
	pm, err := NewPersistenceManager(&persistence)
	if err != nil {
		cs.Close()
		return nil, fmt.Errorf("open WAL: %w", err)
	}
	cs.cache.persistenceManager = pm
	// Durable nodes preserve deletion history for WAL snapshots and replay.
	cs.cache.localOnly = len(cs.peers) == 1 && security.PeerToken == "" && pm == nil
	if err := pm.LoadFromWAL(cs.cache); err != nil {
		cs.Close()
		return nil, fmt.Errorf("recover WAL: %w", err)
	}
	cs.start(interval)
	return cs, nil
}

func (cs *CacheServer) start(interval time.Duration) {
	cs.cluster.Start()
	cs.background.Add(1)
	go func() { defer cs.background.Done(); cs.startHealthMonitoring() }()
	if interval <= 0 {
		return
	}
	for _, peer := range cs.peers {
		if peer == "self" {
			continue
		}
		cs.background.Add(1)
		go func() {
			defer cs.background.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-cs.ctx.Done():
					return
				case <-ticker.C:
					_ = cs.repairPeer(cs.ctx, peer)
				}
			}
		}()
	}
}

func (cs *CacheServer) Close() {
	cs.closeOnce.Do(func() {
		cs.cancel()
		if cs.raft != nil {
			cs.raft.close()
		}
		cs.cluster.Stop()
		cs.background.Wait()
		cs.writeClient.CloseIdleConnections()
		cs.cache.Stop()
	})
}

type hint struct {
	Key     []byte
	Version version
}

const repairBatch = 64

// RepairHandler only answers whether the caller's candidate is newer.
// Keys and values are never dumped in response to a remote scan.
func (cs *CacheServer) RepairHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	var candidates []hint
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFrame)).Decode(&candidates); err != nil || len(candidates) > repairBatch {
		http.Error(w, "Invalid version batch", 400)
		return
	}
	missing := make([]int, 0)
	cs.cache.mu.RLock()
	for i, h := range candidates {
		m, err := cs.cache.revisionLocked(string(h.Key))
		if err != nil {
			cs.cache.mu.RUnlock()
			http.Error(w, "revision lookup failed", 500)
			return
		}
		if h.Version.compare(m.Version) > 0 {
			missing = append(missing, i)
		}
	}
	cs.cache.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(missing)
}

// Each configured peer receives a bounded manifest request. Values are sent
// only for missing or older versions. A competing newer write always wins,
// including one that arrives between comparing and applying a record.
func (cs *CacheServer) repairPeer(ctx context.Context, peer string) error {
	cs.cache.mu.RLock()
	hints := make([]hint, 0, len(cs.cache.versions))
	for key, m := range cs.cache.versions {
		if cs.cache.items[key] != nil || m.dead() {
			hints = append(hints, hint{Key: []byte(key), Version: m.Version})
		}
	}
	cs.cache.mu.RUnlock()
	if err := cs.sendHints(ctx, peer, hints); err != nil {
		return err
	}
	var after []byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cs.cache.mu.RLock()
		batch, next, err := cs.cache.coldPageLocked(after)
		cs.cache.mu.RUnlock()
		if err != nil {
			return err
		}
		if err = cs.sendHints(ctx, peer, batch); err != nil {
			return err
		}
		if next == nil {
			return nil
		}
		after = next
	}
}

func (cs *CacheServer) sendHints(ctx context.Context, peer string, hints []hint) error {
	for len(hints) > 0 {
		n := min(repairBatch, len(hints))
		batch := hints[:n]
		hints = hints[n:]
		data, err := json.Marshal(batch)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/internal/repair", bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := cs.writeClient.Do(req)
		if err != nil {
			return err
		}
		var missing []int
		err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&missing)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || len(missing) > n {
			return errors.New("invalid repair response")
		}
		for _, i := range missing {
			if i < 0 || i >= n {
				return errors.New("invalid repair index")
			}
			cs.cache.mu.RLock()
			r, live, err := cs.cache.currentLocked(string(batch[i].Key))
			cs.cache.mu.RUnlock()
			if err != nil {
				return err
			}
			if !live && !r.dead() {
				continue
			}
			payload, err := json.Marshal(writeRequest{Record: &r})
			if err != nil {
				return err
			}
			headers := make(http.Header)
			headers.Set(replicationHeader, "true")
			status := cs.postSet(ctx, peer, payload, headers)
			if status != 200 && status != 204 && status != 409 {
				return fmt.Errorf("repair returned HTTP %d", status)
			}
		}
	}
	return nil
}
