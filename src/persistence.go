package src

import (
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// WALEntry retains the original public entry type. The disk format also
// stores the revision and an absolute expiry shared with replicas.
type WALEntry struct {
	Timestamp time.Time
	Operation string
	Key       string
	Value     []byte
	TTL       time.Duration
}

const walMagic = "DCACHE-1\n"
const encryptedMagic = "DCACHE-2\n"
const maxFrame = 12 << 20

type PersistenceManager struct {
	mu          sync.Mutex
	walFile     *os.File
	lock        *os.File
	compactAt   int64
	compactions uint64
	config      PersistenceConfig
	failed      error
	aead        cipher.AEAD
}

func NewPersistenceManager(cfg *PersistenceConfig) (*PersistenceManager, error) {
	if cfg != nil && !cfg.Enabled && cfg.EncryptionKeyFile != "" {
		return nil, errors.New("encryption requires an enabled WAL")
	}
	if cfg == nil || !cfg.Enabled {
		return nil, nil
	}
	if cfg.WALDir == "" {
		return nil, errors.New("WAL directory is required")
	}
	var aead cipher.AEAD
	if cfg.EncryptionKeyFile != "" {
		raw, err := os.ReadFile(cfg.EncryptionKeyFile)
		if err != nil {
			return nil, err
		}
		aead, err = newAEAD(string(raw))
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(cfg.WALDir, 0700); err != nil {
		return nil, err
	}
	if cfg.CompactionSize < 0 {
		return nil, errors.New("negative WAL compaction size")
	}
	lock, err := acquireWALLock(filepath.Join(cfg.WALDir, "cache.lock"))
	if err != nil {
		return nil, fmt.Errorf("cannot acquire exclusive WAL directory lock: %w", err)
	}
	// A previous process may have stopped before replacing the WAL. Its
	// staging file is disposable only after acquiring exclusive ownership.
	if err := os.Remove(filepath.Join(cfg.WALDir, ".cache.wal.compacting")); err != nil && !errors.Is(err, os.ErrNotExist) {
		lock.Close()
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(cfg.WALDir, "cache.wal"), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		lock.Close()
		return nil, err
	}
	pm := &PersistenceManager{walFile: f, aead: aead, config: *cfg, lock: lock, compactAt: cfg.CompactionSize}
	if err := pm.initializeLog(f); err != nil {
		pm.Close()
		return nil, err
	}
	if err := syncWALDir(cfg.WALDir); err != nil {
		pm.Close()
		return nil, err
	}
	return pm, nil
}

func (pm *PersistenceManager) startOffset() int64 {
	size := len(walMagic)
	if pm.aead != nil {
		size += pm.aead.Overhead()
	}
	return int64(size)
}

// An authenticated empty payload verifies the key even on an empty log.
// Never silently adopt an existing plaintext file when encryption is requested.
func (pm *PersistenceManager) initializeLog(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	magic := walMagic
	if pm.aead != nil {
		magic = encryptedMagic
	}
	header := []byte(magic)
	if info.Size() == 0 {
		if pm.aead != nil {
			header = append(header, pm.aead.Seal(nil, nil, nil, []byte(magic))...)
		}
		if _, err = f.Write(header); err != nil {
			return err
		}
		return f.Sync()
	}
	b := make([]byte, pm.startOffset())
	if _, err := f.ReadAt(b, 0); err != nil || string(b[:len(magic)]) != magic {
		return errors.New("unknown WAL format or encryption mode mismatch, refusing to overwrite")
	}
	if pm.aead != nil {
		if _, err := pm.aead.Open(nil, nil, b[len(magic):], header); err != nil {
			return errors.New("cannot authenticate WAL header, check the encryption key")
		}
	}
	return nil
}

func frameContext(offset int64) []byte {
	return binary.BigEndian.AppendUint64([]byte(encryptedMagic), uint64(offset))
}

// The CRC covers the stored bytes. Encrypted frames also authenticate their
// position. The log mutex serializes appends and compaction.
func (pm *PersistenceManager) writeFrame(w *os.File, r record) error {
	if !r.valid() {
		return errors.New("invalid WAL record")
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if pm.aead != nil {
		offset, err := w.Seek(0, io.SeekEnd)
		if err != nil {
			return err
		}
		data = pm.aead.Seal(nil, nil, data, frameContext(offset))
	}
	if len(data) > maxFrame {
		return errors.New("WAL frame too large")
	}
	size := uint32(len(data))
	var header [12]byte
	binary.BigEndian.PutUint32(header[:4], size)
	binary.BigEndian.PutUint32(header[4:8], ^size)
	binary.BigEndian.PutUint32(header[8:], crc32.ChecksumIEEE(data))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// No acknowledgement or visible mutation precedes a successful fsync.
// After an I/O error, fail closed until recovery inspects any partial tail.
func (pm *PersistenceManager) append(r record) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.failed != nil {
		return pm.failed
	}
	if pm.walFile == nil {
		return os.ErrClosed
	}
	// Compact before writing the next frame so a failed compaction never
	// creates a write that appears to have failed but replays on restart.
	if pm.compactAt > 0 {
		info, err := pm.walFile.Stat()
		if err != nil {
			return err
		}
		if info.Size() >= pm.compactAt {
			if err := pm.compactLocked(); err != nil {
				pm.failed = err
				return err
			}
		}
	}
	if err := pm.writeFrame(pm.walFile, r); err != nil {
		pm.failed = err
	} else {
		pm.failed = pm.walFile.Sync()
	}
	return pm.failed
}

func (pm *PersistenceManager) WriteEntry(op, key string, val []byte, ttl time.Duration) error {
	if pm == nil {
		return nil
	}
	now := time.Now()
	r := record{Key: []byte(key), Value: val, metadata: metadata{Version: version{Tick: now.UnixNano()}}}
	switch op {
	case "DELETE":
		r.Deleted = true
		r.Value = nil
	case "SET":
		if ttl != 0 {
			r.ExpiresAt = now.Add(ttl).UnixNano()
		}
	default:
		return fmt.Errorf("unknown operation %q", op)
	}
	return pm.append(r)
}

func (pm *PersistenceManager) Sync() error {
	if pm == nil {
		return nil
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.walFile == nil {
		return os.ErrClosed
	}
	if pm.failed != nil {
		return pm.failed
	}
	return pm.walFile.Sync()
}

func (pm *PersistenceManager) scan(visit func(record) error) error {
	f := pm.walFile
	if f == nil {
		return os.ErrClosed
	}
	offset := pm.startOffset()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	for {
		var header [12]byte
		_, err := io.ReadFull(f, header[:])
		if err == io.EOF {
			return nil
		}
		if err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return err
		}
		n := binary.BigEndian.Uint32(header[:4])
		if n == 0 || n > maxFrame || n != ^binary.BigEndian.Uint32(header[4:8]) {
			return fmt.Errorf("corrupt WAL header at %d", offset)
		}
		data := make([]byte, n)
		if _, err = io.ReadFull(f, data); err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return err
		}
		if crc32.ChecksumIEEE(data) != binary.BigEndian.Uint32(header[8:]) {
			return fmt.Errorf("WAL checksum mismatch at %d", offset)
		}
		if pm.aead != nil {
			data, err = pm.aead.Open(nil, nil, data, frameContext(offset))
			if err != nil {
				return fmt.Errorf("WAL authentication failed at %d", offset)
			}
		}
		var r record
		if err = json.Unmarshal(data, &r); err != nil || !r.valid() {
			return fmt.Errorf("invalid WAL payload at %d", offset)
		}
		if err := visit(r); err != nil {
			return err
		}
		offset += int64(len(header)) + int64(n)
	}
	log.Printf("Discarding incomplete WAL tail at byte %d", offset)
	if err := f.Truncate(offset); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	return f.Sync()
}

func (pm *PersistenceManager) LoadFromWAL(c *Cache) error {
	if pm == nil {
		return nil
	}
	// All operations take the cache lock before the log lock.
	c.mu.Lock()
	defer c.mu.Unlock()
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.scan(func(r record) error {
		m, err := c.revisionLocked(string(r.Key))
		if err != nil {
			return err
		}
		if r.Version.compare(m.Version) <= 0 {
			return nil
		}
		return c.installLocked(r, false)
	})
}

func (pm *PersistenceManager) Close() error {
	if pm == nil {
		return nil
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.walFile == nil {
		return nil
	}
	err := pm.walFile.Close()
	pm.walFile = nil
	return errors.Join(pm.failed, err, pm.lock.Close())
}

// CreateSnapshot writes the current records as a standalone recovery log.
func (pm *PersistenceManager) CreateSnapshot(c *Cache) error {
	if pm == nil || !pm.config.SnapshotEnabled {
		return nil
	}
	if err := os.MkdirAll(pm.config.DataDir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(pm.config.DataDir, "snapshot-*.wal")
	if err != nil {
		return err
	}
	defer f.Close()
	if err := pm.initializeLog(f); err != nil {
		return err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for key := range c.versions {
		r, live, err := c.currentLocked(key)
		if err != nil {
			return err
		}
		if live || r.dead() {
			if err := pm.writeFrame(f, r); err != nil {
				return err
			}
		}
	}
	var after []byte
	for {
		batch, next, err := c.coldPageLocked(after)
		if err != nil {
			return err
		}
		for _, h := range batch {
			r, _, err := c.currentLocked(string(h.Key))
			if err != nil {
				return err
			}
			if err = pm.writeFrame(f, r); err != nil {
				return err
			}
		}
		if next == nil {
			break
		}
		after = next
	}
	return f.Sync()
}

// CompactWAL copies the latest revision per key, including expiry and
// delete fences. Writers serialize with compaction under the same lock.
func (pm *PersistenceManager) CompactWAL() error {
	if pm == nil {
		return nil
	}
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.failed != nil {
		return pm.failed
	}
	return pm.compactLocked()
}

func (pm *PersistenceManager) compactLocked() error {
	// Two passes retain only a key/version index and one decoded frame.
	// Preserve write order, which matters for capacity eviction on restart.
	type position struct {
		ver version
		seq uint64
	}
	latest := make(map[string]position)
	var seq uint64
	if err := pm.scan(func(r record) error {
		seq++
		key := string(r.Key)
		if r.Version.compare(latest[key].ver) >= 0 {
			latest[key] = position{r.Version, seq}
		}
		return nil
	}); err != nil {
		return err
	}
	name := filepath.Join(pm.config.WALDir, ".cache.wal.compacting")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_APPEND|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if f != pm.walFile {
			f.Close()
			os.Remove(name)
		}
	}()
	if err := pm.initializeLog(f); err != nil {
		return err
	}
	seq = 0
	if err := pm.scan(func(r record) error {
		seq++
		if latest[string(r.Key)].seq != seq {
			return nil
		}
		if r.dead() {
			r.Value = nil
			r.Deleted = true
		}
		return pm.writeFrame(f, r)
	}); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	pm.walFile, err = replaceWAL(pm.walFile, f, filepath.Join(pm.config.WALDir, "cache.wal"))
	if err != nil {
		return err
	}
	if err := syncWALDir(pm.config.WALDir); err != nil {
		return err
	}
	pm.compactions++
	// Trigger on growth beyond the compacted live set. A node whose live
	// records exceed the threshold must not rewrite them on every append.
	if pm.config.CompactionSize > 0 {
		pm.compactAt = info.Size() + pm.config.CompactionSize
	}
	return nil
}
