package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// How long an answer of a tool can be, for all of them.

// maxAnswer is how many bytes an answer has at most, as JSON. The library sends
// each answer twice, as structuredContent and as text, and a client gives the
// agent one of them. Codex cuts the middle out of what is longer than 40,000
// bytes, and Claude Code puts what has more than 50,000 characters into a file.
// The rest up to the first of these is for what a client writes around it.
const maxAnswer = 39_000

// omittedKey stands in an answer where something is left out of it. plan refuses
// it (checkNothingOmitted), so nobody can take it for a value.
const omittedKey = "$omitted"

// omittedJSON is what is left out at a place, and how to get it.
type omittedJSON struct {
	Entries int    `json:"entries,omitempty"` // of the object or the list there
	Bytes   int    `json:"bytes"`
	Path    string `json:"path,omitempty"`
	After   string `json:"after,omitempty"`
	Begins  string `json:"begins,omitempty"` // of a text
}

// placeInput is what a tool takes that gives the rest of an answer too long.
type placeInput struct {
	Path  string `json:"path,omitempty" jsonschema:"the path of an $omitted"`
	After string `json:"after,omitempty" jsonschema:"its after"`
}

func (p placeInput) place() placeInput { return p }

// shorter is an answer that knows what of it matters least. It is asked if all of
// it doesn't fit. What it returns can still be too long.
type shorter interface{ shorter() any }

// restElsewhere is an answer of which a second call would not give the rest,
// because it does something, or takes long. It says what gives it.
type restElsewhere interface{ rest() string }

// cutsFirst is an answer with members that are cut down before the others are.
type cutsFirst interface{ cutFirst() []string }

// addTool adds a tool whose answers have a limit. handle's answer is a struct.
// Each tool of ubx is added with this.
func addTool[In any](server *mcp.Server, tool *mcp.Tool, handle func(ctx context.Context, req *mcp.CallToolRequest, in In) (any, error)) {
	mcp.AddTool(server, tool, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		out, err := handle(ctx, req, in)
		if err != nil {
			if says := err.Error(); len(says) > maxAnswer {
				err = errors.New(shortText(says, maxAnswer))
			}
			return nil, nil, err
		}
		var at placeInput
		if p, ok := any(in).(interface{ place() placeInput }); ok {
			at = p.place()
		}
		fitted, err := fitAnswer(out, at, maxAnswer)
		if err != nil {
			return nil, nil, err
		}
		return nil, fitted, nil
	})
}

// fitAnswer is out in no more than limit bytes, or what is at a place in it.
func fitAnswer(out any, at placeInput, limit int) (json.RawMessage, error) {
	whole, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	if len(whole) > limit {
		if s, ok := out.(shorter); ok {
			if whole, err = json.Marshal(s.shorter()); err != nil {
				return nil, err
			}
		}
	}
	says := "This answer was too long. " + omittedKey + " stands wherever something is left out, with how much it is. To get it, call again with the same input and with the path and the after that stand there."
	if at.Path != "" {
		v, err := valueAt(whole, at.Path)
		if err != nil {
			return nil, err
		}
		return fitPlace(v, at, limit, says)
	}
	if at.After != "" {
		return nil, errors.New("after goes with path. Both are what " + omittedKey + " says in an answer")
	}
	if len(whole) <= limit {
		return whole, nil
	}

	c := cutter{paths: true}
	if r, ok := out.(restElsewhere); ok {
		c.paths, says = false, "This answer was too long. "+omittedKey+" stands wherever something is left out, with how much it is. "+r.rest()
	}
	o, err := splitJSON(whole)
	if err != nil {
		return nil, err
	}
	note, err := json.Marshal(says)
	if err != nil {
		return nil, err
	}
	room := limit - len(note) - len(`"shortened":,`)
	if f, ok := out.(cutsFirst); ok {
		for _, k := range f.cutFirst() {
			i := slices.Index(o.keys, k)
			if over := o.size() - room; i >= 0 && over > 0 {
				o.vals[i] = c.cut(o.vals[i], k, "", len(o.vals[i])-over)
			}
		}
	}
	// What a cut makes can be longer than it was to be, where names are long.
	for try := room; try > 0; try = try * 3 / 4 {
		if cut := c.cut(o.join(), "", "", try); len(cut) <= room {
			fitted, err := splitJSON(cut)
			if err != nil {
				return nil, err
			}
			first := min(1, len(fitted.keys)) // format comes before it
			fitted.keys = slices.Insert(fitted.keys, first, "shortened")
			fitted.vals = slices.Insert(fitted.vals, first, json.RawMessage(note))
			return fitted.join(), nil
		}
	}
	// Not an error: the tool did what it does, and an apply has happened.
	return json.Marshal(map[string]any{"format": jsonFormatVersion, "shortened": fmt.Sprintf("The tool did what was asked, but its answer has %d bytes, and no part of it fits.", len(whole))})
}

// placeJSON is what is at a place in an answer.
type placeJSON struct {
	Format    int             `json:"format"`
	Shortened string          `json:"shortened,omitempty"`
	Path      string          `json:"path"`
	After     string          `json:"after,omitempty"`
	Value     json.RawMessage `json:"value"`
	Omitted   *omittedJSON    `json:"$omitted,omitempty"` // of a text, what comes after Value
}

func fitPlace(v json.RawMessage, at placeInput, limit int, says string) (json.RawMessage, error) {
	out := placeJSON{Format: jsonFormatVersion, Path: at.Path, After: at.After, Value: v}
	var text string
	if json.Unmarshal(v, &text) == nil && v[0] == '"' {
		return fitText(out, text, limit, says)
	}
	if at.After != "" {
		o, err := splitJSON(v)
		if err != nil {
			return nil, fmt.Errorf("after goes with an object, a list or a text, and there is none at %s", at.Path)
		}
		if out.Value, err = o.after(at); err != nil {
			return nil, err
		}
	}
	whole, err := json.Marshal(out)
	if err != nil || len(whole) <= limit {
		return whole, err
	}
	out.Shortened, out.Value = says, json.RawMessage("null")
	around, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	c := cutter{paths: true}
	for try := limit - len(around); try > 0; try = try * 3 / 4 {
		out.Value = c.cut(v, at.Path, at.After, try)
		if whole, err = json.Marshal(out); err != nil || len(whole) <= limit {
			return whole, err
		}
	}
	return nil, fmt.Errorf("what is at %s could not be made shorter", at.Path)
}

// fitText is a piece of text. after is how many bytes of it come before that.
func fitText(out placeJSON, text string, limit int, says string) (json.RawMessage, error) {
	from := 0
	if out.After != "" {
		var err error
		if from, err = strconv.Atoi(out.After); err != nil || from < 0 || from > len(text) || from < len(text) && !utf8.RuneStart(text[from]) {
			return nil, fmt.Errorf("there is a text of %d bytes at %s, and after has to be the number that %s has there, not %q", len(text), out.Path, omittedKey, out.After)
		}
	}
	for n := min(len(text)-from, limit); ; n = n * 3 / 4 {
		for n > 0 && from+n < len(text) && !utf8.RuneStart(text[from+n]) {
			n--
		}
		var err error
		if out.Value, err = json.Marshal(text[from : from+n]); err != nil {
			return nil, err
		}
		if left := len(text) - from - n; left > 0 {
			out.Shortened, out.Omitted = says, &omittedJSON{Bytes: left, Path: out.Path, After: strconv.Itoa(from + n)}
		}
		if whole, err := json.Marshal(out); err != nil || len(whole) <= limit {
			return whole, err
		}
		if n == 0 {
			return nil, fmt.Errorf("path has %d bytes, which is too long for an answer", len(out.Path))
		}
	}
}

// membersJSON is an object, with its members in their order, or a list, which has
// no keys.
type membersJSON struct {
	list bool
	keys []string
	vals []json.RawMessage
}

// splitJSON takes raw apart, which json.Marshal has written: it is valid, and has
// no space between its parts.
func splitJSON(raw json.RawMessage) (*membersJSON, error) {
	if len(raw) < 2 || raw[0] != '{' && raw[0] != '[' {
		return nil, errors.New("not an object and not a list")
	}
	out := &membersJSON{list: raw[0] == '['}
	for at := 1; at < len(raw)-1; at++ { // over the comma
		if !out.list {
			end := valueEnd(raw, at)
			var k string
			if err := json.Unmarshal(raw[at:end], &k); err != nil {
				return nil, err
			}
			out.keys = append(out.keys, k)
			at = end + 1
		}
		end := valueEnd(raw, at)
		out.vals = append(out.vals, raw[at:end:end])
		at = end
	}
	return out, nil
}

// valueEnd is where the value ends that begins at from in raw.
func valueEnd(raw []byte, from int) int {
	deep := 0
	for i := from; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			for i++; raw[i] != '"'; i++ {
				quote := bytes.IndexAny(raw[i:], "\"\\")
				if i += quote; raw[i] == '"' {
					break
				}
				i++ // what is escaped
			}
			if deep == 0 {
				return i + 1
			}
		case '{', '[':
			deep++
		case '}', ']':
			if deep--; deep == 0 {
				return i + 1
			} else if deep < 0 {
				return i
			}
		case ',', ':':
			if deep == 0 {
				return i
			}
		}
	}
	return len(raw)
}

// name is what the i-th member is called in a path.
func (o *membersJSON) name(i int) string {
	if o.list {
		return strconv.Itoa(i)
	}
	return o.keys[i]
}

func (o *membersJSON) index(name string) int {
	if !o.list {
		return slices.Index(o.keys, name)
	}
	if i, err := strconv.Atoi(name); err == nil && i >= 0 && i < len(o.vals) {
		return i
	}
	return -1
}

// memberSize is how long the i-th one is in the JSON, with its comma.
func (o *membersJSON) memberSize(i int) int {
	n := len(o.vals[i]) + 1
	if !o.list {
		n += len(jsonString(o.keys[i])) + 1
	}
	return n
}

func (o *membersJSON) size() int {
	n := 2
	for i := range o.vals {
		n += o.memberSize(i)
	}
	return n
}

func (o *membersJSON) join() json.RawMessage {
	b := []byte{'{'}
	if o.list {
		b[0] = '['
	}
	for i, v := range o.vals {
		if i > 0 {
			b = append(b, ',')
		}
		if !o.list {
			b = append(append(b, jsonString(o.keys[i])...), ':')
		}
		b = append(b, v...)
	}
	if o.list {
		return append(b, ']')
	}
	return append(b, '}')
}

func (o *membersJSON) after(at placeInput) (json.RawMessage, error) {
	i := o.index(at.After)
	if i < 0 {
		return nil, fmt.Errorf("there is no %q at %s to go on after. %s", at.After, at.Path, o.has())
	}
	rest := *o
	rest.vals = o.vals[i+1:]
	if !o.list {
		rest.keys = o.keys[i+1:]
	}
	return rest.join(), nil
}

// has says what can be named in o.
func (o *membersJSON) has() string {
	if o.list {
		return fmt.Sprintf("The list there has %d elements, counted from 0", len(o.vals))
	}
	return "What is there: " + shortList(o.keys, ", ", "are there too")
}

// jsonString is s as JSON, as json.Marshal writes it.
func jsonString(s string) []byte {
	b, _ := json.Marshal(s) // a string can always be written
	return b
}

func valueAt(v json.RawMessage, path string) (json.RawMessage, error) {
	keys, err := attrpath.Split(path)
	if err != nil {
		return nil, err
	}
	at := ""
	for _, k := range keys {
		o, err := splitJSON(v)
		if err != nil {
			return nil, fmt.Errorf("this answer has no %s: there is nothing in what is at %s", path, at)
		}
		i := o.index(k)
		if i < 0 {
			where := "at the top"
			if at != "" {
				where = "at " + at
			}
			return nil, fmt.Errorf("this answer has no %s: there is no %q %s. %s", path, k, where, o.has())
		}
		v, at = o.vals[i], attrpath.Join(at, k)
	}
	return v, nil
}

// cutter leaves out of JSON what doesn't fit. What is small stays, so what is left
// out is the inside of what is large. An object stays an object and a list a list.
type cutter struct {
	paths bool // say how to get what is left out
}

const (
	// leastShare is how much each member of an object or a list gets, or else
	// there are too many of them, and the last ones are left out.
	leastShare = 400
	// forOmitted is what is kept free for saying that something is left out.
	forOmitted = 120
	// beginsLen is how much of a text that is left out is shown.
	beginsLen = 100
)

// cut is raw, which is at path, in about limit bytes, without what comes up to after.
func (c cutter) cut(raw json.RawMessage, path, after string, limit int) json.RawMessage {
	if after == "" && len(raw) <= limit {
		return raw
	}
	o, err := splitJSON(raw)
	if err != nil {
		m := omittedJSON{Bytes: len(raw)}
		if c.paths {
			m.Path = path
		}
		var text string
		if json.Unmarshal(raw, &text) == nil {
			m.Begins = cutAtRune(text, beginsLen)
		}
		return omitted(m)
	}
	first := 0
	if after != "" {
		first = o.index(after) + 1
	}
	kept := membersJSON{list: o.list}
	left := limit - 2
	sizes := make([]int, 0, len(o.vals)-first)
	for i := first; i < len(o.vals); i++ {
		sizes = append(sizes, o.memberSize(i))
	}
	least := leastShare + len(path)
	share, all := shareOf(sizes, left, least)
	if !all {
		left -= forOmitted + 2*len(path)
		share = max(left/4, least)
	}
	next := first
	for ; next < len(o.vals); next++ {
		v := o.vals[next]
		size := o.memberSize(next)
		if size > share {
			v = c.cut(v, attrpath.Join(path, o.name(next)), "", share-(size-len(v)))
			size += len(v) - len(o.vals[next])
		}
		if !all && size > left {
			break
		}
		left -= size
		if !o.list {
			kept.keys = append(kept.keys, o.keys[next])
		}
		kept.vals = append(kept.vals, v)
	}
	if next < len(o.vals) {
		m := omittedJSON{Entries: len(o.vals) - next}
		for i := next; i < len(o.vals); i++ {
			m.Bytes += o.memberSize(i)
		}
		if c.paths {
			m.Path = path
			if next > 0 {
				m.After = o.name(next - 1)
			}
		}
		says := omitted(m)
		if !o.list {
			kept.keys = append(kept.keys, omittedKey)
			says, _ = json.Marshal(m)
		}
		kept.vals = append(kept.vals, says)
	}
	return kept.join()
}

// shareOf is how much each of sizes can have, so that all fit into room and those
// that need less leave the rest to the others. all is false if that is less than
// least.
func shareOf(sizes []int, room, least int) (share int, all bool) {
	sorted := slices.Sorted(slices.Values(sizes))
	for i, s := range sorted {
		if share = room / (len(sorted) - i); s > share {
			return share, share >= least
		}
		room -= s
	}
	return maxAnswer, true
}

func omitted(m omittedJSON) json.RawMessage {
	b, _ := json.Marshal(map[string]omittedJSON{omittedKey: m}) // it has nothing that can't be written
	return b
}

// cutAtRune is the beginning of s, at most n bytes and no part of a character.
func cutAtRune(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// shortText is a text for the agent in no more than limit bytes, without its middle.
// The end of it is where most of them say what to do.
func shortText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const between = 60
	end := (limit - between) / 4
	head := cutAtRune(s, limit-between-end)
	if i := strings.LastIndexByte(head, ' '); i > len(head)/2 {
		head = head[:i]
	}
	tail := s[len(s)-end:]
	if i := strings.IndexByte(tail, ' '); i >= 0 && i < len(tail)/2 {
		tail = tail[i+1:]
	}
	tail = strings.ToValidUTF8(tail, "")
	return fmt.Sprintf("%s [... %d characters are left out here ...] %s", head, len(s)-len(head)-len(tail), tail)
}

// maxListed is how many bytes a list has in a sentence, and maxNext all that an
// answer that is too long says about what to do next.
const (
	maxListed = 8_000
	maxNext   = 20_000
)

// shortList joins each for a sentence. If they are too many, it says how many more
// there are, and then rest, which is where they are named.
func shortList(each []string, sep, rest string) string {
	n, size := 0, 0
	for _, e := range each {
		if size += len(e) + len(sep); size > maxListed && n > 0 {
			break
		}
		n++
	}
	out := strings.Join(each[:n], sep)
	if n < len(each) {
		out += fmt.Sprintf("%sand %d more, which %s", sep, len(each)-n, rest)
	}
	return out
}

// checkNothingOmitted refuses what somebody took over from an answer that was too
// long, with what stands there for the rest.
func checkNothingOmitted(v any, path string) error {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t[omittedKey]; ok {
			return fmt.Errorf("%s has %s in it. That is no value: it stands where a tool's answer left something out. Get that with its path first", path, omittedKey)
		}
		for k, e := range t {
			if err := checkNothingOmitted(e, attrpath.Join(path, k)); err != nil {
				return err
			}
		}
	case []any:
		for i, e := range t {
			if err := checkNothingOmitted(e, attrpath.Join(path, strconv.Itoa(i))); err != nil {
				return err
			}
		}
	}
	return nil
}
