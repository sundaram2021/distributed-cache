package src

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeServer(t *testing.T, peers ...string) *CacheServer {
	t.Helper()
	cs := newCacheServer(peers, "")
	t.Cleanup(cs.cache.Stop)
	// Keep the coordinator local independent of the test server ports.
	cs.config.Cluster.ReplicationFactor = len(cs.peers)
	return cs
}

func peerServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	peer := httptest.NewServer(handler)
	t.Cleanup(peer.Close)
	return peer.URL
}

func setRequest(level string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/set", strings.NewReader(`{"key":"k","value":"v","ttl":42}`))
	if level != "" {
		r.Header.Set(consistencyHeader, level)
	}
	return r
}

func writeStatus(cs *CacheServer, level string) int {
	w := httptest.NewRecorder()
	cs.SetHandler(w, setRequest(level))
	return w.Code
}

func TestSetAcknowledgementThresholds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level string
		peers []int
		want  int
	}{
		{"single node", "ALL", nil, 200},
		{"both nodes required", "QUORUM", []int{500}, 503},
		{"majority", "QUORUM", []int{200, 503}, 200},
		{"half is not a majority", "QUORUM", []int{200, 429, 500}, 503},
		{"all completed", "ALL", []int{204, 200}, 200},
		{"accepted is not complete", "ALL", []int{202}, 503},
		{"all must succeed", "ALL", []int{200, 503}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var peers []string
			for _, status := range tc.peers {
				peers = append(peers, peerServer(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/set" || r.Header.Get(replicationHeader) != "true" {
						t.Errorf("unexpected replica request: %s %s %v", r.Method, r.URL.Path, r.Header)
					}
					w.WriteHeader(status)
				}))
			}
			cs := writeServer(t, peers...)
			if got := writeStatus(cs, tc.level); got != tc.want {
				t.Fatalf("status = %d, want %d", got, tc.want)
			}
			if value, ok := cs.cache.Get("k"); !ok || value != "v" {
				t.Fatal("local write should remain even after a missed threshold")
			}
			if tc.want == 503 && cs.metrics.GetDetailedMetrics().HTTP.ErrorCount != 1 {
				t.Error("failed write missing from metrics")
			}
		})
	}
}

func TestSetCountsEachPeerOnce(t *testing.T) {
	peer := peerServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	cs := writeServer(t, "self", "self", peer, peer+"/", " "+peer+" ")
	if len(cs.peers) != 2 {
		t.Fatalf("unexpected membership %v", cs.peers)
	}
	cs.hash.UpdateNodeHealth(peer, false)
	if got := writeStatus(cs, "QUORUM"); got != 503 {
		t.Fatalf("unhealthy peer must not shrink quorum, got %d", got)
	}
}

func TestSetWaitsOnlyForRequiredPeers(t *testing.T) {
	for _, level := range []string{"", "ONE", "QUORUM", "ALL"} {
		t.Run("level="+level, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			slow := peerServer(t, func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-release
				w.WriteHeader(503)
			})
			fast := peerServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
			// Releasing the blocked peer during cleanup also handles t.Fatal.
			t.Cleanup(func() { close(release) })
			peers := []string{slow}
			if level == "QUORUM" || level == "ALL" {
				peers = append(peers, fast)
			}
			cs := writeServer(t, peers...)
			if level == "ALL" {
				cs.writeClient.Timeout = 200 * time.Millisecond
				if got := writeStatus(cs, level); got != 503 {
					t.Fatalf("missing acknowledgement should time out, got %d", got)
				}
				return
			}

			done := make(chan int, 1)
			go func() { done <- writeStatus(cs, level) }()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("background replication did not start")
			}
			select {
			case got := <-done:
				if got != 200 {
					t.Fatalf("status = %d, want 200", got)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("write waited for an unnecessary replica")
			}
		})
	}
}

func TestSetRejectsRedirectAsAcknowledgement(t *testing.T) {
	target := peerServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	peer := peerServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+"/set", http.StatusTemporaryRedirect)
	})
	if got := writeStatus(writeServer(t, peer), "ALL"); got != 503 {
		t.Fatalf("redirect should not count, got %d", got)
	}
}

func TestSetForwardsBodyLevelAndStatus(t *testing.T) {
	peer := peerServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(forwardedSetHeader) != "true" || r.Header.Get(consistencyHeader) != "ALL" || r.Header.Get(replicationHeader) != "" {
			t.Errorf("unexpected forwarding headers: %v", r.Header)
		}
		var body struct {
			Key, Value string
			TTL        int
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Key != "k" || body.Value != "v" || body.TTL != 42 {
			t.Errorf("bad forwarded write: %+v, %v", body, err)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	})
	cs := writeServer(t, peer)
	cs.hash.UpdateNodeHealth("self", false)
	if got := writeStatus(cs, "ALL"); got != http.StatusTooManyRequests {
		t.Fatalf("lost upstream error, got %d", got)
	}
}

func TestSetReplicaDoesNotForward(t *testing.T) {
	cs := writeServer(t)
	cs.hash.UpdateNodeHealth("self", false)
	req := setRequest("")
	req.Header.Set(replicationHeader, "true")
	w := httptest.NewRecorder()
	cs.SetHandler(w, req)
	if value, ok := cs.cache.Get("k"); w.Code != 200 || !ok || value != "v" {
		t.Fatalf("replica failed to apply directly: status %d, value %q", w.Code, value)
	}
	req = setRequest("ALL")
	req.Header.Set(replicationHeader, "true")
	w = httptest.NewRecorder()
	cs.SetHandler(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("replication flag bypassed synchronous acknowledgement, got %d", w.Code)
	}
}

func TestSetConcurrentReplication(t *testing.T) {
	replica := writeServer(t)
	peer := peerServer(t, replica.SetHandler)
	cs := writeServer(t, peer)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := writeStatus(cs, "ALL"); got != 200 {
				t.Errorf("status = %d, want 200", got)
			}
		}()
	}
	wg.Wait()
	if sets := replica.cache.GetStats().Sets; sets != 16 {
		t.Fatalf("applied %d writes, want 16", sets)
	}
}

func TestInvalidLevelCannotSilentlyWeakenWrite(t *testing.T) {
	cs := writeServer(t)
	if writeStatus(cs, "quorom") != http.StatusBadRequest {
		t.Fatal("unsupported level accepted")
	}
	if _, ok := cs.cache.Get("k"); ok {
		t.Fatal("invalid request stored a value")
	}
}

func TestForwardedReadStopsAfterOneHop(t *testing.T) {
	peer := peerServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("forwarded GET must not leave this server")
		w.WriteHeader(500)
	})
	cs := writeServer(t, peer)
	cs.hash.UpdateNodeHealth("self", false)
	for _, code := range []int{404, 200} {
		req := httptest.NewRequest("GET", "/get?key=k", nil)
		req.Header.Set(forwardedGetHeader, "true")
		req.Header.Set(consistencyHeader, "ALL")
		w := httptest.NewRecorder()
		cs.GetHandler(w, req)
		if w.Code != code {
			t.Fatalf("got %d want %d", w.Code, code)
		}
		cs.cache.Set("k", "value", time.Minute)
	}
}
