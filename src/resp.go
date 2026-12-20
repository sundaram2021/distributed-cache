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

// ServeRESP serves a small string-command subset over an existing listener.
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
			reader := bufio.NewReader(conn)
			for {
				conn.SetDeadline(time.Now().Add(2 * time.Minute))
				args, err := readRESP(reader)
				if err != nil {
					if !errors.Is(err, io.EOF) {
						io.WriteString(conn, "-ERR invalid or oversized request\r\n")
					}
					return
				}
				quit := session.execute(args)
				if err := session.w.Flush(); err != nil || quit {
					return
				}
			}
		}()
	}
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
	n, err := readLength(reader, '*', 128)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, errFrame
	}
	args := make([]string, n)
	remaining := maxValueBytes + maxKeyBytes + 1024
	for i := range args {
		size, err := readLength(reader, '$', remaining)
		if err != nil {
			return nil, errFrame
		}
		remaining -= size
		data := make([]byte, size+2)
		if _, err := io.ReadFull(reader, data); err != nil || data[size] != '\r' || data[size+1] != '\n' {
			return nil, errFrame
		}
		args[i] = string(data[:size])
	}
	return args, nil
}

type respSession struct {
	cs    *CacheServer
	ctx   context.Context
	level ConsistencyLevel
	w     *bufio.Writer
	resp3 bool
}

func (s *respSession) line(v string)   { s.w.WriteString(v + "\r\n") }
func (s *respSession) integer(n int64) { s.line(":" + strconv.FormatInt(n, 10)) }
func (s *respSession) bulk(v string)   { s.line("$" + strconv.Itoa(len(v))); s.line(v) }
func (s *respSession) null() {
	if s.resp3 {
		s.line("_")
	} else {
		s.line("$-1")
	}
}
func (s *respSession) read(key string) {
	if v, ok := s.cs.cache.Get(key); ok {
		s.bulk(v)
	} else {
		s.null()
	}
}

func (s *respSession) change(key string, fn mutation) (record, bool, bool) {
	r, existed, err := s.cs.coordinate(s.ctx, key, fn, s.level)
	if err != nil {
		if errors.Is(err, errNumber) {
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

func (s *respSession) set(args []string) {
	if len(args) < 3 || len(args[2]) > maxValueBytes {
		s.line(syntax)
		return
	}
	var expires int64
	var condition string
	for i := 3; i < len(args); i++ {
		opt := strings.ToUpper(args[i])
		switch opt {
		case "EX", "PX":
			if i+1 >= len(args) || expires != 0 {
				s.line(syntax)
				return
			}
			i++
			unit := time.Second
			if opt == "PX" {
				unit = time.Millisecond
			}
			var err error
			expires, err = deadline(args[i], unit)
			if err != nil || expires < 0 {
				s.line(badExpiry)
				return
			}
		case "NX", "XX":
			if condition != "" {
				s.line(syntax)
				return
			}
			condition = opt
		default:
			s.line(syntax)
			return
		}
	}
	r, _, ok := s.change(args[1], func(prev record, exists bool) (record, bool, error) {
		if (condition == "NX" && exists) || (condition == "XX" && !exists) {
			return record{}, false, nil
		}
		return replaceValue([]byte(args[2]), expires)(prev, exists)
	})
	if ok {
		if r.Version.Tick == 0 {
			s.null()
		} else {
			s.line("+OK")
		}
	}
}

var errNumber = errors.New("invalid integer")
var errOverflow = errors.New("integer overflow")

func (s *respSession) increment(key string, delta int64) {
	var next int64
	_, _, ok := s.change(key, func(r record, exists bool) (record, bool, error) {
		var n int64
		if exists {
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
	if len(a) > 1 && len(a[1]) > maxKeyBytes && cmd != "PING" && cmd != "ECHO" {
		s.line("-ERR key too long")
		return false
	}
	switch cmd {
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
		if len(a) > 2 || (len(a) == 2 && a[1] != "2" && a[1] != "3") {
			s.line("-NOPROTO unsupported protocol version")
			break
		}
		if len(a) == 2 {
			s.resp3 = a[1] == "3"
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
		if len(a) == 4 && strings.EqualFold(a[1], "SETINFO") {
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
	case "MGET", "DEL", "EXISTS":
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
			s.line("*" + strconv.Itoa(len(a)-1))
			for _, k := range a[1:] {
				s.read(k)
			}
			break
		}
		count := int64(0)
		for _, k := range a[1:] {
			if cmd == "DEL" {
				_, exists, ok := s.change(k, deleteValue)
				if !ok {
					return false
				}
				if exists {
					count++
				}
			} else if _, ok := s.cs.cache.Get(k); ok {
				count++
			}
		}
		s.integer(count)
	case "SET":
		s.set(a)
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
	case "TTL", "PTTL":
		if len(a) != 2 {
			s.line(syntax)
			break
		}
		s.cs.cache.mu.RLock()
		m := s.cs.cache.versions[a[1]]
		exists := s.cs.cache.items[a[1]] != nil && !m.dead()
		s.cs.cache.mu.RUnlock()
		if !exists {
			s.integer(-2)
		} else if m.ExpiresAt == 0 {
			s.integer(-1)
		} else {
			left := max(int64(0), m.ExpiresAt-time.Now().UnixNano())
			if cmd == "TTL" {
				s.integer((left + int64(time.Second/2)) / int64(time.Second))
			} else {
				s.integer(left / int64(time.Millisecond))
			}
		}
	case "EXPIRE", "PEXPIRE", "PERSIST":
		var expiry int64
		if cmd == "PERSIST" {
			if len(a) != 2 {
				s.line(syntax)
				break
			}
		} else {
			if len(a) != 3 {
				s.line(syntax)
				break
			}
			unit := time.Second
			if cmd == "PEXPIRE" {
				unit = time.Millisecond
			}
			var err error
			expiry, err = deadline(a[2], unit)
			if err != nil {
				s.line(badExpiry)
				break
			}
		}
		r, _, ok := s.change(a[1], func(current record, exists bool) (record, bool, error) {
			if !exists || (cmd == "PERSIST" && current.ExpiresAt == 0) {
				return record{}, false, nil
			}
			if expiry < 0 {
				return deleteValue(current, true)
			}
			current.ExpiresAt = expiry
			return current, true, nil
		})
		if ok {
			if r.Version.Tick != 0 {
				s.integer(1)
			} else {
				s.integer(0)
			}
		}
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
	default:
		s.line("-ERR unknown command")
	}
	return false
}
