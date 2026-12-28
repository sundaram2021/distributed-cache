package src

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"

	"go.etcd.io/bbolt"
)

// A peer can return arbitrarily late. Never age out the last known revision
// of an absent key on a replicated store. Keep recent ones in RAM and spill
// older absences to a disposable index. The WAL, when enabled, is the only
// durable source of truth. All operations here run under the cache lock.
const maxIdleRevisions = 4096

type revisionIndex struct {
	db            *bbolt.DB
	aead          cipher.AEAD
	salt          [32]byte
	count         int
	removeOnClose bool
}

var revisionsBucket = []byte("revisions")

func newRevisionIndex() (*revisionIndex, error) {
	idx := &revisionIndex{}
	var key [32]byte
	rand.Read(key[:])
	rand.Read(idx.salt[:])
	aead, err := newAEAD(hex.EncodeToString(key[:]))
	if err != nil {
		return nil, err
	}
	idx.aead = aead
	f, err := os.CreateTemp("", "dcache-revisions-*.db")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	if err = f.Close(); err != nil {
		os.Remove(path)
		return nil, err
	}
	// This scratch index is never reopened or used for crash recovery.
	idx.db, err = bbolt.Open(path, 0600, &bbolt.Options{NoSync: true})
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	// Unix can unlink an open file. Other platforms remove it on close.
	idx.removeOnClose = os.Remove(path) != nil
	return idx, nil
}

func (idx *revisionIndex) close() error {
	if idx == nil {
		return nil
	}
	path := idx.db.Path()
	err := idx.db.Close()
	if !idx.removeOnClose {
		return err
	}
	if e := os.Remove(path); e != nil && !errors.Is(e, os.ErrNotExist) {
		return errors.Join(err, e)
	}
	return err
}

// bbolt limits key lengths and disallows empty keys. Store the original
// binary key inside the authenticated payload and verify it on lookup.
func (idx *revisionIndex) id(key string) []byte {
	h := sha256.New()
	h.Write(idx.salt[:])
	h.Write([]byte(key))
	return h.Sum(nil)
}

func (idx *revisionIndex) decode(id, data []byte) (record, error) {
	plain, err := idx.aead.Open(nil, nil, data, id)
	if err != nil {
		return record{}, err
	}
	var r record
	if json.Unmarshal(plain, &r) != nil || !r.valid() {
		return record{}, errors.New("invalid revision index entry")
	}
	return r, nil
}

func (c *Cache) revisionLocked(key string) (metadata, error) {
	m, found := c.versions[key]
	if found || c.cold == nil {
		return m, nil
	}
	idx := c.cold
	err := idx.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(revisionsBucket)
		if b == nil {
			return nil
		}
		id := idx.id(key)
		data := b.Get(id)
		if data == nil {
			return nil
		}
		r, err := idx.decode(id, data)
		if err != nil {
			return err
		}
		if string(r.Key) != key {
			return errors.New("revision key mismatch")
		}
		m = r.metadata
		return nil
	})
	return m, err
}

func revisionSize(key string, m metadata) int64 {
	return int64(192 + len(key) + len(m.Version.Origin))
}

func (c *Cache) forgetLocked(key string) {
	if old, ok := c.versions[key]; ok {
		c.versionBytes -= revisionSize(key, old)
		delete(c.versions, key)
	}
}

// Reclaim a batch before appending a new write. On any error the full
// in-memory set still guards against delayed replication.
func (c *Cache) reserveLocked(key string, delta int64) error {
	limit := c.config.VersionBudget
	if limit <= 0 || delta <= 0 {
		return nil
	}
	excess := c.versionBytes + delta - limit
	if excess > 0 {
		for k, elem := range c.items {
			if k != key && c.versions[k].dead() {
				c.removeElement(elem)
				c.stats.Expired++
			}
		}
		excess = c.versionBytes + delta - limit
	}
	if excess <= 0 && len(c.versions)-len(c.items) < maxIdleRevisions {
		return nil
	}
	var keys []string
	var freed int64
	for k, m := range c.versions {
		if k == key || c.items[k] != nil {
			continue
		}
		keys = append(keys, k)
		freed += revisionSize(k, m)
		if freed >= excess && (len(keys) >= 512 || freed >= 1<<20) {
			break
		}
	}
	if freed < excess {
		return errors.New("revision metadata full: increase cache.version_budget_bytes")
	}
	if len(keys) == 0 {
		return nil
	}
	if c.cold == nil {
		idx, err := newRevisionIndex()
		if err != nil {
			return err
		}
		c.cold = idx
	}
	idx := c.cold
	added := 0
	err := idx.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(revisionsBucket)
		if err != nil {
			return err
		}
		for _, k := range keys {
			id := idx.id(k)
			if prev := b.Get(id); prev == nil {
				added++
			} else {
				old, err := idx.decode(id, prev)
				if err != nil {
					return err
				}
				if string(old.Key) != k {
					return errors.New("revision key mismatch")
				}
			}
			data, err := json.Marshal(record{Key: []byte(k), metadata: c.versions[k]})
			if err != nil {
				return err
			}
			if err = b.Put(id, idx.aead.Seal(nil, nil, data, id)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	idx.count += added
	for _, k := range keys {
		c.forgetLocked(k)
	}
	return nil
}

// Advance by a bounded page. A newer hot entry shadows the old disk copy.
// Never keep a transaction or cache lock open across peer I/O.
func (c *Cache) coldPageLocked(after []byte) ([]hint, []byte, error) {
	idx := c.cold
	if idx == nil {
		return nil, nil, nil
	}
	var page []hint
	var next []byte
	err := idx.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(revisionsBucket)
		if b == nil {
			return nil
		}
		cursor := b.Cursor()
		id, v := cursor.First()
		if after != nil {
			id, v = cursor.Seek(after)
			if bytes.Equal(id, after) {
				id, v = cursor.Next()
			}
		}
		for i := 0; id != nil; i++ {
			r, err := idx.decode(id, v)
			if err != nil {
				return err
			}
			if _, shadowed := c.versions[string(r.Key)]; !shadowed && r.dead() {
				page = append(page, hint{Key: r.Key, Version: r.Version})
			}
			if i+1 == repairBatch {
				next = bytes.Clone(id)
				break
			}
			id, v = cursor.Next()
		}
		return nil
	})
	return page, next, err
}
