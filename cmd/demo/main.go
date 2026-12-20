// Command demo runs a disposable three-process Raft cluster and a local console.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed index.html demo.css demo.js
var assets embed.FS

type member struct {
	ID     string `json:"id"`
	HTTP   string `json:"http"`
	RESP   string `json:"resp"`
	cmd    *exec.Cmd
	exited chan struct{}
}

func (m *member) running() bool {
	if m.cmd == nil {
		return false
	}
	select {
	case <-m.exited:
		return false
	default:
		return true
	}
}

func (m *member) stop() {
	if m.running() {
		// A real crash, without a graceful shutdown or a leadership transfer.
		_ = m.cmd.Process.Kill()
		<-m.exited
	}
}

type lab struct {
	mu              sync.Mutex
	dir, membership string
	members         [3]member
	client          *http.Client
	closed          bool
	verbose         bool
}

func (l *lab) start(m *member) error {
	if m.running() {
		return errors.New("node already running")
	}
	cmd := exec.Command(filepath.Join(l.dir, "cache"), "-node-id", m.ID, "-port", m.HTTP, "-resp", m.RESP,
		"-raft-dir", filepath.Join(l.dir, m.ID), "-raft-members", l.membership,
		"-peer-token-file", filepath.Join(l.dir, "peer.token"))
	cmd.Dir = l.dir
	if l.verbose {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	m.cmd, m.exited = cmd, done
	id := m.ID
	go func() {
		err := cmd.Wait()
		if err != nil && cmd.ProcessState.ExitCode() > 0 {
			log.Printf("Node %s exited with %v. Add -verbose to see node logs.", id, err)
		}
		close(done)
	}()
	return nil
}

func (l *lab) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for i := range l.members {
		l.members[i].stop()
	}
	l.client.CloseIdleConnections()
}

func (l *lab) boot() error {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(l.dir, "peer.token"), []byte(hex.EncodeToString(secret)), 0600); err != nil {
		return err
	}
	// Reserve distinct addresses for the six listeners before bootstrapping.
	var sockets []net.Listener
	defer func() {
		for _, s := range sockets {
			_ = s.Close()
		}
	}()
	var voters []string
	for i, id := range []string{"a", "b", "c"} {
		m := &l.members[i]
		m.ID = id
		for _, addr := range []*string{&m.HTTP, &m.RESP} {
			s, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return err
			}
			sockets = append(sockets, s)
			*addr = s.Addr().String()
		}
		voters = append(voters, id+"=http://"+m.HTTP)
	}
	l.membership = strings.Join(voters, ",")
	for i := range l.members {
		_ = sockets[2*i].Close()
		_ = sockets[2*i+1].Close()
		if err := l.start(&l.members[i]); err != nil {
			return err
		}
	}
	return nil
}

type status struct {
	member
	Running bool   `json:"running"`
	Ready   bool   `json:"ready"`
	State   string `json:"state"`
	Leader  string `json:"leader"`
	Term    uint64 `json:"term"`
	Commit  uint64 `json:"commit_index"`
	Applied uint64 `json:"applied_index"`
}

func (l *lab) request(ctx context.Context, m member, path string, data []byte, dst any) (int, error) {
	method := http.MethodGet
	if data != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+m.HTTP+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := l.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return res.StatusCode, fmt.Errorf("node %s returned HTTP %d", m.ID, res.StatusCode)
	}
	if dst != nil {
		err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(dst)
	}
	return res.StatusCode, err
}

func (l *lab) poll(ctx context.Context) []status {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	nodes := make([]status, len(l.members))
	var wg sync.WaitGroup
	for i, m := range l.members {
		nodes[i] = status{member: m, Running: m.running()}
		if !nodes[i].Running {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var result status
			if _, err := l.request(ctx, m, "/cluster/status", nil, &result); err == nil && result.ID == m.ID && result.State != "" {
				// Keep the original process addresses, never trust a reported URL.
				result.member, result.Running, result.Ready = m, true, true
				nodes[i] = result
			}
		}()
	}
	wg.Wait()
	return nodes
}

// A stale leader hint during elections must never be enough to stop a second
// node. Require a single elected leader and a follower in the same term.
func routes(nodes []status) (leader, follower int) {
	leader, follower = -1, -1
	for i, n := range nodes {
		if n.Ready && n.State == "Leader" {
			if leader >= 0 {
				return -1, -1
			}
			leader = i
		}
	}
	if leader >= 0 {
		for i, n := range nodes {
			if n.Ready && n.State == "Follower" && n.Leader == nodes[leader].ID && n.Term == nodes[leader].Term {
				follower = i
				break
			}
		}
	}
	return
}

type action struct {
	Op    string `json:"op"`
	Key   string `json:"key"`
	Value string `json:"value"`
	Node  string `json:"node"`
}

type result struct {
	Node    string `json:"node"`
	Value   string `json:"value"`
	Missing bool   `json:"missing,omitempty"`
}

func (l *lab) perform(ctx context.Context, a action) (result, error) {
	if a.Op == "restart" {
		for i := range l.members {
			m := &l.members[i]
			if m.ID == a.Node && !m.running() {
				if err := l.start(m); err != nil {
					return result{}, errors.New("could not restart node")
				}
				return result{Node: m.ID}, nil
			}
		}
		return result{}, errors.New("that node is already up or unknown")
	}
	nodes := l.poll(ctx)
	leader, follower := routes(nodes)
	if follower < 0 {
		return result{}, errors.New("waiting for a leader and a follower in the same term")
	}
	if a.Op == "stop" {
		for _, n := range nodes {
			if !n.Ready || n.Term != nodes[leader].Term || n.Leader != nodes[leader].ID {
				return result{}, errors.New("wait until all three nodes agree on the leader")
			}
		}
		if a.Node != nodes[leader].ID {
			return result{}, errors.New("leadership changed, try again")
		}
		l.members[leader].stop()
		return result{Node: a.Node}, nil
	}
	if a.Key == "" || len(a.Key) > 256 || len(a.Value) > 4096 {
		return result{}, errors.New("use a key of 1–256 bytes and a value of up to 4 KiB")
	}
	m := l.members[follower]
	r := result{Node: m.ID}
	switch a.Op {
	case "write":
		body, _ := json.Marshal(map[string]string{"key": a.Key, "value": a.Value})
		if _, err := l.request(ctx, m, "/set", body, nil); err != nil {
			return result{}, errors.New("write not confirmed, read the key to check")
		}
	case "read":
		var item struct {
			Value string `json:"value"`
		}
		code, err := l.request(ctx, m, "/get?key="+url.QueryEscape(a.Key), nil, &item)
		if code == 404 {
			r.Missing = true
		} else if code == 409 {
			return result{}, errors.New("use a Redis client to read this collection")
		} else if err != nil {
			return result{}, errors.New("read failed, check cluster health and try again")
		}
		r.Value = item.Value
	default:
		return result{}, errors.New("unknown action")
	}
	return r, nil
}

func (l *lab) handler(addr string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(assets))
	mux.HandleFunc("GET /api/nodes", func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		defer l.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(l.poll(r.Context()))
	})
	mux.HandleFunc("POST /api/action", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "http://"+addr || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "Use this demo's own page.", http.StatusForbidden)
			return
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
		dec.DisallowUnknownFields()
		var a action
		if dec.Decode(&a) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "Invalid request", 400)
			return
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.closed {
			http.Error(w, "Closing demo", 503)
			return
		}
		res, err := l.perform(r.Context(), a)
		if err != nil {
			http.Error(w, err.Error(), 409)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr {
			http.Error(w, "Use the printed loopback address.", 403)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func newLab(dir string) *lab {
	return &lab{dir: dir, client: &http.Client{
		Transport: &http.Transport{}, Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func run(ctx context.Context, port int, verbose bool) error {
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	defer listener.Close()
	dir, err := os.MkdirTemp("", "cache-demo-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	log.Print("Building three-node cache demo…")
	build := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(dir, "cache"), "./cmd")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("run go run ./cmd/demo from the repository root: %w", err)
	}
	lab := newLab(dir)
	lab.verbose = verbose
	defer lab.close()
	if err := lab.boot(); err != nil {
		return err
	}
	for _, m := range lab.members {
		log.Printf("Node %s · HTTP %s · RESP %s", strings.ToUpper(m.ID), m.HTTP, m.RESP)
	}
	addr := listener.Addr().String()
	s := &http.Server{Handler: lab.handler(addr), ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	log.Printf("Open http://%s · Ctrl+C stops the nodes and deletes the temporary cluster", addr)
	if err := s.Serve(listener); err != http.ErrServerClosed {
		return err
	}
	return nil
}

func main() {
	port := flag.Int("port", 7070, "loopback dashboard port (0 picks a free port)")
	verbose := flag.Bool("verbose", false, "include node logs and expected connection errors during failover")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *port, *verbose); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
