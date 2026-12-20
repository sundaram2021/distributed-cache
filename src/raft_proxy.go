package src

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/hashicorp/raft"
)

// Forward once, after client authentication. Send only peer credentials to
// known origins. Never retry an ambiguous write on a different leader.
func (cs *CacheServer) toLeader(ctx context.Context, path, method string, body []byte) (*http.Response, error) {
	leader, _ := cs.raft.node.LeaderWithID()
	if leader == "" || !cs.raft.isVoter(cs.raft.id) {
		return nil, errRaftUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, method, string(leader)+"/internal/leader"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set(groupHeader, cs.raft.stream.group)
	req.Header.Set("X-Cache-Source", cs.raft.id)
	return cs.writeClient.Do(req)
}
func (cs *CacheServer) leaderOnly(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cs.raft.node.State() != raft.Leader || r.Header.Get(groupHeader) != cs.raft.stream.group || !cs.raft.isVoter(r.Header.Get("X-Cache-Source")) {
			http.Error(w, errRaftUnavailable.Error(), 503)
			return
		}
		handler(w, r)
	}
}

func (cs *CacheServer) routeData(handler http.HandlerFunc) http.HandlerFunc {
	if cs.raft == nil {
		return handler
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(replicationHeader) != "" || r.Header.Get(forwardedGetHeader) != "" || r.Header.Get(forwardedSetHeader) != "" {
			http.Error(w, "replica mode disabled", 400)
			return
		}
		level, err := ParseConsistencyLevel(r.Header.Get(consistencyHeader))
		if err != nil || level == ALL {
			http.Error(w, "Raft always uses a majority", 400)
			return
		}
		if cs.raft.node.State() == raft.Leader {
			handler(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFrame))
		if err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		res, err := cs.toLeader(r.Context(), r.URL.RequestURI(), r.Method, body)
		if err != nil {
			http.Error(w, errRaftUnavailable.Error(), 503)
			return
		}
		defer res.Body.Close()
		w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
		w.WriteHeader(res.StatusCode)
		io.Copy(w, res.Body)
	}
}

type handledByLeader struct{}

func (s *respSession) forwardRaft(cmd string, args []string) bool {
	if s.cs.raft == nil || s.cs.raft.node.State() == raft.Leader {
		return false
	}
	switch cmd {
	case "AUTH", "HELLO", "PING", "ECHO", "QUIT", "CLIENT", "SELECT":
		return false
	}
	if s.ctx.Value(handledByLeader{}) != nil {
		s.line(readFailure)
		return true
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n", len(a))
		b.WriteString(a)
		b.WriteString("\r\n")
	}
	path := "/resp"
	if s.resp3 {
		path += "?v=3"
	}
	resp, err := s.cs.toLeader(s.ctx, path, http.MethodPost, b.Bytes())
	if err != nil {
		s.line(readFailure)
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.line(readFailure)
		return true
	}
	// A truncated upstream frame must not desynchronize a pipelined client.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRaftReply+1))
	if err != nil || len(data) == 0 || len(data) > maxRaftReply {
		s.line(readFailure)
		return true
	}
	s.w.Write(data)
	return true
}

const maxRaftReply = 32 << 20

func (cs *CacheServer) leaderRESP(w http.ResponseWriter, r *http.Request) {
	args, err := readRESP(bufio.NewReader(http.MaxBytesReader(w, r.Body, maxFrame)))
	if err != nil {
		http.Error(w, "invalid command", 400)
		return
	}
	if strings.EqualFold(args[0], "AUTH") || strings.EqualFold(args[0], "HELLO") {
		http.Error(w, "connection commands are local", 400)
		return
	}
	sess := respSession{cs: cs, level: QUORUM, authenticated: true, resp3: r.URL.Query().Get("v") == "3",
		ctx: context.WithValue(r.Context(), handledByLeader{}, true), w: bufio.NewWriter(w)}
	w.Header().Set("Content-Type", "application/octet-stream")
	sess.execute(args)
	sess.w.Flush()
}
