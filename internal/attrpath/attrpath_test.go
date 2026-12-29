package attrpath

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestJoin_HasOneReading(t *testing.T) {
	keys := []string{"a", "x", "y", "x.y", "", ".", "[", "]", `"`, `\`, `["x"]`, `x["y"]`, `x\"].y`, "0", "a b", "aws:name", "app.kubernetes.io/name", "a\nb.", "é.ü", " .", "$ref"}
	seen := map[string][]string{}
	check := func(path ...string) {
		p := Of(path...)
		if got, err := Split(p); err != nil || !reflect.DeepEqual(got, path) {
			t.Fatalf("%q is written %s and read back as %q, %v", path, p, got, err)
		}
		if other, ok := seen[p]; ok {
			t.Fatalf("%q and %q are both written %s", path, other, p)
		}
		seen[p] = slices.Clone(path)
		if c, err := Canonical(p); err != nil || c != p {
			t.Errorf("Canonical(%s) = %s, %v", p, c, err)
		}
	}
	for _, a := range keys {
		check(a)
		for _, b := range keys {
			check(a, b)
			for _, c := range keys {
				check(a, b, c)
				p, in := Of(a, b, c), Of(a, b)
				if !Within(p, in) || !Within(p, p) || Within(in, p) || Of(append([]string{a, b}, must(Split(Rel(p, in)))...)...) != p || Concat(in, Of(c)) != p {
					t.Fatalf("%s in %s", p, in)
				}
			}
		}
	}
}

func must(keys []string, err error) []string {
	if err != nil {
		panic(err)
	}
	return keys
}

// A path without such a key has nothing but its dots.
func TestJoin_KeepsOrdinaryPaths(t *testing.T) {
	for _, keys := range [][]string{{"tags", "Environment"}, {"login", "0", "token"}, {"tags", "aws:name", "a/b c]"}} {
		if Of(keys...) != strings.Join(keys, ".") || Quoted(Of(keys...)) {
			t.Errorf("%q is written %s", keys, Of(keys...))
		}
	}
}

func TestWithin_IsNotAPrefix(t *testing.T) {
	for _, c := range [][2]string{{"tags.ab", "tags.a"}, {`tags["x.y"]`, "tags.x"}, {"tags.x", `tags["x.y"]`}, {`tags["x.y.z"]`, `tags["x.y"]`}} {
		if Within(c[0], c[1]) {
			t.Errorf("%s is in %s", c[0], c[1])
		}
	}
}

func TestSplit_RefusesWhatHasNoReading(t *testing.T) {
	for _, p := range []string{"", ".", "a.", ".a", "a..b", "a[", "a[0]", `a["b"`, `a["b]`, `a["b"]c`, `a.["b"]`, `a["b"].`, `a["b" ]`, `a["\q"]`, "a[\"\n\"]"} {
		if keys, err := Split(p); !errors.Is(err, ErrMalformed) {
			t.Errorf("Split(%q) = %q, %v", p, keys, err)
		}
	}
	if c, err := Canonical(`["tags"]["a"]["b.c"]`); err != nil || c != `tags.a["b.c"]` {
		t.Errorf("Canonical = %s, %v", c, err)
	}
}

func TestUnquoted(t *testing.T) {
	for path, want := range map[string][][]string{
		"a":       {{"a"}},
		"a.b":     {{"a", "b"}},
		"a.b.c":   {{"a", "b", "c"}, {"a", "b.c"}},
		"a.b.c.d": {{"a", "b", "c", "d"}, {"a", "b", "c.d"}, {"a", "b.c", "d"}, {"a", "b.c.d"}},
		"a..b":    {{"a", "", "b"}, {"a", ".b"}},
	} {
		if got := Unquoted(path); !reflect.DeepEqual(got, want) {
			t.Errorf("Unquoted(%s) = %q, want %q", path, got, want)
		}
	}
}
