package src

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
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
}

func NewCacheServer(peers []string) *CacheServer {
	return NewCacheServerWithID(peers, "")
}

func NewCacheServerWithID(peers []string, id string) *CacheServer {
	cs := newCacheServer(peers, id)
	go cs.startHealthMonitoring()
	go cs.cluster.Start()
	return cs
}

// Build the membership before starting any background work.
func newCacheServer(peers []string, id string) *CacheServer {
	config := DefaultConfig()
	config.Cluster.NodeID = id
	cs := &CacheServer{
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

func (cs *CacheServer) handleSet(r *http.Request) (int, string) {
	if !cs.rateLimiter.Allow() {
		return http.StatusTooManyRequests, "Rate limit exceeded"
	}

	var req struct {
		Key   string `json:"key"`
		Value string `json:"value"`
		TTL   int    `json:"ttl,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return http.StatusBadRequest, err.Error()
	}

	ttl := cs.config.Cache.DefaultTTL
	if req.TTL > 0 {
		ttl = time.Duration(req.TTL) * time.Second
	}
	rawLevel := strings.ToUpper(strings.TrimSpace(r.Header.Get(consistencyHeader)))
	if rawLevel != "" && rawLevel != "ONE" && rawLevel != "QUORUM" && rawLevel != "ALL" {
		return http.StatusBadRequest, "Unknown consistency level"
	}
	level := cs.parseConsistencyLevel(rawLevel)

	// A replica must apply the write exactly once, even if its view of the
	// ring differs from the coordinator's. It must never forward or fan out.
	if r.Header.Get(replicationHeader) == "true" {
		if level != ONE {
			return http.StatusBadRequest, "Replica requests cannot coordinate synchronous writes"
		}
		cs.cache.Set(req.Key, req.Value, ttl)
		return http.StatusOK, ""
	}

	// The decoder consumed r.Body. Forward the decoded data, including TTL.
	req.TTL = int(ttl / time.Second)
	data, err := json.Marshal(req)
	if err != nil {
		return http.StatusInternalServerError, "Failed to encode write"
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
			status := cs.postSet(r.Context(), targets[0].Addr, data, headers)
			if status >= 400 {
				return status, "Forwarded write failed"
			}
			return status, ""
		}
	}

	cs.cache.Set(req.Key, req.Value, ttl)
	if !cs.replicateSet(r.Context(), data, level) {
		return http.StatusServiceUnavailable, "Insufficient write acknowledgements"
	}
	return http.StatusOK, ""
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
			status := cs.postSet(context.Background(), peer, data, headers)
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
	consistencyLevel := cs.parseConsistencyLevel(r.Header.Get(consistencyHeader))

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

func (cs *CacheServer) parseConsistencyLevel(header string) ConsistencyLevel {
	switch header {
	case "ONE":
		return ONE
	case "QUORUM":
		return QUORUM
	case "ALL":
		return ALL
	default:
		return ONE // Default to ONE
	}
}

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
	for range ticker.C {
		cs.checkNodeHealth()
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
