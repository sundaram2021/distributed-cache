package src

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

const noAuth = "-NOAUTH Authentication required."
const wrongPass = "-WRONGPASS invalid username-password pair or user is disabled."

var errSpan = errors.New("string exceeds maximum size")

func validClientName(name string) bool {
	if len(name) > 256 {
		return false
	}
	for _, c := range name {
		if c < 33 || c > 126 {
			return false
		}
	}
	return true
}

func (s *respSession) credentials(user, password string) bool {
	if !s.cs.RequiresAuth() {
		s.line("-ERR AUTH called without any password configured")
		return false
	}
	if user != "default" || !s.cs.Authenticate(password) {
		s.authenticated = false
		s.line(wrongPass)
		return false
	}
	return true
}
func (s *respSession) auth(args []string) {
	var user, pass string
	switch len(args) {
	case 1:
		user, pass = "default", args[0]
	case 2:
		user, pass = args[0], args[1]
	default:
		s.line(syntax)
		return
	}
	if s.credentials(user, pass) {
		s.authenticated = true
		s.line("+OK")
	}
}

// Parse every option before switching protocol or granting access.
func (s *respSession) hello(args []string) bool {
	proto, name := s.resp3, s.clientName
	if len(args) > 0 {
		if args[0] != "2" && args[0] != "3" {
			s.line("-NOPROTO unsupported protocol version")
			return false
		}
		proto = args[0] == "3"
	}
	var auth []string
	for i := 1; i < len(args); {
		switch {
		case strings.EqualFold(args[i], "AUTH") && i+2 < len(args) && auth == nil:
			auth = args[i+1 : i+3]
			i += 3
		case strings.EqualFold(args[i], "SETNAME") && i+1 < len(args) && validClientName(args[i+1]):
			name = args[i+1]
			i += 2
		default:
			s.line(syntax)
			return false
		}
	}
	if auth != nil {
		if !s.credentials(auth[0], auth[1]) {
			return false
		}
		s.authenticated = true
	}
	if s.cs.RequiresAuth() && !s.authenticated {
		s.line(noAuth)
		return false
	}
	s.resp3, s.clientName = proto, name
	return true
}

// All expiry timestamps share the WAL's absolute nanosecond representation.
func expiryAt(mode, value string) (int64, error) {
	units := time.Second
	if strings.HasPrefix(mode, "P") {
		units = time.Millisecond
	}
	if !strings.HasSuffix(mode, "AT") {
		return deadline(value, units)
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n > math.MaxInt64/int64(units) {
		return 0, errFrame
	}
	if n <= 0 {
		return -1, nil
	}
	return n * int64(units), nil
}

func (s *respSession) set(a []string) {
	cmd := strings.ToUpper(a[0])
	if len(a) < 3 || len(a[2]) > maxValueBytes || (cmd != "SET" && len(a) != 3) {
		s.line(syntax)
		return
	}
	var expires int64
	var condition string
	var keep bool
	get := cmd == "GETSET"
	if cmd == "SETNX" {
		condition = "NX"
	}
	for i := 3; i < len(a); i++ {
		opt := strings.ToUpper(a[i])
		switch opt {
		case "EX", "PX", "EXAT", "PXAT":
			if i+1 >= len(a) || expires != 0 || keep {
				s.line(syntax)
				return
			}
			i++
			var err error
			expires, err = expiryAt(opt, a[i])
			if err != nil || expires <= 0 {
				s.line(badExpiry)
				return
			}
		case "KEEPTTL":
			if expires != 0 || keep {
				s.line(syntax)
				return
			}
			keep = true
		case "NX", "XX":
			if condition != "" {
				s.line(syntax)
				return
			}
			condition = opt
		case "GET":
			get = true
		default:
			s.line(syntax)
			return
		}
	}
	key := a[1]
	if (keep || get || condition != "") && !s.refresh(key) {
		return
	}
	var old []byte
	r, existed, ok := s.change(key, func(prev record, exists bool) (record, bool, error) {
		if exists {
			if get && prev.Kind != "" {
				return record{}, false, errWrongType
			}
			old = prev.Value
			if keep {
				expires = prev.ExpiresAt
			}
		}
		if (condition == "NX" && exists) || (condition == "XX" && !exists) {
			return record{}, false, nil
		}
		return replaceValue([]byte(a[2]), expires)(prev, exists)
	})
	if !ok {
		return
	}
	switch {
	case get:
		s.optional(old, existed)
	case cmd == "SETNX":
		if r.Version.Tick == 0 {
			s.integer(0)
		} else {
			s.integer(1)
		}
	case r.Version.Tick == 0:
		s.null()
	default:
		s.line("+OK")
	}
}

func (s *respSession) ttl(cmd string, a []string) {
	if len(a) != 2 {
		s.line(syntax)
		return
	}
	r, found, err := s.cs.readRecord(s.ctx, a[1], s.level)
	exp := time.Unix(0, r.ExpiresAt)
	switch {
	case err != nil:
		s.line(readFailure)
	case !found:
		s.integer(-2)
	case r.ExpiresAt == 0:
		s.integer(-1)
	case cmd == "EXPIRETIME":
		s.integer(exp.Unix())
	case cmd == "PEXPIRETIME":
		s.integer(exp.UnixMilli())
	default:
		left := max(time.Duration(0), time.Until(exp))
		if cmd == "PTTL" {
			s.integer(left.Milliseconds())
		} else {
			s.integer(int64(left.Round(time.Second) / time.Second))
		}
	}
}

func (s *respSession) expire(cmd string, a []string) {
	var stamp int64
	var opt string
	if cmd == "PERSIST" {
		if len(a) != 2 {
			s.line(syntax)
			return
		}
	} else {
		if len(a) < 3 || len(a) > 4 {
			s.line(syntax)
			return
		}
		var err error
		stamp, err = expiryAt(cmd, a[2])
		if err != nil {
			s.line(badExpiry)
			return
		}
		if len(a) == 4 {
			opt = strings.ToUpper(a[3])
			switch opt {
			case "NX", "XX", "GT", "LT":
			default:
				s.line(syntax)
				return
			}
		}
	}
	if !s.refresh(a[1]) {
		return
	}
	r, _, ok := s.change(a[1], func(current record, exists bool) (record, bool, error) {
		old := current.ExpiresAt
		if !exists || (old == 0 && (cmd == "PERSIST" || opt == "XX" || opt == "GT")) ||
			(opt == "NX" && old != 0) || (opt == "GT" && stamp <= old) || (opt == "LT" && old != 0 && stamp >= old) {
			return record{}, false, nil
		}
		if stamp != 0 && stamp <= time.Now().UnixNano() {
			return deleteValue(current, true)
		}
		current.ExpiresAt = stamp
		return current, true, nil
	})
	if ok {
		if r.Version.Tick == 0 {
			s.integer(0)
		} else {
			s.integer(1)
		}
	}
}

func (s *respSession) readChange(cmd string, a []string) {
	var stamp int64
	switch {
	case cmd == "GETEX" && len(a) == 2:
		s.read(a[1])
		return
	case cmd == "GETEX" && len(a) == 3 && strings.EqualFold(a[2], "PERSIST"):
	case cmd == "GETEX" && len(a) == 4:
		mode := strings.ToUpper(a[2])
		switch mode {
		case "EX", "PX", "EXAT", "PXAT":
		default:
			s.line(syntax)
			return
		}
		var err error
		stamp, err = expiryAt(mode, a[3])
		if err != nil || stamp <= 0 {
			s.line(badExpiry)
			return
		}
	case cmd == "GETDEL" && len(a) == 2:
	default:
		s.line(syntax)
		return
	}
	if !s.refresh(a[1]) {
		return
	}
	var old []byte
	_, found, ok := s.change(a[1], func(cur record, exists bool) (record, bool, error) {
		if !exists {
			return record{}, false, nil
		}
		if cur.Kind != "" {
			return record{}, false, errWrongType
		}
		old = cur.Value
		if cmd == "GETDEL" || (stamp != 0 && stamp <= time.Now().UnixNano()) {
			return deleteValue(cur, true)
		}
		cur.ExpiresAt = stamp
		return cur, true, nil
	})
	if ok {
		s.optional(old, found)
	}
}

func (s *respSession) inspectString(cmd string, a []string) {
	var lo, hi int64
	switch cmd {
	case "TYPE", "STRLEN":
		if len(a) != 2 {
			s.line(syntax)
			return
		}
	default:
		if len(a) != 4 {
			s.line(syntax)
			return
		}
		var e1, e2 error
		lo, e1 = strconv.ParseInt(a[2], 10, 64)
		hi, e2 = strconv.ParseInt(a[3], 10, 64)
		if e1 != nil || e2 != nil {
			s.line("-ERR invalid range")
			return
		}
	}
	r, found, err := s.cs.readRecord(s.ctx, a[1], s.level)
	if err != nil {
		s.line(readFailure)
		return
	}
	if found && r.Kind != "" && cmd != "TYPE" {
		s.line("-" + errWrongType.Error())
		return
	}
	value := r.Value
	n := int64(len(value))
	switch cmd {
	case "TYPE":
		if found && r.Kind != "" {
			s.line("+" + r.Kind)
		} else if found {
			s.line("+string")
		} else {
			s.line("+none")
		}
	case "STRLEN":
		s.integer(n)
	default:
		// Redis rejects reversed negative ranges before clamping both
		// ends to byte zero. Stop is inclusive even below the first byte.
		if lo < 0 && hi < 0 && lo > hi {
			s.bulk("")
			return
		}
		if lo < 0 {
			lo = max(int64(0), n+lo)
		}
		if hi < 0 {
			hi = max(int64(0), hi+n)
		}
		hi = min(hi, n-1)
		if lo > hi {
			s.bulk("")
		} else {
			s.bulk(string(value[lo : hi+1]))
		}
	}
}

func (s *respSession) writeRange(cmd string, a []string) {
	offset := 0
	if cmd == "SETRANGE" {
		if len(a) != 4 {
			s.line(syntax)
			return
		}
		var err error
		offset, err = strconv.Atoi(a[2])
		if err != nil || offset < 0 || offset > maxValueBytes {
			s.line("-ERR offset is out of range")
			return
		}
	} else if len(a) != 3 {
		s.line(syntax)
		return
	}
	if !s.refresh(a[1]) {
		return
	}
	part := a[len(a)-1]
	var size int
	_, _, ok := s.change(a[1], func(cur record, exists bool) (record, bool, error) {
		if !exists {
			cur = record{}
		}
		if cur.Kind != "" {
			return record{}, false, errWrongType
		}
		size = len(cur.Value)
		if cmd == "APPEND" {
			offset = size
		} else if len(part) == 0 {
			return record{}, false, nil
		}
		if len(part) > maxValueBytes-offset {
			return record{}, false, errSpan
		}
		if end := offset + len(part); end > size {
			cur.Value = append(cur.Value, make([]byte, end-size)...)
			size = end
		}
		copy(cur.Value[offset:], part)
		return cur, true, nil
	})
	if ok {
		s.integer(int64(size))
	}
}
