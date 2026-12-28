package src

import "time"

// Batch only small, unconditional local operations that have already arrived.
// No network I/O, persistence, decompression or wait for more input under mu.
type localBatch struct {
	session *respSession
	ops     [16]struct {
		args   [3]string
		result cacheValue
		err    error
	}
	n int
}

func (b *localBatch) queue(args []string) bool {
	s := b.session
	c := s.cs.cache
	if !c.localOnly || (s.cs.RequiresAuth() && !s.authenticated) || len(args) < 2 || len(args[1]) > 1024 {
		return false
	}
	switch args[0] {
	case "GET", "DEL":
		if len(args) != 2 {
			return false
		}
	case "SET":
		if len(args) != 3 || len(args[2]) > 4096 || int64(len(args[2])) > c.maxSize ||
			(c.config.EnableCompression && len(args[2]) > c.config.CompressionThreshold) {
			return false
		}
	default:
		return false
	}
	copy(b.ops[b.n].args[:], args)
	b.n++
	if b.n == len(b.ops) {
		b.flush()
	}
	return true
}

func (b *localBatch) flush() {
	if b.n == 0 {
		return
	}
	s := b.session
	c := s.cs.cache
	ops := b.ops[:b.n]
	b.n = 0
	if !s.cs.rateLimiter.take(len(ops)) {
		// Preserve the per-command decision when near the rate limit.
		for i := range ops {
			a := ops[i].args[:]
			if a[0] != "SET" {
				a = a[:2]
			}
			s.execute(a)
		}
		clear(ops)
		return
	}
	c.mu.Lock()
	for i := range ops {
		op := &ops[i]
		key := op.args[1]
		switch op.args[0] {
		case "GET":
			op.result = c.lookupLocked(key, true)
		case "SET":
			// The parser and queue have validated sizes. This private copy
			// can become the stored value without decoding the old one.
			r := record{Value: []byte(op.args[2])}
			r.Version = version{Tick: max(time.Now().UnixNano(), c.clock+1), Origin: c.nodeID}
			op.err = c.installValueLocked(key, r, false, true)
		case "DEL":
			if elem := c.items[key]; elem != nil {
				op.result.found = !c.versions[key].dead()
				c.removeElement(elem)
			}
			c.stats.Deletes++
		}
	}
	c.mu.Unlock()
	for i := range ops {
		op := &ops[i]
		switch op.args[0] {
		case "GET":
			v, ok, err := op.result.read(c)
			if err != nil {
				s.line("-" + err.Error())
			} else {
				s.optional(v, ok)
			}
		case "SET":
			if op.err != nil {
				s.line("-ERR write failed or insufficient acknowledgements")
			} else {
				s.line("+OK")
			}
		case "DEL":
			if op.result.found {
				s.line(":1")
			} else {
				s.line(":0")
			}
		}
	}
	clear(ops)
}
