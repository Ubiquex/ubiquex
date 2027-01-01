package cli

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/ubiquex/ubiquex/provider"
)

// foundTypes is how many types a search answers with, the best first.
const foundTypes = 20

type schemaSearchJSON struct {
	Format int    `json:"format"`
	Stack  string `json:"stack"`
	Search string `json:"search"`
	Next   string `json:"next"`
	// Nothing of these was searched.
	NotLoaded []notLoadedJSON `json:"not_loaded,omitempty"`
	// The number is of all that fit, and the list has the best of them.
	ResourceTypesFound int               `json:"resource_types_found"`
	ResourceTypes      []schemaFoundJSON `json:"resource_types"`
}

type schemaFoundJSON struct {
	Type     string `json:"type"`
	Provider string `json:"provider"`
	// Says is what has the words, if the name of the type does not.
	Says string `json:"says,omitempty"`

	score float64
}

func searchSchemas(stack, search string, loaded []stackSchema) (schemaSearchJSON, error) {
	out := schemaSearchJSON{Format: jsonFormatVersion, Stack: stack, Search: search}
	words := searchWords(search)
	if len(words) == 0 {
		return out, fmt.Errorf("search has no word in it: %q", search)
	}
	s := typeSearch{words: words, plain: strings.Join(plainWords(search), ""), seen: map[*provider.Attribute]attrsFound{}}
	out.ResourceTypes, out.ResourceTypesFound = s.best(loaded)
	switch {
	case out.ResourceTypesFound == 0:
		out.Next = "Nothing has any of these words, in its name or in the descriptions near its top. That does not mean that there is no such type: try the provider's own name for it, or fewer words."
	case out.ResourceTypesFound > len(out.ResourceTypes):
		out.Next = "Only the best are here. If the right one is not, search with other words, such as the provider's own name for it."
	default:
		out.Next = "Call schema with one of resource_types as type to see what it takes."
	}
	return out, nil
}

// searchWords are the words of s, in small letters and without a plural s.
func searchWords(s string) []string {
	out := plainWords(s)
	for i, w := range out {
		out[i] = singular(w)
	}
	return out
}

func plainWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func singular(w string) string {
	if len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") {
		return w[:len(w)-1]
	}
	return w
}

// calledAs is what comes before the other names of a type in its description, as
// ubx's own providers write it: "Also called GKE cluster, GKE or K8s cluster."
const calledAs = "Also called "

// otherNames are the names after calledAs in says, each as searchWords has it.
func otherNames(says string) [][]string {
	_, names, ok := strings.Cut(says, calledAs)
	if !ok {
		return nil
	}
	names, _, _ = strings.Cut(strings.TrimSuffix(names, "."), ". ")
	if i := strings.LastIndex(names, " or "); i >= 0 {
		names = names[:i] + ", " + names[i+len(" or "):]
	}
	var out [][]string
	for _, n := range strings.Split(names, ", ") {
		if words := searchWords(n); len(words) > 0 {
			out = append(out, words)
		}
	}
	return out
}

type typeSearch struct {
	words []string
	plain string                             // the search in small letters, with nothing between its words
	seen  map[*provider.Attribute]attrsFound // the same attributes are in many types
}

// textFound is how well a text has each word, and says is the text.
type textFound struct {
	each   []float64
	phrase bool // all the words, one after the other
	begins bool // and the text begins with them, after an article
	says   string
}

func (s *typeSearch) text(text string) textFound {
	out := textFound{each: make([]float64, len(s.words)), says: text}
	low := strings.ToLower(text)
	any := false
	for i, w := range s.words {
		if wordAt(low, w) >= 0 {
			out.each[i], any = 1, true
		}
	}
	if any && len(s.words) > 1 {
		all := searchWords(text)
		for i := 0; i+len(s.words) <= len(all) && !out.phrase; i++ {
			out.phrase = slices.Equal(all[i:i+len(s.words)], s.words)
			out.begins = out.phrase && (i == 0 || i == 1 && slices.Contains([]string{"a", "an", "the"}, all[0]))
		}
	}
	return out
}

// wordAt is where a word in s begins with w, -1 if none does.
func wordAt(s, w string) int {
	for from := 0; ; {
		i := strings.Index(s[from:], w)
		if i < 0 {
			return -1
		}
		if i += from; i == 0 || !isWordByte(s[i-1]) {
			return i
		}
		from = i + 1
	}
}

func isWordByte(b byte) bool { return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b >= 0x80 }

// attrsFound is what the attributes of one object have of the words.
type attrsFound struct {
	each    []float64
	phrases int
	says    string // the first text with all of them, or else with one
	full    bool
}

func (s *typeSearch) attrs(attrs []provider.Attribute, deeper int) attrsFound {
	out := attrsFound{each: make([]float64, len(s.words))}
	if len(attrs) == 0 {
		return out
	}
	if deeper == 0 {
		if found, ok := s.seen[&attrs[0]]; ok {
			return found
		}
	}
	for _, a := range attrs {
		for _, t := range []struct {
			text   string
			weight float64
		}{{strings.ReplaceAll(a.Name, "_", " "), 1.5}, {a.Description, 1}} {
			f := s.text(t.text)
			full := !slices.Contains(f.each, 0)
			if f.phrase {
				out.phrases++
			}
			if full && !out.full || out.says == "" && slices.Max(f.each) > 0 {
				out.says, out.full = a.Name+": "+firstSentence(a.Description), full
			}
			for i, v := range f.each {
				out.each[i] = max(out.each[i], v*t.weight)
			}
		}
	}
	if deeper == 0 {
		s.seen[&attrs[0]] = out
		return out
	}
	for _, a := range attrs {
		in := s.attrs(a.NestedAttributes, deeper-1)
		out.phrases += in.phrases
		if in.full && !out.full || out.says == "" && in.says != "" {
			out.says, out.full = a.Name+"."+in.says, in.full
		}
		for i, v := range in.each {
			out.each[i] = max(out.each[i], v*0.7)
		}
	}
	return out
}

// isNamed reports whether the search is a name of the type and nothing else: the
// one that its provider gives it, or one that people use. The provider can stand
// before either. nearly is a search that is one of those when the words of the
// type's own name are left out of both: "vpc" for the network that is also called
// VPC network, and "postgres database" for the database that is also called Postgres.
func (s *typeSearch) isNamed(name, says string) (whole, nearly bool) {
	parts := strings.Split(name, "_")
	words := s.words
	if len(words) > 1 && words[0] == parts[0] {
		words = words[1:]
	}
	own := searchWords(strings.Join(parts[1:], " "))
	// singular makes "cosmo" of the "cosmos db" that the name has as cosmosdb.
	if sameWords(own, words) || s.plain == strings.Join(parts[1:], "") {
		return true, false
	}
	others := otherNames(says)
	if slices.ContainsFunc(others, func(n []string) bool { return sameWords(n, words) }) {
		return true, false
	}
	rest := func(words []string) string {
		return strings.Join(slices.DeleteFunc(slices.Clone(words), func(w string) bool { return slices.Contains(own, w) }), " ")
	}
	left := rest(words)
	return false, left != "" && slices.ContainsFunc(others, func(n []string) bool { return rest(n) == left })
}

// sameWords reports whether a and b are the same, wherever the spaces are: somebody
// writes "load balancer", and the name has loadbalancer.
func sameWords(a, b []string) bool { return strings.Join(a, "") == strings.Join(b, "") }

// name is how well the name of a type has each word, and how much of the name
// they are.
func (s *typeSearch) name(name string) (each []float64, phrase bool, part float64) {
	parts := strings.Split(name, "_")
	for i, p := range parts {
		parts[i] = singular(p)
	}
	each = make([]float64, len(s.words))
	squashed := strings.Join(parts, "")
	hit := make([]bool, len(parts))
	for i, w := range s.words {
		for j, p := range parts {
			switch {
			case p == w:
				each[i], hit[j] = 8, true
			case strings.HasPrefix(p, w) && len(w) > 2:
				each[i], hit[j] = max(each[i], 5), true
			}
		}
		if each[i] == 0 && len(w) > 3 && strings.Contains(squashed, w) {
			each[i] = 4
		}
	}
	// Somebody writes "load balancer", and the name has loadbalancer.
	if all := strings.Join(s.words, ""); len(all) > 3 && strings.Contains(squashed, all) {
		phrase = true
		for i := range each {
			each[i] = max(each[i], 6)
		}
	}
	n := 0
	for _, h := range hit {
		if h {
			n++
		}
	}
	return each, phrase, float64(n) / float64(len(parts))
}

func (s *typeSearch) best(loaded []stackSchema) ([]schemaFoundJSON, int) {
	type candidate struct {
		found  schemaFoundJSON
		each   []float64
		factor float64
	}
	var all []candidate
	total := 0
	has := make([]int, len(s.words)) // how many types have each word
	for _, l := range loaded {
		for name, schema := range l.Schemas.Resources {
			total++
			c := candidate{found: schemaFoundJSON{Type: name, Provider: l.Source}, factor: 1}
			inName, phrase, part := s.name(name)
			c.each, c.factor = slices.Clone(inName), 1+part
			if phrase && len(s.words) > 1 {
				c.factor += 3
			}
			whole := s.text(schema.Block.Description)
			in := s.attrs(schema.Block.Attributes, 1)
			for i := range c.each {
				c.each[i] = max(c.each[i], 4*whole.each[i], in.each[i])
			}
			// What a type is called in words says more than the same words here and
			// there in its name, and what it says of itself more than what its
			// attributes say.
			if whole.phrase {
				for i := range c.each {
					c.each[i] = max(c.each[i], 6)
				}
				if c.factor += 2; whole.begins {
					c.factor++
				}
			}
			if in.phrases > 0 {
				for i := range c.each {
					c.each[i] = max(c.each[i], 5)
				}
				c.factor += 0.6 * float64(min(in.phrases, 3))
			}
			// The last word of a name is what the type is: a disk, and not the
			// snapshot that is also called disk snapshot.
			if len(s.words) == 1 && strings.HasSuffix(singular(name), "_"+s.words[0]) {
				c.factor++
			}
			switch is, nearly := s.isNamed(name, schema.Block.Description); {
			case is:
				for i := range c.each {
					c.each[i] = 8
				}
				c.factor = 10
			case nearly:
				for i := range c.each {
					c.each[i] = 8
				}
				if c.factor = max(c.factor, 2); len(s.words) > 1 {
					c.factor = max(c.factor, 5)
				}
			}
			if strings.Contains(name, "alpha") || strings.Contains(name, "beta") {
				c.factor *= 0.9
			}
			if slices.Max(c.each) == 0 {
				continue
			}
			if slices.Contains(inName, 0) || slices.Max(inName) < 4 {
				if c.found.Says = in.says; slices.Max(whole.each) > 0 {
					c.found.Says = firstSentence(schema.Block.Description)
				}
			}
			for i, v := range c.each {
				if v > 0 {
					has[i]++
				}
			}
			all = append(all, c)
		}
	}
	out := make([]schemaFoundJSON, len(all))
	for i, c := range all {
		words := 0
		for j, v := range c.each {
			if v > 0 {
				words++
			}
			c.found.score += v * math.Log(1+float64(total)/float64(max(has[j], 1)))
		}
		c.found.score *= c.factor * math.Pow(float64(words)/float64(len(s.words)), 2)
		out[i] = c.found
	}
	slices.SortFunc(out, func(a, b schemaFoundJSON) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(len(a.Type), len(b.Type)), cmp.Compare(a.Type, b.Type), cmp.Compare(a.Provider, b.Provider))
	})
	return out[:min(foundTypes, len(out))], len(out)
}
