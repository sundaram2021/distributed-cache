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
func (c *Cache) currentLocked(key string) (record, bool, error) {
	m, err := c.revisionLocked(key)
	if err != nil {
		return record{}, false, err
	}
	r := record{metadata: m, Key: []byte(key)}
	elem := c.items[key]
	if r.dead() || elem == nil {
		return r, false, nil
	}
	item := elem.Value.(*entry).value
	if !item.Compressed {
		r.Value = bytes.Clone(item.Value)
	} else {
		value, err := c.decompress(item.Value)
		if err != nil {
			return r, false, err
		}
		r.Value = value
	}
	return r, true, nil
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
	var current record
	var exists bool
	if c.items[key] != nil {
		var err error
		current, exists, err = c.currentLocked(key)
		if err != nil {
			return record{}, false, err
		}
	}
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
	m, err := c.revisionLocked(string(r.Key))
	if err != nil {
		return err
	}
	switch r.Version.compare(m.Version) {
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
	return c.installValueLocked(string(r.Key), r, durable, false)
}

func (c *Cache) installValueLocked(key string, r record, durable, owned bool) error {
	delta := revisionSize(key, r.metadata)
	if previous, exists := c.versions[key]; exists {
		delta -= revisionSize(key, previous)
	}
	if !c.localOnly || !r.dead() {
		if err := c.reserveLocked(key, delta); err != nil {
			return err
		}
	}
	if durable && c.persistenceManager != nil {
		if err := c.persistenceManager.append(r); err != nil {
			return err
		}
	}
	c.clock = max(c.clock, r.Version.Tick)
	if r.dead() {
		if elem := c.items[key]; elem != nil {
			c.removeElement(elem)
		}
		if !c.localOnly {
			c.versionBytes += delta
			c.versions[key] = r.metadata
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
	c.storeLocked(key, r.Value, expiry, owned)
	// Replacement with a larger value can remove the previous item first.
	if _, exists := c.versions[key]; !exists {
		delta = revisionSize(key, r.metadata)
	}
	c.versionBytes += delta
	c.versions[key] = r.metadata
	return nil
}
