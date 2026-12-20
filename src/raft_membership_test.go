package src

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestRaftBootstrapValidation(t *testing.T) {
	spec := "a=http://localhost:1,b=http://localhost:2,c=http://localhost:3,d=http://localhost:4"
	cfg := SecurityConfig{PeerToken: "peer", AuthTokens: []string{"client"}}
	for _, opts := range []RaftOptions{
		{}, {Bootstrap: "a,b"}, {Bootstrap: "a,a,b"}, {Bootstrap: "a,b,x"},
		{Bootstrap: "a,b,c", AdminToken: "client"}, {Bootstrap: "a,b,c", AdminToken: "peer"},
	} {
		if server, err := OpenRaftServerWithOptions(spec, "d", t.TempDir(), cfg, opts); err == nil {
			server.Close()
			t.Fatalf("accepted %+v", opts)
		}
	}
	// Existing three-voter databases can gain transport destinations without
	// being reinitialized. The original seed identity must stay fixed.
	dir := t.TempDir()
	seeds, _, _ := strings.Cut(spec, ",d=")
	original, err := OpenRaftServer(seeds, "a", dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	original.Close()
	server, err := OpenRaftServerWithOptions(spec, "a", dir, cfg, RaftOptions{Bootstrap: "c,a,b"})
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	if server, err = OpenRaftServerWithOptions(spec, "a", dir, cfg, RaftOptions{Bootstrap: "a,b,d"}); err == nil {
		server.Close()
		t.Fatal("accepted a different bootstrap group")
	}
}

func TestRaftMembership(t *testing.T) {
	const admin = "membership-test"
	const path = "/admin/raft/members"
	const client = "client-test"
	opts := RaftOptions{Bootstrap: "n0,n1,n2", AdminToken: admin}
	lab := newRaftLab(t, 4, opts)
	call := lab.call
	lab.start(3)
	call(3, "GET", "/livez", "", client, 200)
	call(3, "GET", "/readyz", "", client, 503)
	if lab.servers[3].raft.node.LastIndex() != 0 {
		t.Fatal("standby bootstrapped itself")
	}
	lab.stop(3)
	for i := range lab.servers {
		lab.start(i)
	}
	leader := lab.leader()
	follower := (leader + 1) % 3
	call(follower, "GET", "/readyz", "", client, 200)
	call(follower, "GET", path, "", admin, 409)
	call(leader, "GET", path, "", client, 401)
	call(leader, "GET", path, "", "raft-test", 401)
	call(leader, "GET", "/internal/raft-check", "", admin, 403)
	call(leader, "POST", path, `{"action":"remove","id":"n0","extra":true,"index":1}`, admin, 400)
	view := func() membership {
		t.Helper()
		data := call(leader, "GET", path, "", admin, 200)
		var m membership
		if err := json.Unmarshal([]byte(data), &m); err != nil || m.Leader != fmt.Sprintf("n%d", leader) || m.Index == 0 {
			t.Fatalf("invalid membership %s, %v", data, err)
		}
		return m
	}
	change := func(action string, target int, index uint64, status int) {
		t.Helper()
		call(leader, "POST", path, fmt.Sprintf(`{"action":%q,"id":"n%d","index":%d}`, action, target, index), admin, status)
	}
	waitForReplica := func(target int) {
		t.Helper()
		index := lab.servers[leader].raft.node.CommitIndex()
		node := lab.servers[target].raft.node
		for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
			_, known := node.LeaderWithID()
			if string(known) == lab.servers[leader].raft.id && node.AppliedIndex() >= index && node.CommitIndex() >= index {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("node n%d did not reach index %d", target, index)
	}
	initial := view()
	if len(initial.Members) != 3 {
		t.Fatalf("unexpected seed set %+v", initial)
	}
	change("join", 4, initial.Index, 409)
	change("promote", 3, initial.Index, 409)
	change("remove", follower, initial.Index, 409)
	change("remove", leader, initial.Index, 409)

	// Force the new nonvoter to install a snapshot before appending recent logs.
	for i := range 70 {
		call(leader, "POST", "/set", fmt.Sprintf(`{"key":"x","value":"%d"}`, i), client, 200)
	}
	if err := lab.servers[leader].raft.node.Snapshot().Error(); err != nil {
		t.Fatal(err)
	}
	change("join", 3, initial.Index, 204)
	joined := view()
	if joined.Index <= initial.Index || len(joined.Members) != 4 || joined.Members[3].Role != "nonvoter" {
		t.Fatalf("expected a committed nonvoter, got %+v", joined)
	}
	change("promote", 3, initial.Index, 409)
	waitForReplica(3)
	call(3, "GET", "/readyz", "", client, 503)
	call(3, "GET", "/get?key=x", "", client, 503)
	lab.stop(3)
	change("promote", 3, joined.Index, 409)
	lab.start(3)
	waitForReplica(3)
	change("promote", 3, joined.Index, 204)
	promoted := view()
	if promoted.Members[3].Role != "voter" || promoted.Index <= joined.Index {
		t.Fatalf("promotion was not committed %+v", promoted)
	}
	waitForReplica(3)
	call(3, "GET", "/readyz", "", client, 200)
	change("transfer", 3, promoted.Index, 204)
	leader = lab.leader()
	if leader != 3 {
		t.Fatalf("transfer went to n%d", leader)
	}
	read := func() {
		t.Helper()
		if data := call(leader, "GET", "/get?key=x", "", client, 200); !strings.Contains(data, "69") {
			t.Fatal("new leader did not restore existing data")
		}
	}
	read()
	lab.stop(follower)
	change("remove", follower, promoted.Index, 204)
	final := view()
	if len(final.Members) != 3 || final.Index <= promoted.Index {
		t.Fatalf("unexpected replacement result %+v", final)
	}
	// Force recovery from snapshot metadata, without replaying the latest
	// configuration entry. The absent original voter must not come back.
	for i, server := range lab.servers {
		if server != nil {
			waitForReplica(i)
			if err := server.raft.node.Snapshot().Error(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range lab.servers {
		lab.stop(i)
	}
	for i := range lab.servers {
		if i != follower {
			lab.start(i)
		}
	}
	leader = lab.leader()
	if after := view(); after.Index != final.Index || len(after.Members) != 3 || lab.servers[leader].raft.isVoter(fmt.Sprintf("n%d", follower)) {
		t.Fatalf("original membership came back after restart %+v", after)
	}
	read()
	lab.start(follower)
	// A removed node can retain a stale view. The current leader also checks
	// every forwarded request against its own membership.
	call(follower, "GET", "/readyz", "", client, 503)
	call(follower, "GET", "/get?key=x", "", client, 503)
}

func TestRaftRejectsUnsafeRemoval(t *testing.T) {
	// Three of five can still commit. Removing a healthy voter would leave
	// only two of four online and strand a cluster that currently works.
	const admin = "membership-test"
	const path = "/admin/raft/members"
	lab := newRaftLab(t, 5, RaftOptions{AdminToken: admin})
	for i := range lab.servers {
		lab.start(i)
	}
	leader := lab.leader()
	current := lab.call(leader, "GET", path, "", admin, 200)
	var view membership
	if err := json.Unmarshal([]byte(current), &view); err != nil {
		t.Fatal(err)
	}
	lab.stop((leader + 1) % 5)
	lab.stop((leader + 2) % 5)
	target := (leader + 3) % 5
	request := fmt.Sprintf(`{"action":"remove","id":"n%d","index":%d}`, target, view.Index)
	lab.call(leader, "POST", path, request, admin, 503)
	if after := lab.call(leader, "GET", path, "", admin, 200); after != current {
		t.Fatalf("unsafe removal altered membership %s", after)
	}
	lab.call(target, "POST", "/set", `{"key":"quorum","value":"ok"}`, "client-test", 200)
}
