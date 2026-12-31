// Package elements says which element of a list is which. core asks it for what a
// change leaves out, and provider for what a change takes out of a block.
package elements

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// An element of a new list takes values from one of the old list only if it is
// surely the same one (ADR 0023). Its place in the list doesn't say that: with a
// new element at the front, every other one would get the values of its neighbour.

// Identities are the attributes that tell the elements of a list apart. No schema
// that ubx gets says which one does.
var Identities = []string{"name", "id"}

// Same has, for each element of now, the index of the one of was that it
// surely is, or -1. In this order:
//
//   - by name, or by id, if every element of both lists has one that no other
//     element of its list has. Then one with another name is another element.
//   - if all that is written in it is the same as in exactly one of was. What is
//     null in it isn't written. Some of was that are equal in everything count as
//     one, because it makes no difference which of them it is.
//   - in order, if several of now are the same, as many of was have all that is
//     written in them, and nothing else of now fits those. The provider gave
//     each a value of its own then, and nobody wrote which one has which.
//   - if one is left in each list after that.
func Same(now, was []any) []int {
	out := make([]int, len(now))
	for i := range out {
		out[i] = -1
	}
	if len(now) == 0 || len(was) == 0 {
		return out
	}
	for _, attr := range Identities {
		a, b := byIdentity(now, attr), byIdentity(was, attr)
		if a == nil || b == nil {
			continue
		}
		for id, i := range a {
			if j, ok := b[id]; ok {
				out[i] = j
			}
		}
		return out
	}

	// alike is the first of was that each one is equal to.
	alike := make([]int, len(was))
	size := map[int]int{}
	for j := range was {
		alike[j] = j
		for k := range j {
			if alike[k] == k && reflect.DeepEqual(was[k], was[j]) {
				alike[j] = k
				break
			}
		}
		size[alike[j]]++
	}
	found := make([]int, len(now))
	wanted := map[int]int{}
	for i, el := range now {
		found[i] = -1
		for j := range was {
			if alike[j] != j || !writtenIn(el, was[j]) {
				continue
			}
			if found[i] >= 0 {
				found[i] = -1
				break
			}
			found[i] = j
		}
		if found[i] >= 0 {
			wanted[found[i]]++
		}
	}
	taken := make([]bool, len(was))
	for i, first := range found {
		if first < 0 || wanted[first] > size[first] {
			continue
		}
		for j := range was {
			if alike[j] == first && !taken[j] {
				out[i], taken[j] = j, true
				break
			}
		}
	}

	pairInOrder(now, was, out, taken)

	left, over := -1, -1
	for i := range out {
		if out[i] < 0 {
			if left >= 0 {
				return out
			}
			left = i
		}
	}
	for j := range taken {
		if !taken[j] {
			if over >= 0 {
				return out
			}
			over = j
		}
	}
	if left >= 0 && over >= 0 {
		out[left] = over
	}
	return out
}

// pairInOrder completes out for the elements of now that are the same, see
// Same. taken is what of was is another one's already.
func pairInOrder(now, was []any, out []int, taken []bool) {
	fits := make([][]int, len(now))
	wanted := make([]int, len(was)) // by how many of now
	for i, el := range now {
		for j := range was {
			if writtenIn(el, was[j]) {
				fits[i] = append(fits[i], j)
				wanted[j]++
			}
		}
	}
	for i := range now {
		if out[i] >= 0 || len(fits[i]) < 2 {
			continue
		}
		var same []int
		for k := range now {
			if reflect.DeepEqual(now[k], now[i]) {
				same = append(same, k)
			}
		}
		if len(same) != len(fits[i]) || slices.ContainsFunc(fits[i], func(j int) bool { return taken[j] || wanted[j] != len(same) }) {
			continue
		}
		for n, k := range same {
			out[k], taken[fits[i][n]] = fits[i][n], true
		}
	}
}

// byIdentity is where each element of list is, by its value of attr, or nil if
// that doesn't tell all of them apart.
func byIdentity(list []any, attr string) map[string]int {
	out := make(map[string]int, len(list))
	for i, el := range list {
		m, _ := el.(map[string]any)
		switch v := m[attr].(type) {
		case nil, map[string]any, []any:
			return nil
		default:
			id := fmt.Sprintf("%T %v", v, v)
			if _, twice := out[id]; twice || v == "" {
				return nil
			}
			out[id] = i
		}
	}
	return out
}

// writtenIn reports whether everything in v that isn't null is in old as well. A
// zero value is the same as none, as it is for a scan.
func writtenIn(v, old any) bool {
	if old == nil && IsZero(v) {
		return true
	}
	switch v := v.(type) {
	case nil:
		return true
	case map[string]any:
		o, ok := old.(map[string]any)
		if !ok {
			return false
		}
		if isMarker(v) || isMarker(o) {
			return reflect.DeepEqual(v, o)
		}
		for k, el := range v {
			if el != nil && !writtenIn(el, o[k]) {
				return false
			}
		}
		return true
	case []any:
		o, ok := old.([]any)
		if !ok || len(o) != len(v) {
			return false
		}
		for i := range v {
			if !writtenIn(v[i], o[i]) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(v, old)
}

// isMarker reports whether m stands for a value, such as {"$secret": ...}, so that
// what is in it is no value of its own.
func isMarker(m map[string]any) bool {
	if len(m) != 1 {
		return false
	}
	for k := range m {
		return strings.HasPrefix(k, "$")
	}
	return false
}

// IsZero reports whether v is null, or a value that providers make of null and the
// other way round: "", 0, false, and an empty list or object.
func IsZero(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case bool:
		return !v
	case json.Number:
		return v == "0"
	case string:
		return v == ""
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}
