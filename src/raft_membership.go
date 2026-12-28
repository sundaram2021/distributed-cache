package src

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/raft"
)

func findServer(config raft.Configuration, id string) (raft.Server, bool) {
	for _, server := range config.Servers {
		if string(server.ID) == id {
			return server, true
		}
	}
	return raft.Server{}, false
}

func initialVoters(catalog raft.Configuration, bootstrap string) (raft.Configuration, error) {
	if bootstrap == "" {
		return catalog, nil
	}
	wanted := make(map[string]bool)
	for _, name := range strings.Split(bootstrap, ",") {
		name = strings.TrimSpace(name)
		if wanted[name] || name == "" {
			return raft.Configuration{}, errors.New("duplicate or empty -raft-bootstrap ID")
		}
		wanted[name] = true
	}
	var voters raft.Configuration
	for _, server := range catalog.Servers {
		if wanted[string(server.ID)] {
			voters.Servers = append(voters.Servers, server)
		}
	}
	if len(voters.Servers) != len(wanted) || len(wanted) < 3 || len(wanted)%2 == 0 {
		return raft.Configuration{}, errors.New("-raft-bootstrap requires an odd set of at least three known IDs")
	}
	return voters, nil
}

// GetConfiguration returns the latest configuration, even an uncommitted one,
// and does not supply a usable index in Raft v1.7. Track committed changes
// through ConfigurationStore and use Raft's snapshot metadata after restore.
type committedMembership struct {
	index  uint64
	config raft.Configuration
}

func (s *committedCache) StoreConfiguration(index uint64, config raft.Configuration) {
	s.configuration.Store(&committedMembership{index: index, config: config})
}

func (g *raftGroup) membership() (*committedMembership, error) {
	if current := g.state.configuration.Load(); current != nil {
		return current, nil
	}
	snapshots, err := g.snapshots.List()
	if err == nil {
		for _, meta := range snapshots {
			if meta.Index <= g.node.CommitIndex() && meta.ConfigurationIndex != 0 {
				return &committedMembership{index: meta.ConfigurationIndex, config: meta.Configuration}, nil
			}
		}
	}
	return nil, errRaftUnavailable
}

func (g *raftGroup) isVoter(id string) bool {
	f := g.node.GetConfiguration()
	if f.Error() != nil {
		return false
	}
	server, ok := findServer(f.Configuration(), id)
	return ok && server.Suffrage == raft.Voter
}

type raftMember struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Role    string `json:"role"`
}

type membership struct {
	Index   uint64       `json:"index"`
	Leader  string       `json:"leader"`
	Members []raftMember `json:"members"`
}

type membershipChange struct {
	Action string `json:"action"`
	ID     string `json:"id"`
	Index  uint64 `json:"index"`
}

// A peer must attest to its own identity and allowlist on the configured
// origin. Only the authenticated peer protocol can read these details.
type raftCheck struct {
	ID, Address, Catalog, Leader, Role string
	Term, Commit, Applied              uint64
}

func (g *raftGroup) serveRaftCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.Header.Get(groupHeader) != g.stream.group {
		http.Error(w, "invalid membership check", http.StatusForbidden)
		return
	}
	f := g.node.GetConfiguration()
	if f.Error() != nil {
		http.Error(w, errRaftUnavailable.Error(), http.StatusServiceUnavailable)
		return
	}
	role := "removed"
	if len(f.Configuration().Servers) == 0 {
		role = "standby"
	} else if member, ok := findServer(f.Configuration(), g.id); ok {
		role = strings.ToLower(member.Suffrage.String())
	}
	_, leader := g.node.LeaderWithID()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(raftCheck{ID: g.id, Address: string(g.stream.addr), Catalog: g.catalogHash, Leader: string(leader), Role: role,
		Term: g.node.CurrentTerm(), Commit: g.node.CommitIndex(), Applied: g.node.AppliedIndex()})
}

func (cs *CacheServer) checkPeer(ctx context.Context, member raft.Server) (raftCheck, bool) {
	var check raftCheck
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, string(member.Address)+"/internal/raft-check", nil)
	if err != nil {
		return check, false
	}
	req.Header.Set(groupHeader, cs.raft.stream.group)
	resp, err := cs.writeClient.Do(req)
	if err != nil {
		return check, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&check) != nil {
		return check, false
	}
	return check, check.ID == string(member.ID) && check.Address == string(member.Address) && check.Catalog == cs.raft.catalogHash
}

// A healthy old majority does not imply that the new voter set can commit.
// Probe the prospective voters in parallel. The Raft protocol, not the probes,
// makes the final quorum decision when it commits the configuration change.
func (cs *CacheServer) prospectiveQuorum(ctx context.Context, config raft.Configuration, change membershipChange, term uint64) bool {
	voters, healthy := 1, 1 // local leader
	results := make(chan bool, len(config.Servers))
	for _, member := range config.Servers {
		if string(member.ID) == cs.raft.id || member.Suffrage != raft.Voter ||
			(change.Action == "remove" && string(member.ID) == change.ID) {
			continue
		}
		voters++
		go func() {
			p, ok := cs.checkPeer(ctx, member)
			results <- ok && p.Term == term && p.Leader == cs.raft.id && p.Role == "voter"
		}()
	}
	pending := voters - 1
	if change.Action == "promote" {
		// Already verified the nonvoter is caught up and in this term.
		voters++
		healthy++
	}
	for ; pending > 0 && healthy <= voters/2; pending-- {
		select {
		case ok := <-results:
			if ok {
				healthy++
			}
		case <-ctx.Done():
			return false
		}
	}
	return healthy > voters/2
}

func (cs *CacheServer) serveMembership(w http.ResponseWriter, r *http.Request) {
	g := cs.raft
	w.Header().Set("Cache-Control", "no-store")
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if g.adminToken == "" || !ok || subtle.ConstantTimeCompare([]byte(token), []byte(g.adminToken)) != 1 ||
		(r.TLS == nil && !loopback(host)) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "administrator authentication required", http.StatusUnauthorized)
		return
	}
	var change membershipChange
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if dec.Decode(&change) != nil || dec.Decode(new(any)) != io.EOF || change.Index == 0 || !validServerID(change.ID) {
			http.Error(w, "expected action, id and current configuration index", http.StatusBadRequest)
			return
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "GET or POST required", http.StatusMethodNotAllowed)
		return
	}

	// Never forward an administrator credential. The caller must resolve
	// leadership and re-read the configuration after an ambiguous outcome.
	g.gate.Lock()
	defer g.gate.Unlock()
	if g.node.State() != raft.Leader {
		http.Error(w, "contact the leader from /cluster/status", http.StatusConflict)
		return
	}
	term, err := g.verify(r.Context())
	if err != nil {
		http.Error(w, errRaftUnavailable.Error(), http.StatusServiceUnavailable)
		return
	}
	current, err := g.membership()
	if err != nil || g.node.CurrentTerm() != term || g.node.State() != raft.Leader {
		http.Error(w, errRaftUnavailable.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		view := membership{Index: current.index, Leader: g.id}
		for _, member := range current.config.Servers {
			view.Members = append(view.Members, raftMember{ID: string(member.ID), Address: string(member.Address), Role: strings.ToLower(member.Suffrage.String())})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(view)
		return
	}
	if change.Index != current.index {
		http.Error(w, "stale configuration index", http.StatusConflict)
		return
	}
	cs.changeMembership(w, r, change, current.config, term)
}

func (cs *CacheServer) changeMembership(w http.ResponseWriter, r *http.Request, change membershipChange, config raft.Configuration, term uint64) {
	g := cs.raft
	target, allowed := findServer(g.catalog, change.ID)
	member, active := findServer(config, change.ID)
	if !allowed || change.ID == g.id {
		http.Error(w, "target must be an allowed node other than the leader", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	switch change.Action {
	case "join":
		if active {
			http.Error(w, "node is already a member", http.StatusConflict)
			return
		}
		p, ok := cs.checkPeer(ctx, target)
		if !ok || p.Role != "standby" {
			http.Error(w, "expected a fresh standby with matching ID, origin and allowlist", http.StatusConflict)
			return
		}
	case "promote", "transfer":
		required := raft.Nonvoter
		if change.Action == "transfer" {
			required = raft.Voter
		}
		if !active || member.Suffrage != required {
			http.Error(w, "target has the wrong membership role", http.StatusConflict)
			return
		}
		p, ok := cs.checkPeer(ctx, target)
		if !ok || p.Term != term || p.Leader != g.id || p.Role != strings.ToLower(required.String()) ||
			p.Commit < g.node.CommitIndex() || p.Applied < g.node.CommitIndex() {
			http.Error(w, "target must be online and caught up with this leader", http.StatusConflict)
			return
		}
	case "remove":
		if !active {
			http.Error(w, "target is not a member", http.StatusConflict)
			return
		}
		voters := 0
		for _, server := range config.Servers {
			if server.ID != target.ID && server.Suffrage == raft.Voter {
				voters++
			}
		}
		if voters < 3 {
			http.Error(w, "at least three voters must remain", http.StatusConflict)
			return
		}
	default:
		http.Error(w, "expected join, promote, transfer or remove", http.StatusBadRequest)
		return
	}
	if !cs.prospectiveQuorum(ctx, config, change, term) || ctx.Err() != nil || g.node.CurrentTerm() != term || g.node.State() != raft.Leader {
		http.Error(w, "prospective majority unavailable", http.StatusServiceUnavailable)
		return
	}
	var future raft.Future
	switch change.Action {
	case "join":
		future = g.node.AddNonvoter(target.ID, target.Address, change.Index, 2*time.Second)
	case "promote":
		future = g.node.AddVoter(target.ID, target.Address, change.Index, 2*time.Second)
	case "transfer":
		future = g.node.LeadershipTransferToServer(target.ID, target.Address)
	case "remove":
		future = g.node.RemoveServer(target.ID, change.Index, 2*time.Second)
	}
	if future.Error() != nil {
		g.readyTerm.Store(0)
		http.Error(w, "outcome uncertain, re-read membership from the current leader", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
