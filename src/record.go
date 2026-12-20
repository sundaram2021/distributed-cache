package src

import (
	"bytes"
	"cmp"
	"errors"
	"math"
	"time"
)

const maxKeyBytes = 64 << 10
const maxValueBytes = 8 << 20

// Each node advances its clock beyond all revisions it has observed. The
// origin breaks ties between concurrent writers without requiring a leader.
type version struct {
	Tick   int64
	Origin string
}

func (v version) compare(other version) int {
	if delta := cmp.Compare(v.Tick, other.Tick); delta != 0 {
		return delta
	}
	return cmp.Compare(v.Origin, other.Origin)
}

var errWrongType = errors.New("WRONGTYPE Operation against a key holding the wrong kind of value")

type metadata struct {
	Kind      string `json:",omitempty"` // Empty for strings, including existing WAL entries.
	Version   version
	ExpiresAt int64 // absolute Unix nanoseconds, zero for persistent keys
	Deleted   bool
}

// JSON encodes both byte slices as base64, including arbitrary RESP bytes.
// This is also the WAL payload. Values here are always uncompressed.
type record struct {
	metadata
	Key   []byte
	Value []byte
}

func (r record) valid() bool {
	switch r.Kind {
	case "", "hash", "set", "list", "zset":
	default:
		return false
	}
	return r.Version.Tick > 0 && r.Version.Tick < math.MaxInt64 &&
		len(r.Version.Origin) <= 1024 && len(r.Key) <= maxKeyBytes &&
		len(r.Value) <= maxValueBytes && (!r.Deleted || len(r.Value) == 0)
}

func (m metadata) dead() bool {
	return m.Deleted || (m.ExpiresAt != 0 && m.ExpiresAt <= time.Now().UnixNano())
}

// Keep a version fence after a delete or expiry so a delayed packet cannot
// bring back an old value. A capacity eviction is local to this node.
func (c *Cache) currentLocked(key string) (record, bool) {
	r := record{metadata: c.versions[key], Key: []byte(key)}
	elem := c.items[key]
	if r.dead() || elem == nil {
		return r, false
	}
	item := elem.Value.(*entry).value
	r.Value = bytes.Clone(item.Value)
	if item.Compressed {
		value, err := c.decompress(item.Value)
		if err != nil {
			return r, false
		}
		r.Value = value
	}
	return r, true
}

type mutation func(current record, exists bool) (next record, write bool, err error)

func replaceValue(value []byte, expiresAt int64) mutation {
	return func(record, bool) (record, bool, error) {
		return record{Value: value, metadata: metadata{ExpiresAt: expiresAt}}, true, nil
	}
}

func deleteValue(record, bool) (record, bool, error) {
	return record{metadata: metadata{Deleted: true}}, true, nil
}

// change makes read-modify-write commands atomic at the coordinating node.
// A zero revision in the returned record means a conditional no-op.
func (c *Cache) change(key string, mutate mutation) (record, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	current, exists := c.currentLocked(key)
	next, write, err := mutate(current, exists)
	if err != nil || !write {
		return record{}, exists, err
	}
	next.Key = []byte(key)
	next.Version = version{Tick: max(time.Now().UnixNano(), c.clock+1), Origin: c.nodeID}
	err = c.installLocked(next, true)
	return next, exists, err
}

var errStale = errors.New("a newer version exists")

// applyReplica is idempotent. Checking and applying share the same lock,
// including during a race between a repair scan and a fresh write.
func (c *Cache) applyReplica(r record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !r.valid() {
		return errors.New("invalid replica record")
	}
	switch r.Version.compare(c.versions[string(r.Key)].Version) {
	case -1:
		return errStale
	case 0:
		// An equal-version read repair can rehydrate a capacity eviction.
		if c.items[string(r.Key)] == nil && !r.dead() {
			return c.installLocked(r, false)
		}
		return nil
	}
	return c.installLocked(r, true)
}

func (c *Cache) installLocked(r record, durable bool) error {
	if !r.valid() || int64(len(r.Value)) > c.maxSize {
		return errors.New("invalid or oversized record")
	}
	// Bound retained revision fences, including deleted and evicted keys.
	// Refuse growth before fsync rather than discarding a fence and allowing
	// a late replica to resurrect stale data. This is a logical size budget.
	key := string(r.Key)
	previous, exists := c.versions[key]
	delta := int64(len(r.Version.Origin) - len(previous.Version.Origin))
	if !exists {
		delta += int64(192 + len(key))
	}
	if c.config.VersionBudget > 0 && c.versionBytes+delta > c.config.VersionBudget {
		return errors.New("revision metadata full: increase cache.version_budget_bytes")
	}
	if durable && c.persistenceManager != nil {
		if err := c.persistenceManager.append(r); err != nil {
			return err
		}
	}
	c.versionBytes += delta
	c.clock = max(c.clock, r.Version.Tick)
	c.versions[key] = r.metadata
	if r.dead() {
		if elem := c.items[key]; elem != nil {
			c.removeElement(elem)
		}
		if r.Deleted {
			c.stats.Deletes++
		}
		return nil
	}
	var expiry time.Time
	if r.ExpiresAt != 0 {
		expiry = time.Unix(0, r.ExpiresAt)
	}
	c.storeLocked(key, r.Value, expiry)
	return nil
}
