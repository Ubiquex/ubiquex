package core

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestSameElements(t *testing.T) {
	for name, tc := range map[string]struct {
		now, was string
		want     []int
	}{
		"by name":                            {`[{"name":"n"},{"name":"b","x":9},{"name":"a"}]`, `[{"name":"a","x":1},{"name":"b","x":2}]`, []int{-1, 1, 0}},
		"another name is another":            {`[{"name":"a"},{"name":"c"}]`, `[{"name":"a"},{"name":"b"}]`, []int{0, -1}},
		"by id if there is no name":          {`[{"id":2,"x":5},{"id":1}]`, `[{"id":1},{"id":2,"x":4}]`, []int{1, 0}},
		"name before id":                     {`[{"id":1,"name":"b"}]`, `[{"id":1,"name":"a"},{"id":2,"name":"b"}]`, []int{1}},
		"a name twice tells nothing":         {`[{"name":"a","p":1},{"name":"a","p":2}]`, `[{"name":"a","p":2,"m":"two"},{"name":"a","p":1,"m":"one"}]`, []int{1, 0}},
		"one without a name":                 {`[{"p":1},{"name":"a","p":3}]`, `[{"name":"b","p":1},{"name":"c","p":2}]`, []int{0, 1}},
		"by what is written":                 {`[{"p":3},{"p":2},{"p":1}]`, `[{"p":1,"m":1},{"p":2,"m":2}]`, []int{-1, 1, 0}},
		"null is not written":                {`[{"p":1,"q":null},{"p":5}]`, `[{"p":1,"q":7},{"p":2},{"p":3}]`, []int{0, -1}},
		"false is the same as nothing":       {`[{"p":1,"on":false},{"p":5}]`, `[{"p":1,"on":null},{"p":2},{"p":3}]`, []int{0, -1}},
		"in more than one of the old":        {`[{"p":1},{"p":5}]`, `[{"p":1,"m":1},{"p":1,"m":2}]`, []int{-1, -1}},
		"two the same of two the same":       {`[{"p":1},{"p":1}]`, `[{"p":1,"m":1},{"p":1,"m":1}]`, []int{0, 1}},
		"three the same of two the same":     {`[{"p":1},{"p":1},{"p":1}]`, `[{"p":1,"m":1},{"p":1,"m":1}]`, []int{-1, -1, -1}},
		"two the same, each with its own":    {`[{"p":1},{"p":1},{"p":5}]`, `[{"p":5},{"p":1,"m":1},{"p":1,"m":2}]`, []int{1, 2, 0}},
		"three the same, two have their own": {`[{"p":1},{"p":1},{"p":1}]`, `[{"p":1,"m":1},{"p":1,"m":2}]`, []int{-1, -1, -1}},
		"one the same, two have their own":   {`[{"p":1},{"p":5},{"p":6}]`, `[{"p":1,"m":1},{"p":1,"m":2}]`, []int{-1, -1, -1}},
		"another one fits those of two":      {`[{"p":1},{"p":1},{"p":1,"m":2}]`, `[{"p":1,"m":1},{"p":1,"m":2}]`, []int{-1, -1, 1}},
		"two pairs, each with its own":       {`[{"p":2},{"p":1},{"p":2},{"p":1}]`, `[{"p":1,"m":1},{"p":2,"m":2},{"p":1,"m":3},{"p":2,"m":4}]`, []int{1, 0, 3, 2}},
		"one is left on each side":           {`[{"p":1},{"p":9}]`, `[{"p":8},{"p":1}]`, []int{1, 0}},
		"two are left on one side":           {`[{"p":1},{"p":9},{"p":7}]`, `[{"p":8},{"p":1}]`, []int{1, -1, -1}},
		"strings":                            {`["b","a","c"]`, `["a","b"]`, []int{1, 0, -1}},
		"in an object":                       {`[{"o":{"a":1}},{"o":{"a":2}}]`, `[{"o":{"a":2,"b":2}},{"o":{"a":1,"b":1}}]`, []int{1, 0}},
		"a secret is the same by its name":   {`[{"s":{"$secret":{"name":"x"}}},{"s":{"$secret":{"name":"y"}}},{}]`, `[{"s":{"$secret":{"name":"y"}}},{"s":{"$secret":{"name":"x"}}}]`, []int{1, 0, -1}},
		"nothing before":                     {`[{"p":1}]`, `[]`, []int{-1}},
	} {
		var now, was []any
		for _, side := range []struct {
			raw string
			to  *[]any
		}{{tc.now, &now}, {tc.was, &was}} {
			v, err := decodePlain(json.RawMessage(side.raw))
			if err != nil {
				t.Fatal(err)
			}
			*side.to = v.([]any)
		}
		if got := sameElements(now, was); fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
