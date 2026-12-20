package src

import (
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

const peerHeader = "X-Peer-Token"

func (cs *CacheServer) RequiresAuth() bool { return cs.config.Security.RequireAuth }
func (cs *CacheServer) Authenticate(token string) bool {
	if !cs.RequiresAuth() {
		return true
	}
	_, ok := cs.security.ValidateAPIKey(token)
	return ok
}

func loopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// Credentials are added only for configured origins. Never send client
// credentials on peer requests or follow a redirect carrying the peer token.
type peerTransport struct {
	*http.Transport
	origins map[string]bool
	token   string
}

func (p *peerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !p.origins[r.URL.Scheme+"://"+r.URL.Host] {
		return nil, errors.New("unconfigured peer")
	}
	if p.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set(peerHeader, p.token)
	}
	return p.Transport.RoundTrip(r)
}

func (cs *CacheServer) configureSecurity(cfg SecurityConfig) error {
	if len(cfg.AuthTokens) > 0 {
		cfg.RequireAuth = true
	}
	if cfg.RequireAuth && len(cfg.AuthTokens) == 0 {
		return errors.New("client authentication requires a token")
	}
	if cfg.RequireAuth {
		cfg.Enabled = true
	}
	for _, token := range cfg.AuthTokens {
		if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
			return errors.New("invalid client token")
		}
		if token == cfg.PeerToken {
			return errors.New("client and peer tokens must differ")
		}
	}
	if cfg.PeerToken != "" && (strings.TrimSpace(cfg.PeerToken) != cfg.PeerToken || strings.ContainsAny(cfg.PeerToken, "\r\n")) {
		return errors.New("invalid peer token")
	}
	if cfg.RequireAuth && len(cs.peers) > 1 && cfg.PeerToken == "" {
		return errors.New("authenticated clusters require a separate peer token")
	}
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return errors.New("both TLS certificate and key are required")
	}
	origins := map[string]bool{}
	for _, peer := range cs.peers {
		if peer == "self" {
			continue
		}
		u, err := url.Parse(peer)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("peer must be an HTTP or HTTPS origin")
		}
		if !loopback(u.Hostname()) && cfg.PeerToken == "" {
			return errors.New("non-loopback peers require a peer token")
		}
		if (cfg.TLSCertFile != "" || cfg.TLSCAFile != "" || !loopback(u.Hostname())) && u.Scheme != "https" {
			return errors.New("use HTTPS peer addresses with TLS or non-loopback peers")
		}
		origins[peer] = true
	}
	clientTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.TLSCAFile != "" {
		pem, err := os.ReadFile(cfg.TLSCAFile)
		if err != nil {
			return err
		}
		clientTLS.RootCAs = x509.NewCertPool()
		if !clientTLS.RootCAs.AppendCertsFromPEM(pem) {
			return errors.New("invalid peer CA file")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = clientTLS
	cs.writeClient.Transport = &peerTransport{Transport: transport, origins: origins, token: cfg.PeerToken}
	cs.config.Security = cfg
	sm, err := NewSecurityManager(&cs.config.Security)
	if err != nil {
		return err
	}
	cs.security = sm
	return nil
}

func (cs *CacheServer) trustedPeer(r *http.Request) bool {
	token := cs.config.Security.PeerToken
	if token != "" {
		return subtle.ConstantTimeCompare([]byte(token), []byte(r.Header.Get(peerHeader))) == 1
	}
	// Preserve local demos without exposing internal routes to the network.
	if cs.RequiresAuth() || len(cs.peers) <= 1 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && loopback(host)
}

// Handler applies access checks at the routing boundary, including
// diagnostics, internal reads, forwarding, cluster traffic and repairs.
func (cs *CacheServer) Handler() http.Handler {
	mux := http.NewServeMux()
	register := func(path string, peerOnly bool, handler http.HandlerFunc) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			replication := r.Header.Get(replicationHeader) != "" || r.Header.Get(forwardedSetHeader) != ""
			forwarded := r.Header.Get(forwardedGetHeader) != ""
			if (replication && path != "/set") || (forwarded && path != "/get") {
				http.Error(w, "invalid internal headers", http.StatusForbidden)
				return
			}
			internal := peerOnly || replication || forwarded || (path == "/health" && r.Header.Get(peerHeader) != "")
			if internal {
				if !cs.trustedPeer(r) {
					http.Error(w, "peer authentication required", http.StatusForbidden)
					return
				}
			} else if cs.RequiresAuth() {
				token := r.Header.Get("X-API-Key")
				if token == "" {
					if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
						token = bearer
					}
				}
				if !cs.Authenticate(token) {
					w.Header().Set("WWW-Authenticate", "Bearer")
					http.Error(w, "client authentication required", http.StatusUnauthorized)
					return
				}
			}
			handler(w, r)
		})
	}
	for path, handler := range map[string]http.HandlerFunc{"/set": cs.SetHandler, "/get": cs.GetHandler, "/delete": cs.DeleteHandler} {
		register(path, false, cs.routeData(handler))
		if cs.raft != nil {
			register("/internal/leader"+path, true, cs.leaderOnly(handler))
		}
	}
	register("/health", false, cs.HealthHandler)
	register("/readyz", false, cs.ReadyHandler)
	register("/livez", false, cs.LiveHandler)
	register("/stats", false, cs.StatsHandler)
	register("/metrics", false, cs.MetricsHandler)
	register("/metrics/json", false, cs.DetailedMetricsHandler)
	if cs.raft != nil {
		register("/cluster/status", false, cs.raft.serveStatus)
		register("/internal/raft", true, cs.raft.stream.upgrade)
		register("/internal/leader/resp", true, cs.leaderOnly(cs.leaderRESP))
		register("/internal/leader/readyz", true, cs.leaderOnly(cs.LeaderReadyHandler))
		register("/internal/raft-check", true, cs.raft.serveRaftCheck)
		if cs.raft.adminToken != "" {
			// A separate credential is required even on a client-authenticated listener.
			mux.HandleFunc("/admin/raft/members", cs.serveMembership)
		}
		return mux
	}
	register("/cluster/status", false, cs.ClusterStatusHandler)
	register("/cluster/vote", true, cs.ClusterVoteHandler)
	register("/cluster/heartbeat", true, cs.ClusterHeartbeatHandler)
	register("/internal/read", true, cs.replicaReadHandler)
	register("/internal/repair", true, cs.RepairHandler)
	return mux
}
