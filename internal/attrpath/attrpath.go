// Package attrpath is how a proposal, an apply record and a reference name an
// attribute of a resource: by the keys that lead to it, joined with dots.
//
//	tags.Environment
//	login.0.password
//	tags["app.kubernetes.io/name"]
//
// A key that has a dot or a "[" in it, or is empty, is written as a quoted
// index, so a path has one reading whatever the keys are. A list element's
// index is a segment like any other.
//
// Before UBI-357 such a key was joined with a dot too. OldReadings is for
// what was written then.
package attrpath

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrMalformed is what Split returns for a path that nothing here wrote.
var ErrMalformed = errors.New("not an attribute path")

// howTo is what a person who wrote a malformed path needs to know.
const howTo = `keys are joined with dots, and a key that has a dot or a "[" in it goes in brackets and quotes: tags["app.kubernetes.io/name"]`

// Join is the path of key in what is at path. path is empty at the top.
func Join(path, key string) string {
	if key == "" || strings.ContainsAny(key, ".[") {
		return path + "[" + quote(key) + "]"
	}
	if path == "" {
		return key
	}
	return path + "." + key
}

// Of is the path of keys, each one in what is at the one before it.
func Of(keys ...string) string {
	path := ""
	for _, k := range keys {
		path = Join(path, k)
	}
	return path
}

// Concat is the path of what is at sub in what is at path.
func Concat(path, sub string) string {
	if path == "" || sub == "" || sub[0] == '[' {
		return path + sub
	}
	return path + "." + sub
}

// quote is key as a JSON string, with nothing escaped that need not be.
func quote(key string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(key); i++ {
		switch c := key[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// Split is the keys that path is made of.
func Split(path string) ([]string, error) {
	bad := func() ([]string, error) { return nil, fmt.Errorf("%q is %w: %s", path, ErrMalformed, howTo) }
	var keys []string
	for rest := path; ; {
		if strings.HasPrefix(rest, "[") {
			end := quotedEnd(rest)
			if end < 0 {
				return bad()
			}
			var key string
			if err := json.Unmarshal([]byte(rest[1:end]), &key); err != nil {
				return bad()
			}
			keys, rest = append(keys, key), rest[end+1:]
		} else {
			end := strings.IndexAny(rest, ".[")
			if end < 0 {
				end = len(rest)
			}
			if end == 0 {
				return bad()
			}
			keys, rest = append(keys, rest[:end]), rest[end:]
		}
		switch {
		case rest == "":
			return keys, nil
		case rest[0] == '.':
			if rest = rest[1:]; strings.HasPrefix(rest, "[") {
				return bad()
			}
		case rest[0] != '[':
			return bad()
		}
	}
}

// quotedEnd is where the "]" is of the quoted index that s starts with.
func quotedEnd(s string) int {
	if !strings.HasPrefix(s, `["`) {
		return -1
	}
	for i := 2; i < len(s)-1; i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			if s[i+1] == ']' {
				return i + 1
			}
			return -1
		}
	}
	return -1
}

// Canonical is path as Join writes it. A person may quote a key that need not
// be quoted.
func Canonical(path string) (string, error) {
	keys, err := Split(path)
	if err != nil {
		return "", err
	}
	return Of(keys...), nil
}

// Quoted reports whether path, as Join writes it, has a quoted key.
func Quoted(path string) bool { return strings.Contains(path, "[") }

// Within reports whether path is at or in what is at other. Both are as Join
// writes them.
func Within(path, other string) bool {
	rest, ok := strings.CutPrefix(path, other)
	return ok && (rest == "" || other == "" || rest[0] == '.' || rest[0] == '[')
}

// Rel is path as seen from what is at other, which it is Within.
func Rel(path, other string) string {
	return strings.TrimPrefix(path[len(other):], ".")
}

// Old is keys as every path was written before UBI-357.
func Old(keys []string) string { return strings.Join(keys, ".") }

// OldReadings is every way to read a path that Old wrote. The first is the
// one that ubx read it by, with a key for each part between two dots. The
// name of an attribute has no dot in it, so the first key is the same in all
// of them.
func OldReadings(path string) [][]string {
	first, rest, more := strings.Cut(path, ".")
	if !more {
		return [][]string{{first}}
	}
	var out [][]string
	var read func(keys []string, rest string)
	read = func(keys []string, rest string) {
		keys = keys[:len(keys):len(keys)]
		for i, c := range rest {
			if c == '.' {
				read(append(keys, rest[:i]), rest[i+1:])
			}
		}
		out = append(out, append(keys, rest))
	}
	read([]string{first}, rest)
	return out
}
