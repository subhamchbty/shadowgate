package diff

import (
	"fmt"
	"strconv"
	"strings"
)

// A path names a value inside a JSON document: object keys joined by dots and array indexes in brackets, such as
// user.name or items[2].id. The whole document is $.
//
// Keys that contain '.', '[' or ']' cannot be named, so they cannot be ignored on their own; their parent can be.

type segment struct {
	key   string
	index int // used when key is empty; -1 in a pattern means [*]
}

func (s segment) isIndex() bool { return s.key == "" }

func formatPath(path []segment) string {
	if len(path) == 0 {
		return "$"
	}
	var b strings.Builder
	for i, s := range path {
		switch {
		case s.isIndex():
			fmt.Fprintf(&b, "[%d]", s.index)
		case i > 0:
			b.WriteByte('.')
			b.WriteString(s.key)
		default:
			b.WriteString(s.key)
		}
	}
	return b.String()
}

// Pattern is a parsed ignore rule. It is a path in which * stands for any one key or index ([*] for any index).
// A pattern also matches everything below what it names, so "user" ignores user.name too.
type Pattern struct {
	segs []segment // key "*" is a wildcard for any segment
}

// ParsePattern parses an ignore rule such as "version", "user.*.updated_at" or "items[*].id".
func ParsePattern(s string) (Pattern, error) {
	if s == "" {
		return Pattern{}, fmt.Errorf("empty ignore pattern")
	}
	var segs []segment
	for i, part := range strings.Split(s, ".") {
		key, rest, bracket := strings.Cut(part, "[")
		// Only the first part may start with an index, for a document that is an array: [*].id.
		if key == "" && (i > 0 || !bracket) {
			return Pattern{}, fmt.Errorf("ignore pattern %q: empty key", s)
		}
		if key != "" {
			segs = append(segs, segment{key: key})
		}
		for bracket {
			idx, after, ok := strings.Cut(rest, "]")
			if !ok {
				return Pattern{}, fmt.Errorf("ignore pattern %q: missing ]", s)
			}
			switch n, err := strconv.Atoi(idx); {
			case idx == "*":
				segs = append(segs, segment{index: -1})
			case err != nil || n < 0:
				return Pattern{}, fmt.Errorf("ignore pattern %q: index %q is not a number or *", s, idx)
			default:
				segs = append(segs, segment{index: n})
			}
			if after == "" {
				break
			}
			if !strings.HasPrefix(after, "[") {
				return Pattern{}, fmt.Errorf("ignore pattern %q: unexpected %q after ]", s, after)
			}
			rest = after[1:]
		}
	}
	return Pattern{segs: segs}, nil
}

// matches reports whether p names path or something above it.
func (p Pattern) matches(path []segment) bool {
	if len(p.segs) > len(path) {
		return false
	}
	for i, ps := range p.segs {
		s := path[i]
		switch {
		case ps.key == "*":
		case ps.isIndex() && ps.index == -1:
			if !s.isIndex() {
				return false
			}
		case ps != s:
			return false
		}
	}
	return true
}
