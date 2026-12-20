package src

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strconv"
)

// The type lives in metadata rather than a byte prefix in a string value.
// All keys share one namespace, one version, one expiry and one WAL record.
const maxElements = 65536

type collection struct {
	keys   []string          // list positions, or insertion order for mapped collections
	fields map[string]string // hash values, set membership or sorted set scores
}

type commandError string

func (err commandError) Error() string { return string(err) }

const (
	badCollection   = commandError("-ERR invalid collection record")
	collectionLimit = commandError("-ERR collection size limit exceeded")
	badArguments    = commandError(syntax)
	badInteger      = commandError("-ERR value is not an integer or out of range")
)

func (c *collection) put(k, v string) bool {
	_, exists := c.fields[k]
	if !exists {
		c.keys = append(c.keys, k)
	}
	c.fields[k] = v
	return !exists
}

func (c *collection) remove(keys []string) int {
	n := len(c.fields)
	for _, k := range keys {
		delete(c.fields, k)
	}
	if n != len(c.fields) {
		c.keys = slices.DeleteFunc(c.keys, func(k string) bool { _, exists := c.fields[k]; return !exists })
	}
	return n - len(c.fields)
}

// Length-prefixed bytes can carry NUL, CRLF and non-UTF8 members.
// Never size an allocation from a length supplied by a peer.
func decodeCollection(kind string, r record, exists bool) (*collection, error) {
	c := &collection{}
	if kind != "list" {
		c.fields = make(map[string]string)
	}
	if !exists {
		return c, nil
	}
	if r.Kind != kind {
		return nil, errWrongType
	}
	if len(r.Value) == 0 {
		return nil, badCollection
	}
	data := r.Value
	next := func() (string, bool) {
		n, off := binary.Uvarint(data)
		if off <= 0 || n > uint64(len(data)-off) {
			return "", false
		}
		v := string(data[off : off+int(n)])
		data = data[off+int(n):]
		return v, true
	}
	for len(data) > 0 {
		k, ok := next()
		if !ok || len(c.keys) >= maxElements {
			return nil, badCollection
		}
		if kind == "list" {
			c.keys = append(c.keys, k)
			continue
		}
		var v string
		if kind != "set" {
			v, ok = next()
			if !ok {
				return nil, badCollection
			}
			if kind == "zset" {
				if _, err := parseScore(v); err != nil {
					return nil, badCollection
				}
			}
		}
		if !c.put(k, v) {
			return nil, badCollection
		}
	}
	return c, nil
}

func (c *collection) encode(kind string) ([]byte, error) {
	if len(c.keys) > maxElements {
		return nil, collectionLimit
	}
	var data []byte
	appendField := func(s string) bool {
		data = binary.AppendUvarint(data, uint64(len(s)))
		if len(data)+len(s) > maxValueBytes {
			return false
		}
		data = append(data, s...)
		return true
	}
	for _, k := range c.keys {
		if !appendField(k) || ((kind == "hash" || kind == "zset") && !appendField(c.fields[k])) {
			return nil, collectionLimit
		}
	}
	return data, nil
}

// The closure prepares a reply, but the socket is written only after the
// coordinator has confirmed the mutation. Invalid commands never commit.
func (s *respSession) runCollection(kind, cmd string, a []string, write bool) {
	if len(a) < 2 {
		s.line(syntax)
		return
	}
	key := a[1]
	var reply any
	apply := func(r record, exists bool) (record, bool, error) {
		c, err := decodeCollection(kind, r, exists)
		if err != nil {
			return record{}, false, err
		}
		var changed bool
		switch kind {
		case "list":
			reply, changed, err = c.list(cmd, a[2:])
		case "hash", "set":
			reply, changed, err = c.mapped(cmd, a[2:])
		case "zset":
			reply, changed, err = c.sorted(cmd, a[2:])
		}
		if err != nil || !changed {
			return record{}, false, err
		}
		if len(c.keys) == 0 {
			return deleteValue(r, exists)
		}
		if !exists {
			r = record{}
		}
		r.Kind = kind
		r.Value, err = c.encode(kind)
		return r, true, err
	}
	if write {
		if !s.refresh(key) {
			return
		}
		if _, _, ok := s.change(key, apply); !ok {
			return
		}
	} else {
		r, exists, err := s.cs.readRecord(s.ctx, key, s.level)
		if err != nil {
			s.line(readFailure)
			return
		}
		if _, _, err = apply(r, exists); err != nil {
			if errors.Is(err, errWrongType) {
				s.line("-" + errWrongType.Error())
			} else {
				s.line(err.Error())
			}
			return
		}
	}
	s.collectionReply(reply)
}

type nullArray struct{}
type statusOK struct{}
type hashPairs []string
type setMembers []string
type scoredMembers []scored
type score string

func (s *respSession) collectionReply(reply any) {
	switch v := reply.(type) {
	case nil:
		s.null()
	case nullArray:
		if s.resp3 {
			s.null()
		} else {
			s.line("*-1")
		}
	case statusOK:
		s.line("+OK")
	case int64:
		s.integer(v)
	case int:
		s.integer(int64(v))
	case bool:
		if v {
			s.integer(1)
		} else {
			s.integer(0)
		}
	case string:
		s.bulk(v)
	case score:
		if s.resp3 {
			s.line("," + string(v))
		} else {
			s.bulk(string(v))
		}
	case []any:
		s.line("*" + strconv.Itoa(len(v)))
		for _, item := range v {
			s.collectionReply(item)
		}
	case []string:
		s.line("*" + strconv.Itoa(len(v)))
		for _, item := range v {
			s.bulk(item)
		}
	case hashPairs:
		if s.resp3 {
			s.line("%" + strconv.Itoa(len(v)/2))
		} else {
			s.line("*" + strconv.Itoa(len(v)))
		}
		for _, item := range v {
			s.bulk(item)
		}
	case setMembers:
		if s.resp3 {
			s.line("~" + strconv.Itoa(len(v)))
		} else {
			s.line("*" + strconv.Itoa(len(v)))
		}
		for _, item := range v {
			s.bulk(item)
		}
	case scoredMembers:
		if s.resp3 {
			s.line("*" + strconv.Itoa(len(v)))
		} else {
			s.line("*" + strconv.Itoa(2*len(v)))
		}
		for _, item := range v {
			if s.resp3 {
				s.line("*2")
			}
			s.bulk(item.member)
			s.collectionReply(score(formatScore(item.value)))
		}
	}
}

func strictInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && strconv.FormatInt(n, 10) == s
}

func (c *collection) mapped(cmd string, args []string) (any, bool, error) {
	switch cmd {
	case "HSET", "HMSET", "HSETNX":
		if len(args) == 0 || len(args)%2 != 0 || (cmd == "HSETNX" && len(args) != 2) {
			return nil, false, badArguments
		}
		if _, exists := c.fields[args[0]]; exists && cmd == "HSETNX" {
			return 0, false, nil
		}
		added := 0
		for i := 0; i < len(args); i += 2 {
			if c.put(args[i], args[i+1]) {
				added++
			}
		}
		if cmd == "HMSET" {
			return statusOK{}, true, nil
		}
		return added, true, nil
	case "HINCRBY":
		if len(args) != 2 {
			return nil, false, badArguments
		}
		delta, ok := strictInt(args[1])
		if !ok {
			return nil, false, badInteger
		}
		var old int64
		if v, found := c.fields[args[0]]; found {
			old, ok = strictInt(v)
			if !ok {
				return nil, false, commandError("-ERR hash value is not an integer")
			}
		}
		if (delta > 0 && old > math.MaxInt64-delta) || (delta < 0 && old < math.MinInt64-delta) {
			return nil, false, commandError("-ERR increment or decrement would overflow")
		}
		c.put(args[0], strconv.FormatInt(old+delta, 10))
		return old + delta, true, nil
	case "SADD", "SREM", "HDEL":
		if len(args) == 0 {
			return nil, false, badArguments
		}
		n := 0
		if cmd == "SADD" {
			for _, v := range args {
				if c.put(v, "") {
					n++
				}
			}
		} else {
			n = c.remove(args)
		}
		return n, n > 0, nil
	case "HGET", "HEXISTS", "HSTRLEN", "SISMEMBER":
		if len(args) != 1 {
			return nil, false, badArguments
		}
		v, ok := c.fields[args[0]]
		switch cmd {
		case "HEXISTS", "SISMEMBER":
			return ok, false, nil
		case "HSTRLEN":
			return len(v), false, nil
		}
		if !ok {
			return nil, false, nil
		}
		return v, false, nil
	case "HMGET", "SMISMEMBER":
		if len(args) == 0 {
			return nil, false, badArguments
		}
		reply := make([]any, len(args))
		size := 0
		for i, k := range args {
			v, ok := c.fields[k]
			if cmd == "SMISMEMBER" {
				reply[i] = ok
			} else if ok {
				size += len(v)
				if size > maxValueBytes {
					return nil, false, collectionLimit
				}
				reply[i] = v
			}
		}
		return reply, false, nil
	}
	if len(args) != 0 {
		return nil, false, badArguments
	}
	switch cmd {
	case "HLEN", "SCARD":
		return len(c.keys), false, nil
	case "HKEYS":
		return c.keys, false, nil
	case "SMEMBERS":
		return setMembers(c.keys), false, nil
	case "HGETALL", "HVALS":
		var pairs []string
		for _, k := range c.keys {
			if cmd == "HGETALL" {
				pairs = append(pairs, k)
			}
			pairs = append(pairs, c.fields[k])
		}
		if cmd == "HGETALL" {
			return hashPairs(pairs), false, nil
		}
		return pairs, false, nil
	}
	return nil, false, badArguments
}

// Rank endpoints are inclusive and can be negative offsets from the tail.
func span(n int, args []string) (int, int, error) {
	if len(args) != 2 {
		return 0, 0, badArguments
	}
	first, ok1 := strictInt(args[0])
	last, ok2 := strictInt(args[1])
	if !ok1 || !ok2 {
		return 0, 0, badInteger
	}
	if first < 0 {
		first += int64(n)
	}
	if last < 0 {
		last += int64(n)
	}
	first = max(first, 0)
	last = min(last, int64(n)-1)
	if first > last {
		return 0, 0, nil
	}
	return int(first), int(last + 1), nil
}

func (c *collection) list(cmd string, args []string) (any, bool, error) {
	n := len(c.keys)
	switch cmd {
	case "LPUSH", "RPUSH", "LPUSHX", "RPUSHX":
		if len(args) == 0 {
			return nil, false, badArguments
		}
		if n == 0 && cmd[len(cmd)-1] == 'X' {
			return 0, false, nil
		}
		if cmd[0] == 'L' {
			head := slices.Clone(args)
			slices.Reverse(head)
			c.keys = append(head, c.keys...)
		} else {
			c.keys = append(c.keys, args...)
		}
		return len(c.keys), true, nil
	case "LLEN":
		if len(args) != 0 {
			return nil, false, badArguments
		}
		return n, false, nil
	case "LINDEX", "LSET":
		if (cmd == "LINDEX" && len(args) != 1) || (cmd == "LSET" && len(args) != 2) {
			return nil, false, badArguments
		}
		idx, ok := strictInt(args[0])
		if !ok {
			return nil, false, badInteger
		}
		if idx < 0 {
			idx += int64(n)
		}
		if idx < 0 || idx >= int64(n) {
			if cmd == "LINDEX" {
				return nil, false, nil
			}
			if n == 0 {
				return nil, false, commandError("-ERR no such key")
			}
			return nil, false, commandError("-ERR index out of range")
		}
		if cmd == "LINDEX" {
			return c.keys[idx], false, nil
		}
		c.keys[idx] = args[1]
		return statusOK{}, true, nil
	case "LRANGE", "LTRIM":
		i, j, err := span(n, args)
		if err != nil {
			return nil, false, err
		}
		if cmd == "LRANGE" {
			return c.keys[i:j], false, nil
		}
		c.keys = c.keys[i:j]
		return statusOK{}, j-i != n, nil
	case "LPOP", "RPOP":
		if len(args) > 1 {
			return nil, false, badArguments
		}
		count := 1
		if len(args) == 1 {
			v, ok := strictInt(args[0])
			if !ok || v < 0 {
				return nil, false, commandError("-ERR value is out of range, must be positive")
			}
			count = int(min(v, int64(n)))
		}
		if n == 0 {
			if len(args) == 1 {
				return nullArray{}, false, nil
			}
			return nil, false, nil
		}
		var result []string
		if cmd == "LPOP" {
			result, c.keys = c.keys[:count], c.keys[count:]
		} else {
			result, c.keys = c.keys[n-count:], c.keys[:n-count]
			slices.Reverse(result)
		}
		if len(args) == 0 {
			return result[0], true, nil
		}
		return result, count > 0, nil
	}
	return nil, false, badArguments
}
