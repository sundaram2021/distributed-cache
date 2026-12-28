package src

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// RateLimiter implements a simple token bucket rate limiter
type RateLimiter struct {
	tokens     float64
	maxTokens  int
	refillRate int
	lastRefill time.Time
	mu         sync.Mutex
}

// NewRateLimiter creates a new rate limiter
func NewRateLimiter(maxTokens, refillRate int) *RateLimiter {
	return &RateLimiter{
		tokens:     float64(maxTokens),
		maxTokens:  maxTokens,
		refillRate: refillRate,
		lastRefill: time.Now(),
	}
}

// Allow checks if a request is allowed
func (rl *RateLimiter) Allow() bool { return rl.take(1) }
func (rl *RateLimiter) take(n int) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	rl.tokens = math.Min(float64(rl.maxTokens), rl.tokens+now.Sub(rl.lastRefill).Seconds()*float64(rl.refillRate))
	rl.lastRefill = now
	if rl.tokens >= float64(n) {
		rl.tokens -= float64(n)
		return true
	}
	return false
}

const replicationHeader = "X-Replication-Request"
const forwardedSetHeader = "X-Forwarded-Set"
const forwardedGetHeader = "X-Forwarded-Get"
const consistencyHeader = "X-Consistency-Level"

type ConsistencyLevel int

const (
	ONE ConsistencyLevel = iota
	QUORUM
	ALL
)

type CacheServer struct {
	raft        *raftGroup
	cache       *Cache
	peers       []string
	hash        *Hash
	config      *Config
	writeClient *http.Client
	metrics     *MetricsCollector
	rateLimiter *RateLimiter
	security    *SecurityManager
	cluster     *ClusterManager
	ctx         context.Context
	cancel      context.CancelFunc
	background  sync.WaitGroup
	closeOnce   sync.Once
	// Serialize writes to a key through the requested acknowledgement
	// threshold. Incoming replica writes only take the cache lock.
	writers [64]sync.Mutex
}

func NewCacheServer(peers []string) *CacheServer {
	return NewCacheServerWithID(peers, "")
}

func NewCacheServerWithID(peers []string, id string) *CacheServer {
	cs := newCacheServer(peers, id)
	cs.cache.localOnly = len(cs.peers) == 1
	cs.start(5 * time.Second)
	return cs
}

// Build the membership before starting any background work.
func newCacheServer(peers []string, id string) *CacheServer {
	return configuredServer(peers, id, DefaultConfig())
}
func configuredServer(peers []string, id string, input *Config) *CacheServer {
	config := DefaultConfig()
	config.Cache = input.Cache
	config.Cluster.NodeID = id
	ctx, cancel := context.WithCancel(context.Background())
	cs := &CacheServer{
		ctx:    ctx,
		cancel: cancel,
		cache:  configuredCache(&config.Cache, input.Server.CompressionLevel),
		hash:   NewHash(config.Cluster.VirtualNodes),
		config: config,
		writeClient: &http.Client{
			Timeout: 5 * time.Second,
			// A redirect to another node must never count as a second vote.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		rateLimiter: NewRateLimiter(config.Server.RateLimitRPS, config.Server.RateLimitRPS),
	}

	cs.cache.nodeID = id
	// Initialize metrics collector
	cs.metrics = NewMetricsCollector(cs.cache)

	// Initialize security manager
	securityManager, err := NewSecurityManager(&config.Security)
	if err != nil {
		log.Printf("Failed to initialize security: %v", err)
	}
	cs.security = securityManager

	// Initialize cluster manager
	cs.cluster = NewClusterManager(config.Cluster.NodeID, &config.Cluster)
	cs.cluster.client = cs.writeClient

	// The CLI includes "self". Count it and each distinct endpoint exactly once.
	seen := make(map[string]bool)
	for _, addr := range append([]string{"self"}, peers...) {
		peer := strings.TrimRight(strings.TrimSpace(addr), "/")
		if peer == "" || seen[peer] {
			continue
		}
		seen[peer] = true
		cs.peers = append(cs.peers, peer)
		cs.hash.AddNode(Node{ID: peer, Addr: peer, Weight: 1})
		if peer != "self" {
			cs.cluster.AddPeer(peer, peer)
		}
	}

	return cs
}

// SecureSetHandler wraps SetHandler with authentication
func (cs *CacheServer) SecureSetHandler(w http.ResponseWriter, r *http.Request) {
	handler := cs.security.AuthMiddleware(cs.SetHandler, []string{"write"})
	corsHandler := cs.security.CORSMiddleware(handler)
	corsHandler(w, r)
}

// SecureGetHandler wraps GetHandler with authentication
func (cs *CacheServer) SecureGetHandler(w http.ResponseWriter, r *http.Request) {
	handler := cs.security.AuthMiddleware(cs.GetHandler, []string{"read"})
	corsHandler := cs.security.CORSMiddleware(handler)
	corsHandler(w, r)
}

func (cs *CacheServer) SetHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status, message := cs.handleSet(r)
	cs.metrics.RecordHTTPRequest(r.Method, "/set", time.Since(start), status)
	if message != "" {
		http.Error(w, message, status)
		return
	}
	w.WriteHeader(status)
}

type writeRequest struct {
	Key    string  `json:"key"`
	Value  string  `json:"value"`
	TTL    int64   `json:"ttl,omitempty"`
	Record *record `json:"record,omitempty"`
}

// ParseConsistencyLevel validates a write threshold. An empty value selects ONE.
func ParseConsistencyLevel(raw string) (ConsistencyLevel, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "ONE":
		return ONE, nil
	case "QUORUM":
		return QUORUM, nil
	case "ALL":
		return ALL, nil
	default:
		return ONE, errors.New("unknown consistency level")
	}
}

// Limit both payload size and JSON document count. Decode into pointers
// to distinguish an explicit empty string from a missing or null field.
func decodeOne(body io.Reader, limit int64, dst any) error {
	bounded := &io.LimitedReader{R: body, N: limit + 1}
	dec := json.NewDecoder(bounded)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF || bounded.N <= 0 {
		return errors.New("trailing data or request too large")
	}
	return nil
}

func (cs *CacheServer) handleSet(r *http.Request) (int, string) {
	if r.Method != http.MethodPost {
		return http.StatusMethodNotAllowed, "POST required"
	}
	if cs.raft != nil && r.Header.Get(replicationHeader) != "" {
		return http.StatusBadRequest, "replication headers disabled in Raft mode"
	}
	if !cs.rateLimiter.Allow() {
		return http.StatusTooManyRequests, "Rate limit exceeded"
	}
	var input struct {
		Key, Value *string
		TTL        int64
		Record     *record
	}
	if err := decodeOne(r.Body, maxFrame, &input); err != nil || input.Record == nil && (input.Key == nil || input.Value == nil) {
		return http.StatusBadRequest, "Invalid JSON write"
	}
	req := writeRequest{Record: input.Record, TTL: input.TTL}
	if input.Key != nil {
		req.Key = *input.Key
	}
	if input.Value != nil {
		req.Value = *input.Value
	}
	if req.TTL < 0 || len(req.Key) > maxKeyBytes || len(req.Value) > maxValueBytes || req.TTL > math.MaxInt64/int64(time.Second) {
		return http.StatusBadRequest, "Invalid key, value or TTL"
	}
	ttl := cs.config.Cache.DefaultTTL
	if req.TTL > 0 {
		ttl = time.Duration(req.TTL) * time.Second
	}
	if ttl > time.Duration(math.MaxInt64-time.Now().UnixNano()) {
		return http.StatusBadRequest, "TTL too large"
	}
	var expiresAt int64
	if ttl > 0 {
		expiresAt = time.Now().Add(ttl).UnixNano()
	}
	rawLevel := r.Header.Get(consistencyHeader)
	level, err := ParseConsistencyLevel(rawLevel)
	if err != nil {
		return http.StatusBadRequest, "Unknown consistency level"
	}

	if r.Header.Get(replicationHeader) == "true" {
		if level != ONE {
			return http.StatusBadRequest, "Replica requests cannot coordinate synchronous writes"
		}
		if req.Record != nil {
			if !req.Record.valid() {
				return http.StatusBadRequest, "Invalid replication record"
			}
			err = cs.cache.applyReplica(*req.Record)
		} else {
			// Accept simple SET messages from the original protocol.
			_, _, err = cs.cache.change(req.Key, replaceValue([]byte(req.Value), expiresAt))
		}
		if errors.Is(err, errStale) {
			return http.StatusConflict, "Newer revision already stored"
		}
		if err != nil {
			return http.StatusInternalServerError, "Replica write failed"
		}
		return http.StatusOK, ""
	}
	if req.Record != nil {
		return http.StatusBadRequest, "Unexpected replica record"
	}

	// Forward at most once. A forwarded write still needs a coordinator.
	if cs.raft == nil && len(cs.peers) > 1 && r.Header.Get(forwardedSetHeader) != "true" {
		targets := cs.hash.GetNodes(req.Key, cs.config.Cluster.ReplicationFactor)
		if len(targets) == 0 {
			return http.StatusServiceUnavailable, "No available nodes"
		}
		local := false
		for _, target := range targets {
			if target.Addr == "self" {
				local = true
				break
			}
		}
		if !local {
			headers := make(http.Header)
			headers.Set(consistencyHeader, rawLevel)
			headers.Set(forwardedSetHeader, "true")
			data, _ := json.Marshal(req)
			status := cs.postSet(r.Context(), targets[0].Addr, data, headers)
			if status >= 400 {
				return status, "Forwarded write failed"
			}
			return status, ""
		}
	}

	_, _, err = cs.coordinate(r.Context(), req.Key, replaceValue([]byte(req.Value), expiresAt), level)
	if err != nil {
		return http.StatusServiceUnavailable, err.Error()
	}
	return http.StatusOK, ""
}

// The HTTP and RESP front ends share the same durable write and fanout.
func (cs *CacheServer) coordinate(ctx context.Context, key string, mutate mutation, level ConsistencyLevel) (record, bool, error) {
	if cs.raft != nil {
		return cs.raft.change(ctx, key, mutate)
	}
	if len(cs.peers) == 1 {
		return cs.cache.change(key, mutate)
	}
	lock := &cs.writers[cs.hash.hash(key)%uint32(len(cs.writers))]
	lock.Lock()
	defer lock.Unlock()
	r, existed, err := cs.cache.change(key, mutate)
	if err != nil || r.Version.Tick == 0 {
		return r, existed, err
	}
	if len(cs.peers) > 1 {
		data, err := json.Marshal(writeRequest{Record: &r})
		if err != nil {
			return r, existed, err
		}
		if !cs.replicateSet(ctx, data, level) {
			return r, existed, errors.New("insufficient write acknowledgements")
		}
	}
	return r, existed, nil
}

func (cs *CacheServer) DeleteHandler(w http.ResponseWriter, r *http.Request) {
	cs.metrics.HTTPMiddleware(cs.handleDelete, "/delete")(w, r)
}
func (cs *CacheServer) handleDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		http.Error(w, "POST or DELETE required", 405)
		return
	}
	if !cs.rateLimiter.Allow() {
		http.Error(w, "Rate limit exceeded", 429)
		return
	}
	level, err := ParseConsistencyLevel(r.Header.Get(consistencyHeader))
	if err != nil {
		http.Error(w, "Unknown consistency level", 400)
		return
	}
	var req struct {
		Key *string `json:"key"`
	}
	if r.Method == http.MethodDelete && r.URL.Query().Has("key") {
		key := r.URL.Query().Get("key")
		req.Key = &key
	} else if err := decodeOne(r.Body, maxKeyBytes*6+1024, &req); err != nil {
		http.Error(w, "Invalid JSON delete", 400)
		return
	}
	if req.Key == nil || len(*req.Key) > maxKeyBytes {
		http.Error(w, "Invalid key", 400)
		return
	}
	_, existed, err := cs.coordinate(r.Context(), *req.Key, deleteValue, level)
	if err != nil {
		http.Error(w, "Delete failed", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"deleted": existed})
}

// postSet accepts completed writes only. A redirect, 202, or transport
// failure must not count as a replica acknowledging the stored value.
func (cs *CacheServer) postSet(ctx context.Context, peer string, data []byte, headers http.Header) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/set", bytes.NewReader(data))
	if err != nil {
		return http.StatusServiceUnavailable
	}
	req.Header = headers
	req.Header.Set("Content-Type", "application/json")
	resp, err := cs.writeClient.Do(req)
	if err != nil {
		cs.hash.UpdateNodeHealth(peer, false)
		return http.StatusServiceUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		cs.hash.UpdateNodeHealth(peer, true)
		return resp.StatusCode
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode
	}
	return http.StatusServiceUnavailable
}

func (cs *CacheServer) replicateSet(ctx context.Context, data []byte, level ConsistencyLevel) bool {
	// Membership is fixed for this server. Unhealthy peers cannot shrink the
	// majority. The local cache has already acknowledged one write.
	needed := cs.getRequiredSuccesses(level) - 1
	pending := 0
	results := make(chan bool, len(cs.peers))
	for _, peer := range cs.peers {
		if peer == "self" {
			continue
		}
		pending++
		go func(peer string) {
			// ONE and QUORUM may return before all replicas finish. Each
			// request has its own client timeout and one buffered result slot.
			headers := make(http.Header)
			headers.Set(replicationHeader, "true")
			status := cs.postSet(cs.ctx, peer, data, headers)
			results <- status == http.StatusOK || status == http.StatusNoContent
		}(peer)
	}

	for needed > 0 && pending >= needed {
		select {
		case ok := <-results:
			pending--
			if ok {
				needed--
			}
		case <-ctx.Done():
			return false
		}
	}
	return needed == 0
}

func (cs *CacheServer) GetHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	status := http.StatusOK
	defer func() { cs.metrics.RecordHTTPRequest(r.Method, "/get", time.Since(start), status) }()
	if !cs.rateLimiter.Allow() {
		status = http.StatusTooManyRequests
		http.Error(w, "Rate limit exceeded", status)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		status = 405
		http.Error(w, "GET or HEAD required", status)
		return
	}
	key := r.URL.Query().Get("key")
	level, err := ParseConsistencyLevel(r.Header.Get(consistencyHeader))
	if err != nil || !r.URL.Query().Has("key") || len(key) > maxKeyBytes {
		status = 400
		http.Error(w, "Invalid consistency level or key", status)
		return
	}
	if r.Header.Get(forwardedGetHeader) == "true" {
		level = ONE
	}
	value, _, ok, err := cs.Read(r.Context(), key, level)
	if errors.Is(err, errWrongType) {
		status = http.StatusConflict
		http.Error(w, "Use RESP to read collection values", status)
		return
	}
	if err != nil {
		status = 503
		http.Error(w, err.Error(), status)
		return
	}
	if !ok {
		status = 404
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"value": string(value)})
}

// Helper methods

func (cs *CacheServer) getRequiredSuccesses(level ConsistencyLevel) int {
	switch level {
	case ONE:
		return 1
	case QUORUM:
		return (len(cs.peers) / 2) + 1
	case ALL:
		return len(cs.peers)
	default:
		return 1
	}
}

func (cs *CacheServer) startHealthMonitoring() {
	ticker := time.NewTicker(cs.config.Cluster.HealthCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			cs.checkNodeHealth()
		case <-cs.ctx.Done():
			return
		}
	}
}

func (cs *CacheServer) checkNodeHealth() {
	for _, peer := range cs.peers {
		if peer != "self" {
			go func(peer string) {
				resp, err := cs.writeClient.Get(peer + "/health")
				healthy := err == nil && resp.StatusCode == http.StatusOK
				if resp != nil {
					resp.Body.Close()
				}

				cs.hash.UpdateNodeHealth(peer, healthy)
			}(peer)
		}
	}
}

// HealthHandler provides a health check endpoint
func (cs *CacheServer) HealthHandler(w http.ResponseWriter, r *http.Request) {
	stats := cs.cache.GetStats()
	health := map[string]interface{}{
		"status":    "healthy",
		"timestamp": time.Now().Unix(),
		"stats":     stats,
		"nodes":     cs.hash.GetHealthyNodeCount(),
	}
	if cs.raft != nil {
		health["raft"] = cs.raft.status()
		health["nodes"] = len(cs.peers)
	}
	if pm := cs.cache.persistenceManager; pm != nil {
		pm.mu.Lock()
		if pm.walFile != nil {
			if info, err := pm.walFile.Stat(); err == nil {
				health["wal"] = map[string]any{"bytes": info.Size(), "compactions": pm.compactions, "compact_at": pm.compactAt}
			}
		}
		if pm.failed != nil {
			health["status"] = "storage_error"
		}
		pm.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(health)
}

// StatsHandler provides cache statistics
func (cs *CacheServer) StatsHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	defer func() {
		cs.metrics.RecordHTTPRequest(r.Method, "/stats", time.Since(start), 200)
	}()

	stats := cs.cache.GetStats()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

// MetricsHandler provides Prometheus-style metrics
func (cs *CacheServer) MetricsHandler(w http.ResponseWriter, r *http.Request) {
	cs.metrics.MetricsHandler(w, r)
}

// DetailedMetricsHandler provides detailed JSON metrics
func (cs *CacheServer) DetailedMetricsHandler(w http.ResponseWriter, r *http.Request) {
	cs.metrics.JSONMetricsHandler(w, r)
}

// ClusterStatusHandler provides cluster status
func (cs *CacheServer) ClusterStatusHandler(w http.ResponseWriter, r *http.Request) {
	cs.cluster.ClusterStatusHandler(w, r)
}

// ClusterVoteHandler handles cluster vote requests
func (cs *CacheServer) ClusterVoteHandler(w http.ResponseWriter, r *http.Request) {
	cs.cluster.VoteHandler(w, r)
}

// ClusterHeartbeatHandler handles cluster heartbeat messages
func (cs *CacheServer) ClusterHeartbeatHandler(w http.ResponseWriter, r *http.Request) {
	cs.cluster.HeartbeatHandler(w, r)
}
