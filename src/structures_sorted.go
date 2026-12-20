package src

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
)

type scored struct {
	member string
	value  float64
}

func parseScore(text string) (float64, error) {
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || strings.ContainsAny(text, "_xX") {
		return 0, commandError("-ERR value is not a valid float")
	}
	return f, nil
}

func formatScore(f float64) string {
	if math.IsInf(f, 1) {
		return "inf"
	}
	if math.IsInf(f, -1) {
		return "-inf"
	}
	if f == 0 {
		return "0"
	}
	// Use the shortest round-tripping decimal and compact exponents.
	abs := math.Abs(f)
	if abs >= 1e-6 && abs < 1e16 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	return strings.Replace(sci, "e-0", "e-", 1)
}

// Redis breaks equal scores by binary member order. Reverse both comparisons
// together so ZREVRANK and ZRANGE REV agree on ties.
func (c *collection) ordered(reverse bool) []scored {
	entries := make([]scored, 0, len(c.keys))
	for _, key := range c.keys {
		v, _ := parseScore(c.fields[key]) // validated on decode or insertion
		entries = append(entries, scored{key, v})
	}
	slices.SortFunc(entries, func(a, b scored) int {
		if d := cmp.Compare(a.value, b.value); d != 0 {
			return d
		}
		return cmp.Compare(a.member, b.member)
	})
	if reverse {
		slices.Reverse(entries)
	}
	return entries
}

func (c *collection) zadd(cmd string, args []string) (any, bool, error) {
	var nx, xx, gt, lt, ch bool
	increment := cmd == "ZINCRBY"
	if increment && len(args) != 2 {
		return nil, false, badArguments
	}
	if !increment {
	options:
		for len(args) > 0 {
			switch strings.ToUpper(args[0]) {
			case "NX":
				nx = true
			case "XX":
				xx = true
			case "GT":
				gt = true
			case "LT":
				lt = true
			case "CH":
				ch = true
			case "INCR":
				increment = true
			default:
				break options
			}
			args = args[1:]
		}
	}
	if len(args) == 0 || len(args)%2 != 0 {
		return nil, false, badArguments
	}
	if nx && xx {
		return nil, false, commandError("-ERR XX and NX options at the same time are not compatible")
	}
	if gt && lt || nx && (gt || lt) {
		return nil, false, commandError("-ERR GT, LT, and/or NX options at the same time are not compatible")
	}
	if increment && len(args) != 2 {
		return nil, false, commandError("-ERR INCR option supports a single increment-element pair")
	}
	added, changed := 0, 0
	for i := 0; i < len(args); i += 2 {
		v, err := parseScore(args[i])
		if err != nil {
			return nil, false, err
		}
		k := args[i+1]
		prev, found := c.fields[k]
		if (nx && found) || (xx && !found) {
			continue
		}
		if found {
			old, _ := parseScore(prev)
			if increment {
				v += old
			}
			if math.IsNaN(v) {
				return nil, false, commandError("-ERR resulting score is not a number (NaN)")
			}
			if gt && v <= old || lt && v >= old {
				continue
			}
			if v == old && !increment {
				continue
			}
		}
		formatted := formatScore(v)
		if c.put(k, formatted) {
			added++
		}
		changed++
		if increment {
			return score(formatted), true, nil
		}
	}
	if increment {
		return nil, false, nil
	}
	if ch {
		return changed, changed > 0, nil
	}
	return added, changed > 0, nil
}

func scoreRange(entries []scored, minText, maxText string) ([]scored, error) {
	minText, lowerOpen := strings.CutPrefix(minText, "(")
	maxText, upperOpen := strings.CutPrefix(maxText, "(")
	low, e1 := parseScore(minText)
	high, e2 := parseScore(maxText)
	if e1 != nil || e2 != nil {
		return nil, commandError("-ERR min or max is not a float")
	}
	return slices.DeleteFunc(entries, func(e scored) bool {
		return e.value < low || e.value > high || (lowerOpen && e.value == low) || (upperOpen && e.value == high)
	}), nil
}

func (c *collection) zrange(cmd string, args []string) (any, bool, error) {
	if len(args) < 2 {
		return nil, false, badArguments
	}
	reverse := cmd == "ZREVRANGE" || cmd == "ZREVRANGEBYSCORE"
	byScore := cmd == "ZRANGEBYSCORE" || cmd == "ZREVRANGEBYSCORE"
	var scores, limit bool
	var offset, count int64
	for i := 2; i < len(args); i++ {
		switch strings.ToUpper(args[i]) {
		case "WITHSCORES":
			scores = true
		case "REV":
			if cmd != "ZRANGE" || reverse {
				return nil, false, badArguments
			}
			reverse = true
		case "BYSCORE":
			if cmd != "ZRANGE" || byScore {
				return nil, false, badArguments
			}
			byScore = true
		case "LIMIT":
			if i+2 >= len(args) || limit {
				return nil, false, badArguments
			}
			var ok1, ok2 bool
			offset, ok1 = strictInt(args[i+1])
			count, ok2 = strictInt(args[i+2])
			if !ok1 || !ok2 {
				return nil, false, badInteger
			}
			limit = true
			i += 2
		default:
			return nil, false, badArguments
		}
	}
	if limit && !byScore {
		return nil, false, badArguments
	}
	entries := c.ordered(reverse)
	if byScore {
		lo, hi := args[0], args[1]
		if reverse {
			lo, hi = hi, lo
		}
		var err error
		entries, err = scoreRange(entries, lo, hi)
		if err != nil {
			return nil, false, err
		}
		if limit {
			if offset < 0 || offset >= int64(len(entries)) {
				entries = nil
			} else {
				entries = entries[offset:]
			}
			if count >= 0 && count < int64(len(entries)) {
				entries = entries[:count]
			}
		}
	} else {
		lo, hi, err := span(len(entries), args[:2])
		if err != nil {
			return nil, false, err
		}
		entries = entries[lo:hi]
	}
	if scores {
		return scoredMembers(entries), false, nil
	}
	members := make([]string, len(entries))
	for i, item := range entries {
		members[i] = item.member
	}
	return members, false, nil
}

func (c *collection) sorted(cmd string, args []string) (any, bool, error) {
	switch cmd {
	case "ZADD", "ZINCRBY":
		return c.zadd(cmd, args)
	case "ZREM":
		if len(args) == 0 {
			return nil, false, badArguments
		}
		n := c.remove(args)
		return n, n > 0, nil
	case "ZCARD":
		if len(args) != 0 {
			return nil, false, badArguments
		}
		return len(c.keys), false, nil
	case "ZCOUNT":
		if len(args) != 2 {
			return nil, false, badArguments
		}
		entries, err := scoreRange(c.ordered(false), args[0], args[1])
		return len(entries), false, err
	case "ZSCORE", "ZMSCORE":
		if len(args) == 0 || cmd == "ZSCORE" && len(args) != 1 {
			return nil, false, badArguments
		}
		values := make([]any, len(args))
		for i, k := range args {
			if v, found := c.fields[k]; found {
				values[i] = score(v)
			}
		}
		if cmd == "ZSCORE" {
			return values[0], false, nil
		}
		return values, false, nil
	case "ZRANK", "ZREVRANK":
		withScore := len(args) == 2 && strings.EqualFold(args[1], "WITHSCORE")
		if len(args) != 1 && !withScore {
			return nil, false, badArguments
		}
		for i, e := range c.ordered(cmd == "ZREVRANK") {
			if e.member != args[0] {
				continue
			}
			if withScore {
				return []any{i, score(c.fields[e.member])}, false, nil
			}
			return i, false, nil
		}
		if withScore {
			return nullArray{}, false, nil
		}
		return nil, false, nil
	case "ZPOPMIN", "ZPOPMAX":
		if len(args) > 1 {
			return nil, false, badArguments
		}
		count := int64(1)
		if len(args) == 1 {
			var ok bool
			count, ok = strictInt(args[0])
			if !ok || count < 0 {
				return nil, false, commandError("-ERR value is out of range, must be positive")
			}
		}
		popped := c.ordered(cmd == "ZPOPMAX")[:min(count, int64(len(c.keys)))]
		members := make([]string, len(popped))
		for i, item := range popped {
			members[i] = item.member
		}
		n := c.remove(members)
		if len(args) == 0 && n == 1 {
			return []any{popped[0].member, score(formatScore(popped[0].value))}, true, nil
		}
		return scoredMembers(popped), n > 0, nil
	}
	return c.zrange(cmd, args)
}
