package src

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/raft"
)

// ValidateListeners checks both protocols before opening either socket.
func ValidateListeners(cfg SecurityConfig, addresses ...string) error {
	if cfg.EnableEncryption || cfg.EncryptionKey != "" {
		return errors.New("security.enable_encryption and security.encryption_key are library-only options. Use persistence.encryption_key_file for the WAL")
	}
	for i, addr := range addresses {
		if i > 0 && addr == "" {
			continue
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			return fmt.Errorf("invalid listen address %q", addr)
		}
		if !loopback(host) && (cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" || len(cfg.AuthTokens) == 0 || strings.TrimSpace(cfg.AuthTokens[0]) == "") {
			return fmt.Errorf("non-loopback listener %q requires TLS and a client token", addr)
		}
	}
	return nil
}

// ApplyRuntimeConfig runs once during startup, before accepting requests.
func (cs *CacheServer) ApplyRuntimeConfig(c *Config) error {
	if c.Server.ReadTimeout <= 0 || c.Server.WriteTimeout <= 0 || c.Server.MaxHeaderBytes <= 0 || c.Server.RateLimitRPS <= 0 || c.Cache.DefaultTTL < 0 {
		return errors.New("require positive HTTP timeouts, header limit and rate, and a nonnegative default TTL")
	}
	if c.Persistence.EncryptionKeyFile != "" && (!c.Persistence.Enabled || cs.raft != nil) {
		return errors.New("persistence.encryption_key_file requires WAL mode")
	}
	if cs.raft != nil {
		defaults := DefaultConfig().Cache
		if c.Cache.MaxItems != defaults.MaxItems || c.Cache.MaxSize != defaults.MaxSize || c.Cache.EvictionPolicy != defaults.EvictionPolicy {
			return errors.New("Raft requires default cache limits and policy on every voter")
		}
	}
	cs.config.Cache.DefaultTTL = c.Cache.DefaultTTL
	cs.rateLimiter = NewRateLimiter(c.Server.RateLimitRPS, c.Server.RateLimitRPS)
	return nil
}

func (cs *CacheServer) LiveHandler(w http.ResponseWriter, r *http.Request) {
	cs.probe(w, r, false, false)
}
func (cs *CacheServer) ReadyHandler(w http.ResponseWriter, r *http.Request) {
	cs.probe(w, r, true, false)
}
func (cs *CacheServer) LeaderReadyHandler(w http.ResponseWriter, r *http.Request) {
	cs.probe(w, r, true, true)
}

func (cs *CacheServer) probe(w http.ResponseWriter, r *http.Request, ready, leaderOnly bool) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if cs.ctx.Err() != nil || (ready && !cs.ready(r.Context(), leaderOnly)) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (cs *CacheServer) ready(ctx context.Context, leaderOnly bool) bool {
	if pm := cs.cache.persistenceManager; pm != nil {
		pm.mu.Lock()
		ok := pm.failed == nil && pm.walFile != nil
		pm.mu.Unlock()
		if !ok {
			return false
		}
	}
	g := cs.raft
	if g == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if g.node.State() == raft.Leader {
		g.gate.RLock()
		defer g.gate.RUnlock()
		_, err := g.verify(ctx)
		return err == nil && ctx.Err() == nil
	}
	if leaderOnly {
		return false
	}
	res, err := cs.toLeader(ctx, "/readyz", http.MethodGet, nil)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusOK
}
