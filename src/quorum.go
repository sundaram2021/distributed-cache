package src

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

var ErrReadQuorum = errors.New("insufficient replica responses")

// A missing record is a valid reply. An evicted value still has a revision,
// so it can prevent returning an older copy without manufacturing a delete.
type readSample struct {
	Entry   record
	Present bool
	err     error
}

func (cs *CacheServer) sample(key string, touch bool) readSample {
	c := cs.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok, err := c.currentLocked(key)
	if err != nil {
		return readSample{err: err}
	}
	if touch {
		c.stats.Gets++
		if ok {
			c.stats.Hits++
			c.touch(c.items[key])
		} else {
			c.stats.Misses++
			if e := c.items[key]; e != nil && r.dead() {
				c.removeElement(e)
				c.stats.Expired++
			}
		}
	}
	return readSample{Entry: r, Present: ok}
}

func (cs *CacheServer) replicaReadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", 405)
		return
	}
	var key []byte
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxKeyBytes*2)).Decode(&key); err != nil || len(key) > maxKeyBytes {
		http.Error(w, "invalid key", 400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	reply := cs.sample(string(key), false)
	if reply.err != nil {
		http.Error(w, "revision lookup failed", 500)
		return
	}
	json.NewEncoder(w).Encode(reply)
}

func (cs *CacheServer) readPeer(ctx context.Context, peer, key string, body []byte) (readSample, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/internal/read", bytes.NewReader(body))
	if err != nil {
		return readSample{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := cs.writeClient.Do(req)
	if err != nil {
		return readSample{}, false
	}
	defer resp.Body.Close()
	var reply readSample
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, maxFrame)).Decode(&reply) != nil {
		return readSample{}, false
	}
	r := reply.Entry
	if r.Key == nil || string(r.Key) != key {
		return readSample{}, false
	}
	if r.Version.Tick == 0 {
		return reply, !reply.Present && r.metadata == (metadata{}) && len(r.Value) == 0
	}
	return reply, r.valid() && (!reply.Present || !r.Deleted) && (reply.Present || len(r.Value) == 0)
}

func newer(a, b readSample) bool {
	cmp := a.Entry.Version.compare(b.Entry.Version)
	return cmp > 0 || (cmp == 0 && a.Present && !b.Present)
}

// Read compares revisions from distinct configured nodes, including durable
// absence records. A minority outage never lowers the configured threshold.
// An empty expiry denotes a persistent value.
func (cs *CacheServer) Read(ctx context.Context, key string, level ConsistencyLevel) ([]byte, time.Time, bool, error) {
	r, ok, err := cs.readRecord(ctx, key, level)
	if err != nil || !ok {
		return nil, time.Time{}, false, err
	}
	if r.Kind != "" {
		return nil, time.Time{}, false, errWrongType
	}
	var expiry time.Time
	if r.ExpiresAt != 0 {
		expiry = time.Unix(0, r.ExpiresAt)
	}
	return r.Value, expiry, true, nil
}

func (cs *CacheServer) readRecord(ctx context.Context, key string, level ConsistencyLevel) (record, bool, error) {
	if len(key) > maxKeyBytes || level < ONE || level > ALL {
		return record{}, false, errors.New("invalid read")
	}
	if err := ctx.Err(); err != nil {
		return record{}, false, err
	}
	if cs.raft != nil {
		return cs.raft.read(ctx, key)
	}
	best := cs.sample(key, true)
	if best.err != nil {
		return record{}, false, best.err
	}
	if level != ONE && len(cs.peers) > 1 {
		responses, err := cs.readVotes(ctx, key, level, best)
		if err != nil {
			return record{}, false, err
		}
		for _, s := range responses {
			if newer(s, best) {
				best = s
			}
		}
		if newer(best, responses["self"]) {
			err := cs.cache.applyReplica(best.Entry)
			if errors.Is(err, errStale) {
				// The local version advanced while the remote read was in flight.
				best = cs.sample(key, false)
				if best.err != nil {
					return record{}, false, best.err
				}
			} else if err != nil {
				// Conditional commands must not continue on stale local state.
				return record{}, false, err
			}
		}
		// An eviction can lose the bytes of the newest revision. Never
		// return an older value or claim the missing bytes are a tombstone.
		if best.Entry.Version.Tick != 0 && !best.Present && !best.Entry.dead() {
			return record{}, false, errors.New("newest value unavailable")
		}
		if best.Entry.Version.Tick != 0 {
			cs.repairRead(ctx, best, responses)
		}
	}
	if !best.Present || best.Entry.dead() {
		return record{}, false, nil
	}
	return best.Entry, true, nil
}

func (cs *CacheServer) readVotes(ctx context.Context, key string, level ConsistencyLevel, local readSample) (map[string]readSample, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		peer   string
		sample readSample
		ok     bool
	}
	replies := make(chan result, len(cs.peers))
	needed := cs.getRequiredSuccesses(level)
	votes := map[string]readSample{"self": local}
	body, _ := json.Marshal([]byte(key))
	pending := 0
	for _, peer := range cs.peers {
		if peer == "self" {
			continue
		}
		pending++
		go func() {
			v, ok := cs.readPeer(ctx, peer, key, body)
			replies <- result{peer, v, ok}
		}()
	}
	// Collect responses that are already close behind the quorum. A slow
	// minority cannot hold a successful majority read until the I/O timeout.
	var grace <-chan time.Time
	for pending > 0 {
		if len(votes)+pending < needed {
			return nil, ErrReadQuorum
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-grace:
			return votes, nil
		case reply := <-replies:
			pending--
			if reply.ok {
				votes[reply.peer] = reply.sample
			}
			if len(votes) >= needed && pending > 0 && grace == nil {
				grace = time.After(15 * time.Millisecond)
			}
		}
	}
	if len(votes) < needed {
		return nil, ErrReadQuorum
	}
	return votes, nil
}

func (cs *CacheServer) repairRead(ctx context.Context, best readSample, replies map[string]readSample) {
	var payload []byte
	done := make(chan struct{}, len(replies))
	pending := 0
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	for peer, old := range replies {
		if peer == "self" || !newer(best, old) {
			continue
		}
		if payload == nil {
			payload, _ = json.Marshal(writeRequest{Record: &best.Entry})
		}
		pending++
		go func() {
			h := make(http.Header)
			h.Set(replicationHeader, "true")
			cs.postSet(ctx, peer, payload, h)
			done <- struct{}{}
		}()
	}
	for pending > 0 {
		select {
		case <-done:
			pending--
		case <-ctx.Done():
			return
		}
	}
}
