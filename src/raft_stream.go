package src

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/hashicorp/raft"
)

// One port per node serves both the HTTP API and Raft. Only an authenticated
// peer with the identical bootstrap group can upgrade a connection to a Raft stream.
type raftAddr string

func (a raftAddr) String() string  { return string(a) }
func (a raftAddr) Network() string { return "tcp" }

type raftStream struct {
	addr      raftAddr
	group     string
	transport *peerTransport
	incoming  chan net.Conn
	done      chan struct{}
	mu        sync.Mutex
	sockets   map[*trackedConn]struct{}
}
type trackedConn struct {
	net.Conn
	reader *bufio.Reader
	owner  *raftStream
}

func (c *trackedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }
func (c *trackedConn) Close() error {
	c.owner.mu.Lock()
	delete(c.owner.sockets, c)
	c.owner.mu.Unlock()
	return c.Conn.Close()
}

func newRaftStream(local, group string, t *peerTransport) *raftStream {
	return &raftStream{addr: raftAddr(local), group: group, transport: t, incoming: make(chan net.Conn), done: make(chan struct{}), sockets: map[*trackedConn]struct{}{}}
}
func (s *raftStream) track(conn net.Conn, r *bufio.Reader) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		conn.Close()
		return nil, net.ErrClosed
	default:
	}
	c := &trackedConn{conn, r, s}
	s.sockets[c] = struct{}{}
	return c, nil
}
func (s *raftStream) Addr() net.Addr { return s.addr }
func (s *raftStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		return nil
	default:
		close(s.done)
	}
	for c := range s.sockets {
		c.Conn.Close()
		delete(s.sockets, c)
	}
	return nil
}
func (s *raftStream) Accept() (net.Conn, error) {
	select {
	case conn := <-s.incoming:
		return conn, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

const streamProtocol = "cache-raft-v1"
const groupHeader = "X-Cache-Group"

func (s *raftStream) upgrade(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.Header.Get("Upgrade") != streamProtocol || r.Header.Get(groupHeader) != s.group || r.ContentLength != 0 {
		http.Error(w, "invalid Raft upgrade", 400)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", streamProtocol)
	if rw.Flush() != nil {
		conn.Close()
		return
	}
	conn.SetDeadline(time.Time{})
	c, err := s.track(conn, rw.Reader)
	if err != nil {
		return
	}
	select {
	case s.incoming <- c:
	case <-s.done:
		c.Close()
	case <-time.After(3 * time.Second):
		c.Close()
	}
}
func (s *raftStream) Dial(addr raft.ServerAddress, timeout time.Duration) (net.Conn, error) {
	if !s.transport.origins[string(addr)] {
		return nil, errors.New("unknown Raft peer")
	}
	u, err := url.Parse(string(addr))
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: timeout}
	var c net.Conn
	if u.Scheme == "https" {
		c, err = tls.DialWithDialer(&d, "tcp", u.Host, s.transport.TLSClientConfig)
	} else {
		c, err = d.Dial("tcp", u.Host)
	}
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(timeout))
	req, err := http.NewRequest("POST", string(addr)+"/internal/raft", nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", streamProtocol)
	req.Header.Set(peerHeader, s.transport.token)
	req.Header.Set(groupHeader, s.group)
	if err = req.Write(c); err != nil {
		c.Close()
		return nil, err
	}
	reader := bufio.NewReader(c)
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != 101 || resp.Header.Get("Upgrade") != streamProtocol {
		c.Close()
		resp.Body.Close()
		return nil, fmt.Errorf("Raft upgrade rejected (%d)", resp.StatusCode)
	}
	c.SetDeadline(time.Time{})
	return s.track(c, reader)
}
