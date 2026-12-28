package src

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ServeRESP serves the Redis-compatible command subset over an existing listener.
// Cancellation interrupts both Accept and idle client reads.
func (cs *CacheServer) ServeRESP(ctx context.Context, l net.Listener, level ConsistencyLevel) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	// Bound open connections and per-command parsing independently.
	slots := make(chan struct{}, 128)
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			session := respSession{cs: cs, level: level, ctx: ctx, w: bufio.NewWriter(conn)}
			batch := localBatch{session: &session}
			reader := bufio.NewReader(&pipelineReader{conn, &batch})
			var small [8]string
			for {
				args, err := readArgs(reader, small[:])
				if err != nil {
					batch.flush()
					session.w.Flush()
					if !errors.Is(err, io.EOF) {
						io.WriteString(conn, "-ERR invalid or oversized request\r\n")
					}
					return
				}
				quit := false
				if !batch.queue(args) {
					batch.flush()
					quit = session.execute(args)
				}
				clear(args)
				if quit || reader.Buffered() == 0 {
					batch.flush()
					if err := session.w.Flush(); err != nil || quit {
						return
					}
				}
			}
		}()
	}
}

// Flush pending replies before any blocking read, even in the middle of
// a fragmented pipeline. Complete buffered frames can share a socket write.
type pipelineReader struct {
	net.Conn
	batch *localBatch
}

func (r *pipelineReader) Read(p []byte) (int, error) {
	r.batch.flush()
	if err := r.batch.session.w.Flush(); err != nil {
		return 0, err
	}
	if err := r.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		return 0, err
	}
	return r.Conn.Read(p)
}

var errFrame = errors.New("invalid RESP frame")

func readLength(reader *bufio.Reader, prefix byte, limit int) (int, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return 0, err
	}
	if len(line) < 4 || line[0] != prefix || line[len(line)-2] != '\r' {
		return 0, errFrame
	}
	n, err := strconv.Atoi(string(line[1 : len(line)-2]))
	if err != nil || n < 0 || n > limit {
		return 0, errFrame
	}
	return n, nil
}

// Accept only arrays of bulk strings. Each payload is read by byte count,
// preserving embedded CRLF, NUL and non-UTF-8 bytes.
func readRESP(reader *bufio.Reader) ([]string, error) {
	return readArgs(reader, nil)
}
func readArgs(reader *bufio.Reader, args []string) ([]string, error) {
	n, err := readLength(reader, '*', 128)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, errFrame
	}
	if n > cap(args) {
		args = make([]string, n)
	} else {
		args = args[:n]
	}
	remaining := maxValueBytes + maxKeyBytes + 1024
	for i := range args {
		size, err := readLength(reader, '$', remaining)
		if err != nil {
			return nil, errFrame
		}
		remaining -= size
		if size+2 <= reader.Size() {
			data, err := reader.Peek(size + 2)
			if err != nil {
				return nil, errFrame
			}
			if data[size] != '\r' || data[size+1] != '\n' {
				return nil, errFrame
			}
			args[i] = string(data[:size])
			reader.Discard(size + 2)
			continue
		}
		data := make([]byte, size+2)
		if _, err := io.ReadFull(reader, data); err != nil || data[size] != '\r' || data[size+1] != '\n' {
			return nil, errFrame
		}
		args[i] = string(data[:size])
	}
	return args, nil
}

type respSession struct {
	cs            *CacheServer
	ctx           context.Context
	level         ConsistencyLevel
	w             *bufio.Writer
	resp3         bool
	authenticated bool
	clientName    string
}

func (s *respSession) line(v string)   { s.w.WriteString(v); s.w.WriteString("\r\n") }
func (s *respSession) integer(n int64) { s.line(":" + strconv.FormatInt(n, 10)) }
func (s *respSession) bulk(v string)   { s.bulkHeader(len(v)); s.line(v) }
func (s *respSession) bulkHeader(n int) {
	var scratch [24]byte
	scratch[0] = '$'
	header := strconv.AppendInt(scratch[:1], int64(n), 10)
	s.w.Write(append(header, '\r', '\n'))
}
func (s *respSession) null() {
	if s.resp3 {
		s.line("_")
	} else {
		s.line("$-1")
	}
}

const readFailure = "-TRYAGAIN required replicas unavailable"

func (s *respSession) read(key string) {
	if s.cs.raft == nil && (s.level == ONE || len(s.cs.peers) == 1) {
		value, found, err := s.cs.cache.localString(key)
		if err != nil {
			s.line("-" + err.Error())
			return
		}
		s.optional(value, found)
		return
	}
	v, found, err := s.cs.readRecord(s.ctx, key, s.level)
	if err != nil {
		s.line(readFailure)
		return
	}
	if found && v.Kind != "" {
		s.line("-" + errWrongType.Error())
		return
	}
	s.optional(v.Value, found && v.Kind == "")
}

func (s *respSession) optional(value []byte, found bool) {
	if found {
		s.bulkHeader(len(value))
		s.w.Write(value)
		s.w.WriteString("\r\n")
	} else {
		s.null()
	}
}

// Refresh locally before a conditional or read-modify-write operation.
// The actual mutation is serialized with other local writes, but this
// does not exclude concurrent writers on different coordinators.
func (s *respSession) refresh(key string) bool {
	if s.cs.raft != nil || s.level == ONE || len(s.cs.peers) <= 1 {
		return true
	}
	if _, _, err := s.cs.readRecord(s.ctx, key, s.level); err != nil {
		s.line(readFailure)
		return false
	}
	return true
}

func (s *respSession) change(key string, fn mutation) (record, bool, bool) {
	r, existed, err := s.cs.coordinate(s.ctx, key, fn, s.level)
	if err != nil {
		var userError commandError
		if errors.As(err, &userError) {
			s.line(userError.Error())
		} else if errors.Is(err, errWrongType) {
			s.line("-" + errWrongType.Error())
		} else if errors.Is(err, errRaftCapacity) {
			s.line("-OOM Raft cache full")
		} else if errors.Is(err, errRaftUnavailable) {
			s.line(readFailure)
		} else if errors.Is(err, errSpan) {
			s.line("-ERR string exceeds maximum size")
		} else if errors.Is(err, errNumber) {
			s.line("-ERR value is not an integer or out of range")
		} else if errors.Is(err, errOverflow) {
			s.line("-ERR increment or decrement would overflow")
		} else {
			s.line("-ERR write failed or insufficient acknowledgements")
		}
		return record{}, false, false
	}
	return r, existed, true
}

const syntax = "-ERR wrong number of arguments or syntax error"
const badExpiry = "-ERR invalid expire time"

func deadline(text string, unit time.Duration) (int64, error) {
	n, err := strconv.ParseInt(text, 10, 64)
	now := time.Now().UnixNano()
	if err != nil || n > (math.MaxInt64-now)/int64(unit) {
		return 0, errFrame
	}
	if n <= 0 {
		return -1, nil
	}
	return now + n*int64(unit), nil
}

var errNumber = errors.New("invalid integer")
var errOverflow = errors.New("integer overflow")

func (s *respSession) increment(key string, delta int64) {
	if !s.refresh(key) {
		return
	}
	var next int64
	_, _, ok := s.change(key, func(r record, exists bool) (record, bool, error) {
		var n int64
		if exists {
			if r.Kind != "" {
				return record{}, false, errWrongType
			}
			v, err := strconv.ParseInt(string(r.Value), 10, 64)
			if err != nil || strconv.FormatInt(v, 10) != string(r.Value) {
				return record{}, false, errNumber
			}
			n = v
		}
		if (delta > 0 && n > math.MaxInt64-delta) || (delta < 0 && n < math.MinInt64-delta) {
			return record{}, false, errOverflow
		}
		next = n + delta
		if !exists {
			r = record{}
		}
		r.Value = []byte(strconv.FormatInt(next, 10))
		return r, true, nil
	})
	if ok {
		s.integer(next)
	}
}

func (s *respSession) execute(a []string) bool {
	cmd := strings.ToUpper(a[0])
	if !s.cs.rateLimiter.Allow() {
		s.line("-ERR rate limit exceeded")
		return false
	}
	if s.cs.RequiresAuth() && !s.authenticated && cmd != "AUTH" && cmd != "HELLO" && cmd != "QUIT" {
		s.line(noAuth)
		return false
	}
	if len(a) > 1 && len(a[1]) > maxKeyBytes && cmd != "PING" && cmd != "ECHO" {
		s.line("-ERR key too long")
		return false
	}
	if s.forwardRaft(cmd, a) {
		return false
	}
	switch cmd {
	case "AUTH":
		s.auth(a[1:])
	case "PING", "ECHO":
		if len(a) == 1 && cmd == "PING" {
			s.line("+PONG")
		} else if len(a) == 2 {
			s.bulk(a[1])
		} else {
			s.line(syntax)
		}
	case "QUIT":
		s.line("+OK")
		return true
	case "HELLO":
		if !s.hello(a[1:]) {
			break
		}
		proto := int64(2)
		if s.resp3 {
			s.line("%6")
			proto = 3
		} else {
			s.line("*12")
		}
		s.bulk("server")
		s.bulk("distributed-cache")
		s.bulk("version")
		s.bulk("0.1.0")
		s.bulk("proto")
		s.integer(proto)
		s.bulk("mode")
		s.bulk("standalone")
		s.bulk("role")
		s.bulk("master")
		s.bulk("modules")
		s.line("*0")
	case "CLIENT":
		if len(a) == 3 && strings.EqualFold(a[1], "SETNAME") && validClientName(a[2]) {
			s.clientName = a[2]
			s.line("+OK")
		} else if len(a) == 2 && strings.EqualFold(a[1], "GETNAME") {
			s.optional([]byte(s.clientName), s.clientName != "")
		} else if len(a) == 4 && strings.EqualFold(a[1], "SETINFO") {
			s.line("+OK")
		} else {
			s.line("-ERR unsupported CLIENT command")
		}
	case "SELECT":
		if len(a) == 2 && a[1] == "0" {
			s.line("+OK")
		} else {
			s.line("-ERR only DB 0 is supported")
		}
	case "GET":
		if len(a) == 2 {
			s.read(a[1])
		} else {
			s.line(syntax)
		}
	case "MGET", "DEL", "EXISTS", "UNLINK":
		if len(a) < 2 {
			s.line(syntax)
			break
		}
		for _, k := range a[1:] {
			if len(k) > maxKeyBytes {
				s.line("-ERR key too long")
				return false
			}
		}
		if cmd == "MGET" {
			s.multiGet(a[1:])
			break
		}
		count := int64(0)
		for _, k := range a[1:] {
			if cmd == "DEL" || cmd == "UNLINK" {
				_, exists, ok := s.change(k, deleteValue)
				if !ok {
					return false
				}
				if exists {
					count++
				}
			} else if _, exists, err := s.cs.readRecord(s.ctx, k, s.level); err != nil {
				s.line(readFailure)
				return false
			} else if exists {
				count++
			}
		}
		s.integer(count)
	case "SET", "SETNX", "GETSET":
		s.set(a)
	case "STRLEN", "GETRANGE", "TYPE", "SUBSTR":
		s.inspectString(cmd, a)
	case "APPEND", "SETRANGE":
		s.writeRange(cmd, a)
	case "GETDEL", "GETEX":
		s.readChange(cmd, a)
	case "SETEX", "PSETEX":
		if len(a) != 4 {
			s.line(syntax)
			break
		}
		mode := "EX"
		if cmd == "PSETEX" {
			mode = "PX"
		}
		s.set([]string{"SET", a[1], a[3], mode, a[2]})
	case "TTL", "PTTL", "EXPIRETIME", "PEXPIRETIME":
		s.ttl(cmd, a)
	case "EXPIRE", "PEXPIRE", "EXPIREAT", "PEXPIREAT", "PERSIST":
		s.expire(cmd, a)
	case "INCR", "DECR", "INCRBY", "DECRBY":
		delta := int64(1)
		if strings.HasSuffix(cmd, "BY") {
			if len(a) != 3 {
				s.line(syntax)
				break
			}
			var err error
			delta, err = strconv.ParseInt(a[2], 10, 64)
			if err != nil || (cmd == "DECRBY" && delta == math.MinInt64) {
				s.line("-ERR integer out of range")
				break
			}
		} else if len(a) != 2 {
			s.line(syntax)
			break
		}
		if strings.HasPrefix(cmd, "DECR") {
			delta = -delta
		}
		s.increment(a[1], delta)
	case "HSET", "HMSET", "HSETNX", "HINCRBY", "HDEL":
		s.runCollection("hash", cmd, a, true)
	case "HGET", "HMGET", "HEXISTS", "HLEN", "HSTRLEN", "HKEYS", "HVALS", "HGETALL":
		s.runCollection("hash", cmd, a, false)
	case "SADD", "SREM":
		s.runCollection("set", cmd, a, true)
	case "SCARD", "SISMEMBER", "SMISMEMBER", "SMEMBERS":
		s.runCollection("set", cmd, a, false)
	case "LPUSH", "RPUSH", "LPUSHX", "RPUSHX", "LPOP", "RPOP", "LTRIM", "LSET":
		s.runCollection("list", cmd, a, true)
	case "LINDEX", "LRANGE", "LLEN":
		s.runCollection("list", cmd, a, false)
	case "ZADD", "ZREM", "ZINCRBY", "ZPOPMIN", "ZPOPMAX":
		s.runCollection("zset", cmd, a, true)
	case "ZRANGE", "ZREVRANGE", "ZRANGEBYSCORE", "ZREVRANGEBYSCORE", "ZRANK", "ZREVRANK", "ZSCORE", "ZMSCORE", "ZCARD", "ZCOUNT":
		s.runCollection("zset", cmd, a, false)
	default:
		s.line("-ERR unknown command")
	}
	return false
}

// Bound the aggregate before emitting an array header. Repeating a large
// value many times must not produce a partial frame through a follower.
func (s *respSession) multiGet(keys []string) {
	values := make([][]byte, len(keys))
	present := make([]bool, len(keys))
	budget := maxRaftReply - 4096
	for i, key := range keys {
		r, ok, err := s.cs.readRecord(s.ctx, key, s.level)
		if err != nil {
			s.line(readFailure)
			return
		}
		if !ok || r.Kind != "" {
			continue
		}
		budget -= len(r.Value)
		if budget < 0 {
			s.line("-ERR MGET reply too large")
			return
		}
		values[i], present[i] = r.Value, true
	}
	s.line("*" + strconv.Itoa(len(keys)))
	for i, v := range values {
		s.optional(v, present[i])
	}
}
