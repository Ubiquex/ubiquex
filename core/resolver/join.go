package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

const markerJoin = core.JoinMarkerKey

// JoinForm is how to have a text with something of another resource in it (UBI-429).
const JoinForm = `{"$join": ["<text>", ` + RefForm + `, "<text>"]}`

// ErrJoin means a $join has something in it that can't be a part of a text.
var ErrJoin = errors.New("resolve: a $join can't have that in it")

// TextPlacer is an optional SchemaInspector capability: whether what typeName has at
// path is a text, a number or a boolean. It is true if the schema does not say.
type TextPlacer interface {
	IsText(typeName, path string) bool
}

// asJoin is the parts of v, if it is a $join.
func asJoin(v interface{}) ([]interface{}, bool) {
	m, _ := v.(map[string]interface{})
	parts, ok := m[markerJoin].([]interface{})
	return parts, ok && len(m) == 1 && len(parts) > 0
}

// join refuses t, which has a $join, if it is not one.
func (c *markerCheck) join(t map[string]interface{}, p place) {
	parts, isList := t[markerJoin].([]interface{})
	wrong := ""
	switch {
	case len(t) > 1:
		wrong = "nothing else can be in the object that has it"
	case !isList:
		wrong = "it has to be a list of texts and references"
	case len(parts) == 0:
		wrong = "its list is empty"
	}
	if wrong != "" {
		c.say(p, ErrMarkerShape, "ubx can't read this $join: %s. Write %s", wrong, JoinForm)
		return
	}
	for i, part := range parts {
		c.joined(i, part, p)
	}
}

// joined refuses part, which is at i in a $join, if it can't be there.
func (c *markerCheck) joined(i int, part interface{}, p place) {
	is := ""
	switch t := part.(type) {
	case string:
		c.literal(t, p)
		if doc, err := core.DecodeEmbedded(t); err == nil && containsMarker(doc) {
			c.say(p, ErrJoin, "part %d is JSON with a reference in it, and would stay as it is. Write all of the JSON as one text, without a $join around it", i+1)
		}
		return
	case map[string]interface{}:
		if _, has := t[markerSecret]; has {
			c.say(p, ErrJoin, "part %d is a secret, and the text would have its value in clear. Have all of the text as one secret, and set an attribute that is sensitive from it: %s", i+1, secretForm(c.secrets))
			return
		}
		if _, has := t[markerJoin]; has {
			c.say(p, ErrJoin, "part %d is a $join itself. Write its parts into this one", i+1)
			return
		}
		if _, has := t[markerRef]; has {
			c.ref(t, p)
			return
		}
		if c.marker(t, p) {
			return
		}
		is = "an object"
	case []interface{}:
		is = "a list"
	case nil:
		is = "null"
	default:
		text, _ := core.TextOf(t)
		c.say(p, ErrJoin, "part %d is not a text. Write it as one: %q", i+1, p.shows(text))
		return
	}
	c.say(p, ErrJoin, "part %d is %s. It takes texts, $ref and $cross: %s", i+1, is, JoinForm)
}

// likeJoin refuses t if somebody made up a marker in place of $join, such as
// {"$concat": ["a", {"$ref": ...}]}: nothing but a key with a $, and a list with a text
// and a reference in it. It would reach the provider as such an object.
func (c *markerCheck) likeJoin(t map[string]interface{}, p place) bool {
	if len(t) != 1 {
		return false
	}
	key := sortedMapKeys(t)[0]
	parts, _ := t[key].([]interface{})
	text, ref := false, false
	for _, part := range parts {
		m, _ := part.(map[string]interface{})
		_, isText := part.(string)
		_, isCross := m[markerCross]
		_, isRef := m[markerRef]
		text, ref = text || isText, ref || isCross || isRef && c.ownsRef(m, p)
	}
	if !strings.HasPrefix(key, "$") || !text || !ref {
		return false
	}
	c.say(p, ErrMarkerShape, "ubx has no marker %q, and would send the object as it is. To put a text together, write %s. "+
		"If the object has to be sent like that, write each reference in it as a $join of its own: "+`{"$join": [`+RefForm+`]}`, p.shows(key), JoinForm)
	return true
}

var (
	templated = regexp.MustCompile(`\$\{([^{}]*)\}`)
	inText    = regexp.MustCompile(`\{\s*"\$(?:ref|cross)"\s*:`)
	// printed is what Go's fmt makes of a *Computed of the SDK: "&{payments.aws_vpc.main.id}",
	// with "address:" in it for %+v, and as sdk.Computed{address:"..."} for %#v.
	printed = regexp.MustCompile(`(?:&|sdk\.Computed)\{(?:address:)?([^{}]*)\}`)
)

// template refuses s if it has a reference in the middle of it that nobody fills in:
// "${payments.aws_vpc.main.id}", the JSON of a $ref or a $cross, or what a Go program gets
// that puts a reference into a text with fmt.Sprintf. All but a $cross only count with a
// resource that the stack has, or gets with this change.
// Every other text is sent as it is.
func (c *markerCheck) template(s string, p place) {
	to := ""
	for _, m := range templated.FindAllStringSubmatch(s, -1) {
		if c.isThere(m[1]) {
			to = m[1]
			break
		}
	}
	if doc, err := core.DecodeEmbedded(s); to == "" && (err != nil || !isContainer(doc)) {
		for _, at := range inText.FindAllStringIndex(s, -1) {
			var t map[string]interface{}
			if json.NewDecoder(strings.NewReader(s[at[0]:])).Decode(&t) != nil {
				continue
			}
			if inner, ok := asMarker(t, markerCross); ok {
				if target, _ := inner["to"].(string); target != "" {
					c.say(p, ErrMarkerShape, "a $cross in the middle of a text stays as it is. Write %s", strings.Replace(JoinForm, RefForm, crossForm(p.shows(target)), 1))
					return
				}
			}
			target, _ := t[markerRef].(string)
			if inner, ok := t[markerRef].(map[string]interface{}); ok {
				target = c.target(inner)
			}
			if c.isThere(target) {
				to = target
				break
			}
		}
	}
	for _, m := range printed.FindAllStringSubmatch(s, -1) {
		at := m[1]
		if text, err := strconv.Unquote(at); err == nil {
			at = text
		}
		if to == "" && c.isPrinted(at) {
			c.say(p, ErrMarkerShape, "a reference can't be put into a text with fmt.Sprintf, which writes %q and not its value. Write %s, in Go as map[string]any{\"$join\": []any{\"<text>\", reference, \"<text>\"}}. "+
				"If the text has to have exactly this in it, write it as a $join of two texts that are each a part of it",
				p.shows(m[0]), strings.Replace(JoinForm, RefForm, c.refForm(p.shows(at)), 1))
			return
		}
	}
	if to != "" {
		c.say(p, ErrMarkerShape, "a reference in the middle of a text stays as it is, because ubx has no templates. Write %s. "+
			"If the text has to have exactly this in it, write it as a $join of two texts that are each a part of it",
			strings.Replace(JoinForm, RefForm, c.refForm(p.shows(to)), 1))
	}
}

// isThere reports whether s is an attribute of a resource of the stack.
func (c *markerCheck) isThere(s string) bool {
	full, ours := c.address(s)
	if !ours {
		return false
	}
	at, _, err := splitRefTarget(full)
	addr, ok := core.ParseAddress(at)
	return err == nil && ok && c.has(addr)
}

// isPrinted reports whether s is the address of a *Computed: of a resource of the stack or
// of a data source that the program reads, with an attribute or without.
func (c *markerCheck) isPrinted(s string) bool {
	parts := strings.SplitN(s, ".", 4)
	addr, ok := core.ParseAddress(strings.Join(parts[:min(3, len(parts))], "."))
	return ok && addr.Stack == c.stack && (c.reads[addr] || c.has(addr))
}

func isContainer(v interface{}) bool {
	switch v.(type) {
	case map[string]interface{}, []interface{}:
		return true
	}
	return false
}

// resolveJoin is the text that parts make, or a $join if one of them is only known
// once the change is applied. It notes at the entry where the text is from.
func resolveJoin(parts []interface{}, from string, l *core.Ledger, batch map[string]*batchEntry, destroyAddrs map[string]bool, scope LedgerScope) (interface{}, []core.ResolutionInput, error) {
	values, sources := make([]interface{}, len(parts)), make([]interface{}, len(parts))
	var allInputs []core.ResolutionInput
	for i, part := range parts {
		if text, ok := part.(string); ok {
			values[i], sources[i] = text, text
			continue
		}
		var v interface{}
		var inputs []core.ResolutionInput
		var err error
		var to string
		isRef := false
		if inner, ok := asMarker(part, markerRef); ok {
			to, _ = inner["to"].(string)
			isRef = true
			v, inputs, err = resolveRef(inner, batch, destroyAddrs, l)
		} else if inner, ok := asMarker(part, markerCross); ok {
			to, _ = inner["to"].(string)
			v, inputs, err = resolveCross(inner, from, l, scope)
		} else {
			err = fmt.Errorf("%w: part %d is no text, $ref or $cross", ErrJoin, i+1)
		}
		if errors.Is(err, ErrRefToSensitive) {
			err = sensitiveInJoin(to)
		}
		if err != nil {
			return nil, nil, err
		}
		addr, attr, err := splitRefTarget(to)
		if err != nil {
			return nil, nil, err
		}
		to = addr + "." + attr
		target := batch[addr]
		if isRef && isComputedMarker(v) {
			if tp, ok := target.provider.Schema.(TextPlacer); ok && !tp.IsText(target.ri.Type, attr) {
				return nil, nil, notAText(to, "an object or a list")
			}
		} else if err := canJoin(to, v); err != nil {
			return nil, nil, err
		}
		values[i], sources[i] = v, v
		if isRef && (target == nil || !target.isDataSource()) {
			sources[i] = map[string]interface{}{markerComputed: map[string]interface{}{"from": to}}
		}
		allInputs = append(allInputs, inputs...)
	}
	joined, err := joinUp(values)
	if err != nil {
		return nil, nil, err
	}
	if source, _ := core.Join(sources); batch[from] != nil {
		if _, ok := core.JoinParts(source); ok {
			key, err := core.CanonicalJSON(map[string]interface{}{markerJoin: parts})
			if err != nil {
				return nil, nil, err
			}
			text, err := core.SourceText(source)
			if err != nil {
				return nil, nil, err
			}
			if batch[from].joins == nil {
				batch[from].joins = map[string]string{}
			}
			batch[from].joins[string(key)] = text
		}
	}
	return joined, allInputs, nil
}

// joinUp is core.Join. It refuses a text that is JSON with a marker in it, because
// the apply would fill that in, and nobody has looked at it.
func joinUp(values []interface{}) (interface{}, error) {
	joined, ok := core.Join(values)
	if !ok {
		return nil, ErrJoin
	}
	if text, is := joined.(string); is {
		if doc, err := core.DecodeEmbedded(text); err == nil && containsMarker(doc) {
			return nil, fmt.Errorf("%w: the text is JSON with a reference in it. Write all of the JSON as one text, without a $join around it", ErrJoin)
		}
	}
	return joined, nil
}

// canJoin is why v, the value of the attribute to, can't be a part of a text.
func canJoin(to string, v interface{}) error {
	_, secret := asMarker(v, markerSecret)
	m, _ := v.(map[string]interface{})
	_, redacted := m[core.RedactedMarkerKey]
	switch {
	case secret || redacted:
		return sensitiveInJoin(to)
	case len(core.ComputedFrom(v)) > 0 || isJoin(v):
		return fmt.Errorf("%w: %s is not known yet itself. Refer to what it is made from", ErrJoin, to)
	}
	switch v.(type) {
	case nil:
		return notAText(to, "null")
	case []interface{}:
		return notAText(to, "a list")
	case map[string]interface{}:
		return notAText(to, "an object")
	}
	return nil
}

func isJoin(v interface{}) bool { _, ok := asJoin(v); return ok }

func notAText(to, is string) error {
	return fmt.Errorf("%w: %s is %s. Name something in it that is a text, a number or a boolean", ErrJoin, to, is)
}

func sensitiveInJoin(to string) error {
	return fmt.Errorf("%w: %w: %s. ubx keeps no value of a sensitive attribute, and the text would have it in clear. Have all of the text as one secret, and set an attribute that is sensitive from it: %s",
		ErrJoin, ErrRefToSensitive, to, secretForm(nil))
}

// joinedFrom is where the text of t, a $join in e's config, is from, or "" if it
// has nothing from another resource of the stack.
func (e *batchEntry) joinedFrom(t map[string]interface{}) (string, error) {
	key, err := core.CanonicalJSON(t)
	return e.joins[string(key)], err
}
