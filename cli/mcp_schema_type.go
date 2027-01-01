package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/provider"
)

// What schema says of one type, or of a place in it. It opens the objects of the
// type one after the other, what has to be set and what is near the top first, for
// as long as there is room. One that stays closed says how much is in it.

type schemaTypeJSON struct {
	Format   int    `json:"format"`
	Note     string `json:"note,omitempty"` // what isn't here, and how to get it
	Stack    string `json:"stack"`
	Provider string `json:"provider"`
	Type     string `json:"type"`
	// Path is the place that was asked for, and Attribute or NestedBlock what is
	// there. Without one, Block is the whole type.
	Path        string            `json:"path,omitempty"`
	Attribute   *schemaAttrJSON   `json:"attribute,omitempty"`
	NestedBlock *schemaNestedJSON `json:"nested_block,omitempty"`
	Block       *schemaBlockJSON  `json:"block,omitempty"`
	NotLoaded   []notLoadedJSON   `json:"not_loaded,omitempty"`
	Secrets     []string          `json:"secrets"` // as in schemaListJSON
}

func (schemaTypeJSON) rest() string { return "Call schema with a path further down." }

type schemaBlockJSON struct {
	Attributes []schemaAttrJSON   `json:"attributes,omitzero"`
	Blocks     []schemaNestedJSON `json:"blocks,omitempty"`
	schemaSetByProvider
	NotShown       string   `json:"not_shown,omitempty"`
	SensitiveParts []string `json:"sensitive_parts,omitempty"` // of what is not shown
	SameAs         string   `json:"same_as,omitempty"`
}

type schemaAttrJSON struct {
	Name string `json:"name"`
	// Type of one with Nested has "object" where they are.
	Type      json.RawMessage `json:"type,omitempty"`
	Required  bool            `json:"required,omitempty"`
	Optional  bool            `json:"optional,omitempty"`
	Computed  bool            `json:"computed,omitempty"`
	Sensitive bool            `json:"sensitive,omitempty"`
	// SensitiveParts are the parts of a value that are sensitive when all of
	// it is not and nothing below it here says so, by their paths in it.
	SensitiveParts []string         `json:"sensitive_parts,omitempty"`
	Description    string           `json:"description,omitempty"`
	Nested         []schemaAttrJSON `json:"nested,omitempty"`
	schemaSetByProvider
	// SameAs is the path of what has the same attributes in it, and is described
	// in this answer.
	SameAs string `json:"same_as,omitempty"`
	// NotShown says how much is in it that isn't here, and how to get that.
	NotShown string `json:"not_shown,omitempty"`
}

type schemaNestedJSON struct {
	Name     string `json:"name"`
	Nesting  string `json:"nesting"`
	MaxItems int64  `json:"max_items,omitempty"`
	// Sensitive is that all of it is.
	Sensitive bool            `json:"sensitive,omitempty"`
	Block     schemaBlockJSON `json:"block"`
}

// schemaSetByProvider is what nobody but the provider sets in an object: the names,
// or a []schemaAttrJSON if the call asks for it.
type schemaSetByProvider struct {
	SetByProvider any `json:"set_by_provider,omitempty"`
	// SetByProviderSensitive is what of that is sensitive, by its path.
	SetByProviderSensitive []string `json:"set_by_provider_sensitive,omitempty"`
}

// schemaLevel is an object of the type: the type itself, or what is in an attribute
// or in a block.
type schemaLevel struct {
	path   string
	attrs  []provider.Attribute
	blocks []provider.NestedBlock
	sens   provider.Sensitivity
	owned  bool // only the provider sets it, and so all that is in it
	secret bool // all of it is sensitive
}

// schemaPart is one attribute or one block of a level.
type schemaPart struct {
	attr  *provider.Attribute
	block *provider.NestedBlock
	owned bool
}

func (p schemaPart) name() string {
	if p.attr != nil {
		return p.attr.Name
	}
	return p.block.TypeName
}

// parts is what l has, in the order in which it is shown: what is required, what
// else can be set, blocks, and what only the provider sets, each by name.
func (l schemaLevel) parts() []schemaPart {
	var out []schemaPart
	for i := range l.attrs {
		a := &l.attrs[i]
		out = append(out, schemaPart{attr: a, owned: l.owned || a.Computed && !a.Optional && !a.Required})
	}
	for i := range l.blocks {
		out = append(out, schemaPart{block: &l.blocks[i], owned: l.owned})
	}
	rank := func(p schemaPart) int {
		switch {
		case p.owned && !l.owned:
			return 3
		case p.block != nil:
			return 2
		case p.attr.Required && !l.owned:
			return 0
		}
		return 1
	}
	slices.SortStableFunc(out, func(a, b schemaPart) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a.name(), b.name())
	})
	return out
}

// in is the object that p has in it. ok is false if there is none.
func (l schemaLevel) in(p schemaPart) (in schemaLevel, ok bool) {
	in = schemaLevel{path: attrpath.Join(l.path, p.name()), owned: p.owned}
	in.sens, in.secret, _ = l.sens.In(p.name())
	in.secret = in.secret || l.secret
	if p.block != nil {
		in.attrs, in.blocks = p.block.Block.Attributes, p.block.Block.NestedBlocks
		return in, true
	}
	if in.attrs = p.attr.NestedAttributes; p.attr.Nesting == provider.NestingInvalid {
		_, in.attrs = typeAround(p.attr.Type)
	}
	return in, len(in.attrs) > 0
}

// typeAround is the type raw with "object" for the object in it, and the
// attributes of that. A type says nothing about them but their names and types.
func typeAround(raw json.RawMessage) (json.RawMessage, []provider.Attribute) {
	if !strings.Contains(string(raw), `"object"`) {
		return raw, nil
	}
	ty, err := ctyjson.UnmarshalType(raw)
	if err != nil {
		return raw, nil
	}
	around, end := "", ""
	for ty.IsCollectionType() {
		kind := "map"
		if ty.IsListType() {
			kind = "list"
		} else if ty.IsSetType() {
			kind = "set"
		}
		around, end = around+`["`+kind+`",`, end+"]"
		ty = ty.ElementType()
	}
	if !ty.IsObjectType() {
		return raw, nil
	}
	var attrs []provider.Attribute
	for _, name := range slices.Sorted(maps.Keys(ty.AttributeTypes())) {
		b, err := ctyjson.MarshalType(ty.AttributeType(name))
		if err != nil {
			return raw, nil
		}
		attrs = append(attrs, provider.Attribute{Name: name, Type: b})
	}
	return json.RawMessage(around + `"object"` + end), attrs
}

// at is the part at keys in l, and the level that it is in.
func (l schemaLevel) at(keys []string) (schemaLevel, schemaPart, error) {
	for i := 0; ; i++ {
		var found schemaPart
		var names []string
		for _, p := range l.parts() {
			if names = append(names, p.name()); p.name() == keys[i] {
				found = p
			}
		}
		if found == (schemaPart{}) {
			where := "The type"
			if l.path != "" {
				where = l.path
			}
			return l, found, fmt.Errorf("there is no %s: %s has no %q. It has %s", attrpath.Of(keys...), where, keys[i], shortList(names, ", ", "schema shows at that path"))
		}
		in, ok := l.in(found)
		// Somebody can write a place as it is in a state, with an index or a key.
		if ok && i+1 < len(keys) && found.many() && !slices.ContainsFunc(in.parts(), func(p schemaPart) bool { return p.name() == keys[i+1] }) {
			if _, err := strconv.Atoi(keys[i+1]); err == nil || keys[i+1] == "*" {
				keys = slices.Delete(slices.Clone(keys), i+1, i+2)
			}
		}
		if i == len(keys)-1 {
			return l, found, nil
		}
		if !ok {
			return l, found, fmt.Errorf("there is no %s: %s has no attributes in it", attrpath.Of(keys...), in.path)
		}
		l = in
	}
}

func (p schemaPart) many() bool {
	if p.block != nil {
		return p.block.Nesting != provider.NestingSingle && p.block.Nesting != provider.NestingGroup
	}
	return p.attr.Nesting != provider.NestingSingle
}

// How much of the descriptions an answer has.
const (
	wholeText = iota
	firstSentences
	noText
)

// schemaWriter writes one answer.
type schemaWriter struct {
	text          int  // wholeText, ...
	cut           bool // the level that was asked for may be shown in part
	setByProvider bool // describe it, and don't only name it
	room          int

	closed []*closedPart
	shown  map[schemaSame]string // the path where it is described
	below  map[*provider.Attribute]int

	leftOut, sameAs, shortText bool // for the note
}

// schemaSame is what two objects have in common that are described alike.
type schemaSame struct {
	first *provider.Attribute
	owned bool
}

// closedPart is an object that can still be opened. put shows what is in it, and
// size is how long it is then.
type closedPart struct {
	level  schemaLevel
	far    int // from the top. What has to be set is nearer
	around []schemaSame
	block  *schemaBlockJSON
	attr   *schemaAttrJSON
}

func (c *closedPart) size() int {
	if c.attr != nil {
		return jsonSize(c.attr)
	}
	return jsonSize(c.block)
}

// describeType fills in out, which has nothing yet but what is around the type. If it
// doesn't fit in limit, the descriptions get shorter first, and then what is deep
// inside is left out.
func describeType(out schemaTypeJSON, l schemaLevel, in schemaToolInput, limit int) (schemaTypeJSON, error) {
	var part schemaPart
	inside, hasInside := l, true
	if in.Path != "" {
		keys, err := attrpath.Split(in.Path)
		if err != nil {
			return out, err
		}
		if l, part, err = l.at(keys); err != nil {
			return out, err
		}
		inside, hasInside = l.in(part)
		out.Path = inside.path
	}
	from := 0
	if in.After != "" {
		at := slices.IndexFunc(inside.parts(), func(p schemaPart) bool { return p.name() == in.After })
		if at < 0 || !hasInside {
			return out, fmt.Errorf("there is no %q here to go on after", in.After)
		}
		from = at + 1
	}
	const forNote = 900
	for _, w := range []schemaWriter{{text: wholeText}, {text: firstSentences}, {text: noText}, {text: noText, cut: true}} {
		w.setByProvider = in.SetByProvider
		w.shown, w.below = map[schemaSame]string{}, map[*provider.Attribute]int{}
		w.room = limit - forNote - jsonSize(out)
		try := out
		first := &closedPart{level: inside}
		switch {
		case in.Path == "":
			try.Block = &schemaBlockJSON{}
			first.block = try.Block
		case part.block != nil:
			try.NestedBlock = &schemaNestedJSON{Name: part.name(), Nesting: nestingName(part.block.Nesting), MaxItems: part.block.MaxItems, Sensitive: inside.secret}
			first.block = &try.NestedBlock.Block
		default:
			// All of its own text, whatever there is room for below it.
			whole := schemaWriter{text: wholeText, below: w.below}
			a := whole.attr(l, part, hasInside)
			_, _, a.SensitiveParts = l.sens.In(a.Name)
			a.NotShown, a.Sensitive = "", inside.secret
			try.Attribute, first.attr = &a, &a
		}
		w.room -= first.size()
		if hasInside && !w.show(first, from, true) {
			continue
		}
		if !w.showAll() {
			continue
		}
		try.Note = w.note()
		return try, nil
	}
	return out, errors.New("the schema of this type is too long for an answer, even in part")
}

func (w *schemaWriter) note() string {
	var says []string
	if w.leftOut {
		says = append(says, "Not all of it is here. Where not_shown is, call schema again with the path, and the after if there is one, that stand there.")
	}
	switch {
	case w.text == noText:
		says = append(says, "Descriptions are left out: path to one attribute has its description.")
	case w.shortText:
		says = append(says, "A description that ends with … is cut: path to that attribute has all of it.")
	}
	if w.sameAs {
		says = append(says, "same_as is the path of what has the same attributes in it.")
	}
	return strings.Join(says, " ")
}

// showAll opens what there is room for, the nearest first. It is false if something
// stays closed and the descriptions could still be shorter.
func (w *schemaWriter) showAll() bool {
	for len(w.closed) > 0 {
		at := 0
		for i, c := range w.closed {
			if c.far < w.closed[at].far {
				at = i
			}
		}
		next := w.closed[at]
		w.closed = slices.Delete(w.closed, at, at+1)
		if !w.show(next, 0, false) {
			if w.text == wholeText {
				return false
			}
			w.leftOut = true
		}
	}
	return true
}

// sameSize is how long a description has to be for another place to name it. What
// is shorter is easier to read where it is.
const sameSize = 400

// show puts in what is in c, from its part from on, if there is room for it. asked
// says that it is what the call is for.
func (w *schemaWriter) show(c *closedPart, from int, asked bool) bool {
	parts := c.level.parts()[from:]
	same := schemaSame{owned: c.level.owned}
	if len(c.level.attrs) > 0 && len(c.level.blocks) == 0 && !c.level.sens.Overridden() {
		same.first = &c.level.attrs[0]
	}
	was := c.size()
	put := func(n int) (opened closedPart, closed []*closedPart, size int) {
		opened = closedPart{level: c.level, far: c.far, around: c.around}
		in, closed := w.level(c, parts[:n])
		if n < len(parts) {
			in.NotShown = fmt.Sprintf("%d more after %s", len(parts)-n, parts[n-1].name())
			if c.level.path != "" {
				in.NotShown += ", path " + c.level.path
			}
			in.SensitiveParts = partsOf(schemaLevel{sens: c.level.sens}, parts[n:])
		}
		if c.block != nil {
			opened.block = in
		} else {
			a := *c.attr
			a.Nested, a.schemaSetByProvider = in.Attributes, in.schemaSetByProvider
			a.NotShown = in.NotShown
			if !c.level.fromType() {
				a.SensitiveParts = in.SensitiveParts
			}
			opened.attr = &a
		}
		return opened, closed, opened.size()
	}

	n := len(parts)
	opened, closed, size := put(n)
	if at, ok := w.shown[same]; ok && same.first != nil && !asked && (size-was > sameSize || slices.Contains(c.around, same)) {
		if c.block != nil {
			c.block.SameAs, c.block.NotShown = at, ""
		} else {
			c.attr.SameAs, c.attr.NotShown = at, ""
		}
		w.room -= c.size() - was
		w.sameAs = true
		return true
	}
	if asked && w.cut {
		for ; size-was > w.room && n > 1; opened, closed, size = put(n) {
			n = n * 3 / 4
		}
		w.leftOut = w.leftOut || n < len(parts)
	}
	if size-was > w.room {
		return false
	}
	w.room -= size - was
	if c.block != nil {
		*c.block = *opened.block
	} else {
		*c.attr = *opened.attr
	}
	if same.first != nil && n == len(c.level.parts()) {
		w.shown[same] = c.level.path
	}
	for _, in := range closed {
		in.around = append(slices.Clone(c.around), same)
	}
	w.closed = append(w.closed, closed...)
	return true
}

// fromType reports whether nothing but a type names what is in l.
func (l schemaLevel) fromType() bool {
	return len(l.attrs) > 0 && !slices.ContainsFunc(l.attrs, func(a provider.Attribute) bool {
		return a.Required || a.Optional || a.Computed
	})
}

// level is parts of what is in c, each of them closed.
func (w *schemaWriter) level(c *closedPart, parts []schemaPart) (*schemaBlockJSON, []*closedPart) {
	l := c.level
	out := &schemaBlockJSON{}
	var closed []*closedPart
	var names []string
	var only []schemaPart
	var attrs, set, blocks []schemaPart
	for _, p := range parts {
		switch {
		case p.block != nil:
			blocks = append(blocks, p)
		case p.owned && !l.owned && !w.setByProvider:
			names = append(names, p.name())
			only = append(only, p)
		case p.owned && !l.owned:
			set = append(set, p)
		default:
			attrs = append(attrs, p)
		}
	}
	add := func(parts []schemaPart) []schemaAttrJSON {
		to := make([]schemaAttrJSON, len(parts)) // what is closed keeps a pointer into it
		for i, p := range parts {
			in, ok := l.in(p)
			ok = ok && (p.attr.Nesting != provider.NestingInvalid || w.text != wholeText && len(p.attr.Type) > sameSize)
			if to[i] = w.attr(l, p, ok); !ok {
				continue
			}
			far := c.far + 2
			if p.owned {
				far += 2
			} else if p.attr.Required {
				far--
			}
			closed = append(closed, &closedPart{level: in, far: far, attr: &to[i]})
		}
		return to
	}
	out.Attributes = add(attrs)
	if len(set) > 0 {
		out.SetByProvider = add(set)
	}
	if len(names) > 0 {
		out.SetByProvider, out.SetByProviderSensitive = names, partsOf(l, only)
	}
	out.Blocks = make([]schemaNestedJSON, len(blocks))
	for i, p := range blocks {
		in, _ := l.in(p)
		_, whole, _ := l.sens.In(p.name())
		out.Blocks[i] = schemaNestedJSON{Name: p.name(), Nesting: nestingName(p.block.Nesting), MaxItems: p.block.MaxItems, Sensitive: whole,
			Block: schemaBlockJSON{NotShown: w.notShown(in)}}
		if !whole {
			out.Blocks[i].Block.SensitiveParts = listParts(in.sens)
		}
		closed = append(closed, &closedPart{level: in, far: c.far + 2, block: &out.Blocks[i].Block})
	}
	return out, closed
}

// attr is p without what is in it. closed says that there is something, which can
// be opened.
func (w *schemaWriter) attr(l schemaLevel, p schemaPart, closed bool) schemaAttrJSON {
	a := p.attr
	_, whole, only := l.sens.In(a.Name)
	out := schemaAttrJSON{Name: a.Name, Type: a.Type, Computed: a.Computed || p.owned, Sensitive: whole, SensitiveParts: only}
	if !p.owned {
		out.Required, out.Optional = a.Required, a.Optional
	}
	switch out.Description = a.Description; w.text {
	case noText:
		out.Description = ""
	case firstSentences:
		out.Description = firstSentence(a.Description)
		w.shortText = w.shortText || out.Description != a.Description
	}
	around := map[provider.NestingMode]string{provider.NestingList: `["list","object"]`, provider.NestingSet: `["set","object"]`, provider.NestingMap: `["map","object"]`}
	if t, ok := around[a.Nesting]; ok {
		out.Type = json.RawMessage(t)
	} else if a.Nesting != provider.NestingInvalid {
		out.Type = json.RawMessage(`"object"`)
	}
	if closed {
		in, _ := l.in(p)
		if a.Nesting == provider.NestingInvalid {
			out.Type, _ = typeAround(a.Type)
		}
		out.NotShown = w.notShown(in)
		if !whole {
			out.SensitiveParts = listParts(in.sens)
		}
	}
	return out
}

func (w *schemaWriter) notShown(in schemaLevel) string {
	n := w.count(in)
	word := "attributes"
	if n == 1 {
		word = "attribute"
	}
	return fmt.Sprintf("%d %s, path %s", n, word, in.path)
}

// count is how many attributes are in l, at any depth. An object that is inside
// itself counts once.
func (w *schemaWriter) count(l schemaLevel) int {
	return w.countAttrs(l.attrs) + w.countBlocks(l.blocks)
}

func (w *schemaWriter) countAttrs(attrs []provider.Attribute) int {
	if len(attrs) == 0 {
		return 0
	}
	if n, ok := w.below[&attrs[0]]; ok {
		return n
	}
	w.below[&attrs[0]] = 0
	n := 0
	for _, a := range attrs {
		n += 1 + w.countAttrs(a.NestedAttributes)
	}
	w.below[&attrs[0]] = n
	return n
}

func (w *schemaWriter) countBlocks(blocks []provider.NestedBlock) int {
	n := 0
	for _, nb := range blocks {
		n += 1 + w.countAttrs(nb.Block.Attributes) + w.countBlocks(nb.Block.NestedBlocks)
	}
	return n
}

// sensitiveListed is how many sensitive places are named where something is not
// shown. The answer says how many more there are.
const sensitiveListed = 20

func listParts(s provider.Sensitivity) []string {
	paths, total := s.Parts(sensitiveListed)
	if total > len(paths) {
		paths = append(paths, fmt.Sprintf("and %d more", total-len(paths)))
	}
	return paths
}

// partsOf is what is sensitive of parts and in them, by its path in l.
func partsOf(l schemaLevel, parts []schemaPart) []string {
	var out []string
	more := 0
	for _, p := range parts {
		in, whole, _ := l.sens.In(p.name())
		paths, total := in.Parts(sensitiveListed)
		if whole {
			paths, total = []string{""}, 1
		}
		for _, path := range paths {
			if len(out) == sensitiveListed {
				break
			}
			out = append(out, attrpath.Concat(attrpath.Of(p.name()), path))
			total--
		}
		more += total
	}
	if more > 0 {
		out = append(out, fmt.Sprintf("and %d more", more))
	}
	return out
}

// longSentence is how long a first sentence can be.
const longSentence = 300

// firstSentence is the first one of s, with … at its end if there is more.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	end := len(s)
	for i := 0; i < len(s); i++ {
		if strings.HasPrefix(s[i:], "\n\n") {
			end = i
			break
		}
		if s[i] != '.' && s[i] != '!' && s[i] != '?' || i+1 == len(s) || s[i+1] != ' ' && s[i+1] != '\n' {
			continue
		}
		word := strings.ToLower(s[strings.LastIndexAny(s[:i], " \n(")+1 : i])
		if slices.Contains([]string{"e.g", "i.e", "etc", "vs", "cf", "ex", "no", "incl", "approx"}, word) {
			continue
		}
		end = i + 1
		break
	}
	out := s[:end]
	if len(out) > longSentence {
		out = cutAtRune(out, longSentence)
		if i := strings.LastIndexAny(out, " \n"); i > 0 {
			out = out[:i]
		}
	}
	if out = strings.TrimSpace(out); len(out) == len(s) {
		return s
	}
	return out + " …"
}

// nestingName is a nested block's nesting mode in the words Terraform's
// own schema documentation uses for it.
func nestingName(m provider.NestingMode) string {
	switch m {
	case provider.NestingSingle:
		return "single"
	case provider.NestingList:
		return "list"
	case provider.NestingSet:
		return "set"
	case provider.NestingMap:
		return "map"
	case provider.NestingGroup:
		return "group"
	}
	return "invalid"
}
