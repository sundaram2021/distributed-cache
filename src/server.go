package src

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// RateLimiter implements a simple token bucket rate limiter
type RateLimiter struct {
	tokens     int
	maxTokens  int
	refillRate int
	lastRefill time.Time
	mu         sync.Mutex
}

// NewRateLimiter creates a new rate limiter
func NewRateLimiter(maxTokens, refillRate int) *RateLimiter {
	return &RateLimiter{
		tokens:     maxTokens,
		maxTokens:  maxTokens,
		refillRate: refillRate,
		lastRefill: time.Now(),
	}
}

// Allow checks if a request is allowed
func (rl *RateLimiter) Allow() bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	elapsed := now.Sub(rl.lastRefill)
	tokensToAdd := int(elapsed.Seconds()) * rl.refillRate

	if tokensToAdd > 0 {
		rl.tokens += tokensToAdd
		if rl.tokens > rl.maxTokens {
			rl.tokens = rl.maxTokens
		}
		rl.lastRefill = now
	}

	if rl.tokens > 0 {
		rl.tokens--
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
	cs.start(5 * time.Second)
	return cs
}

// Build the membership before starting any background work.
func newCacheServer(peers []string, id string) *CacheServer {
	config := DefaultConfig()
	config.Cluster.NodeID = id
	ctx, cancel := context.WithCancel(context.Background())
	cs := &CacheServer{
		ctx:    ctx,
		cancel: cancel,
		cache:  NewCache(config.Cache.MaxItems),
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

func (cs *CacheServer) handleSet(r *http.Request) (int, string) {
	if !cs.rateLimiter.Allow() {
		return http.StatusTooManyRequests, "Rate limit exceeded"
	}
	var req writeRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxFrame)).Decode(&req); err != nil {
		return http.StatusBadRequest, "Invalid JSON write"
	}
	if len(req.Key) > maxKeyBytes || len(req.Value) > maxValueBytes || req.TTL > math.MaxInt64/int64(time.Second) {
		return http.StatusBadRequest, "Invalid key, value or TTL"
	}
	ttl := cs.config.Cache.DefaultTTL
	if req.TTL > 0 {
		ttl = time.Duration(req.TTL) * time.Second
	}
	if ttl > time.Duration(math.MaxInt64-time.Now().UnixNano()) {
		return http.StatusBadRequest, "TTL too large"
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
			_, _, err = cs.cache.change(req.Key, replaceValue([]byte(req.Value), time.Now().Add(ttl).UnixNano()))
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
	if r.Header.Get(forwardedSetHeader) != "true" {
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

	_, _, err = cs.coordinate(r.Context(), req.Key, replaceValue([]byte(req.Value), time.Now().Add(ttl).UnixNano()), level)
	if err != nil {
		return http.StatusServiceUnavailable, err.Error()
	}
	return http.StatusOK, ""
}

// The HTTP and RESP front ends share the same durable write and fanout.
func (cs *CacheServer) coordinate(ctx context.Context, key string, mutate mutation, level ConsistencyLevel) (record, bool, error) {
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
	} else if err := json.NewDecoder(io.LimitReader(r.Body, maxKeyBytes*6+1024)).Decode(&req); err != nil {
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
	// Rate limiting
	if !cs.rateLimiter.Allow() {
		http.Error(w, "Rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	start := time.Now()
	defer func() {
		cs.metrics.RecordHTTPRequest(r.Method, "/get", time.Since(start), 200)
	}()

	key := r.URL.Query().Get("key")
	consistencyLevel, _ := ParseConsistencyLevel(r.Header.Get(consistencyHeader))

	targetNodes := cs.hash.GetNodes(key, cs.config.Cluster.ReplicationFactor)
	if len(targetNodes) == 0 {
		http.Error(w, "No available nodes", http.StatusServiceUnavailable)
		return
	}

	// Check if current node has the data
	// The peer names its own address "self", so hash rings may disagree.
	// A second hop would risk bouncing a miss between nodes.
	forwarded := r.Header.Get(forwardedGetHeader) == "true"
	handleLocally := forwarded
	for _, node := range targetNodes {
		if node.Addr == "self" {
			handleLocally = true
			break
		}
	}

	// A known tombstone or expiry must not be turned into a stale read by
	// forwarding a miss to a peer that has not yet received that revision.
	cs.cache.mu.RLock()
	dead := cs.cache.versions[key].dead()
	cs.cache.mu.RUnlock()
	if dead {
		http.NotFound(w, r)
		return
	}
	if handleLocally {
		value, found := cs.cache.Get(key)
		if !found {
			// Try to get from replicas based on consistency level
			if !forwarded && consistencyLevel != ONE {
				value, found = cs.getFromReplicas(key, targetNodes)
			}
			if !found {
				http.NotFound(w, r)
				return
			}
		}
		err := json.NewEncoder(w).Encode(map[string]string{"value": value})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	} else {
		// Forward to primary node
		primaryNode := targetNodes[0]
		cs.forwardGetRequest(primaryNode, r, w)
	}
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

func (cs *CacheServer) forwardGetRequest(targetNode *Node, r *http.Request, w http.ResponseWriter) {
	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConnsPerHost: 100,
		},
		Timeout: 5 * time.Second,
	}

	getURL := fmt.Sprintf("%s%s?%s", targetNode.Addr, r.URL.Path, r.URL.RawQuery)
	req, err := http.NewRequest("GET", getURL, nil)
	if err != nil {
		log.Printf("Failed to create forward request: %v", err)
		http.Error(w, "Forward request failed", http.StatusInternalServerError)
		return
	}

	req.Header.Set(forwardedGetHeader, "true")
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("Failed to forward request to node %s: %v", targetNode.Addr, err)
		http.Error(w, "Forward request failed", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()

	// Copy response
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (cs *CacheServer) getFromReplicas(key string, nodes []*Node) (string, bool) {
	// Try to get from other replica nodes
	for _, node := range nodes {
		if node.Addr != "self" {
			client := &http.Client{Timeout: 2 * time.Second}
			req, err := http.NewRequest(http.MethodGet, node.Addr+"/get?key="+url.QueryEscape(key), nil)
			if err != nil {
				continue
			}
			req.Header.Set(forwardedGetHeader, "true")
			resp, err := client.Do(req)
			if err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var result map[string]string
					if json.NewDecoder(resp.Body).Decode(&result) == nil {
						return result["value"], true
					}
				}
			}
		}
	}
	return "", false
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
				client := &http.Client{Timeout: 3 * time.Second}
				resp, err := client.Get(peer + "/health")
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
