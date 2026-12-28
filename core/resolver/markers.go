package resolver

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/internal/attrpath"
)

// What a change can't have in it is refused here, before anything of it is
// resolved: something that was meant as one of ubx's markers and is not one
// (UBI-374). It would be an ordinary value to everything after this, and go to
// the provider as it is.
//
// An object is ubx's if it has one of the keys $cross, $secret, $computed and
// $ephemeral. No kind of document that we know of uses those.
//
// $ref is also a keyword of JSON Schema and OpenAPI, so there it depends on
// what it holds, and markerCheck.ownsRef decides:
//
//   - A string is ubx's if it starts with an address: this stack's name and two
//     more parts, or a resource type that the stack knows, with a name after it
//     and with or without a stack before it. A file name like
//     "payments.v1.Pet.json" is none, unless the type in it is known.
//   - An object is ubx's if it has "to", or an address in it. It also is if
//     $ref stands alone, except in "properties", where JSON Schema has the names
//     of properties.
//   - Null and an empty string are ubx's if $ref stands alone. A list, a number
//     and a boolean always are, except a boolean in "properties".
//   - Whatever it holds is ubx's where the provider's schema has no place for an
//     object with such a key, for example in an attribute that takes a string.
//
// Everything else is a document's, and stays as it is: "#/components/schemas/Pet",
// "https://example.com/pet.json", "./pet.yaml", "Pet".
//
// Where that is wrong, it refuses a document that has a file named like an
// address, and not a reference that would have reached the provider. The author
// of the document sees the refusal and can write "./" before the name, which
// means the same. A reference that is let through is seen by nobody.

// ErrMarkerShape means a config has something that looks like one of ubx's
// markers, and that ubx could not read or that nobody can write in a change.
var ErrMarkerShape = errors.New("resolve: malformed reference")

// RefForm is how to refer to an attribute of another resource of the stack,
// and CrossForm how to refer to one of another stack.
const (
	RefForm   = `{"$ref": {"to": "` + attributeForm + `"}}`
	CrossForm = `{"$cross": {"ledger_dir": "<ledger>", "to": "` + attributeForm + `"}}`

	attributeForm = "<stack>.<type>.<name>.<attribute>"
)

// CrossTo is CrossForm for the attribute at to, in the ledger ledgerDir.
func CrossTo(ledgerDir, to string) string {
	quote := func(s string) string {
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false) // a store's address has & in it
		_ = enc.Encode(s)        // a string always encodes
		return strings.TrimSpace(b.String())
	}
	return strings.NewReplacer(`"<ledger>"`, quote(ledgerDir), `"`+attributeForm+`"`, quote(to)).Replace(CrossForm)
}

// KeyPlacer is an optional SchemaInspector capability: whether what typeName
// has at path can be an object with key in it. It is true if the schema does
// not say.
type KeyPlacer interface {
	TakesKey(typeName, path, key string) bool
}

// recordedValues has Resolve take an intent whose values are from the ledger.
// What looks like a malformed marker there is a value that a resource had.
func recordedValues() ResolveOption {
	return func(o *resolveOptions) { o.recorded = true }
}

// checkIntentMarkers is what is wrong with the markers in intent, all of it.
// One whose type or config can't be read is left for resolveOnce to report.
func checkIntentMarkers(providers []DeclaredProvider, intent *IntentFile, opts resolveOptions) error {
	if opts.recorded {
		return nil
	}
	types := map[string]bool{}
	for _, ri := range intent.Resources {
		types[ri.Type] = true
	}
	for _, di := range intent.DataSources {
		types[di.Type] = true
	}
	c := markerCheck{stack: intent.Stack, secrets: opts.secrets, knows: func(typeName string) bool {
		return types[typeName] || slices.ContainsFunc(providers, func(p DeclaredProvider) bool { return p.Schema.HasType(typeName) })
	}}
	check := func(typeName, name string, hint *ProviderHint, raw json.RawMessage) {
		prov, err := InferProvider(providers, typeName, hint)
		var config interface{}
		if err != nil || json.Unmarshal(raw, &config) != nil {
			return
		}
		c.addr, c.schema = core.Address{Stack: intent.Stack, Type: typeName, Name: name}, prov.Schema
		c.walk(config, place{})
	}
	for _, ri := range intent.Resources {
		check(ri.Type, ri.Name, ri.Provider, ri.Config)
	}
	c.lookup = true
	for _, di := range intent.DataSources {
		check(di.Type, di.Name, nil, di.Lookup)
	}
	return errors.Join(c.errs...)
}

type markerCheck struct {
	stack   string
	secrets []string
	knows   func(typeName string) bool

	addr   core.Address
	schema SchemaInspector
	lookup bool // a data source's, which checkSecrets does not look at
	errs   []error
}

// place is where in a config something is.
type place struct {
	path      string // the attribute's, for the schema and for a person
	inJSON    bool   // in the JSON that the string at path is
	jsonPath  string
	sensitive bool   // in a sensitive attribute, of which no error repeats a part
	key       string // the last one
}

func (p place) at(key string) place {
	p.key = key
	switch {
	case p.sensitive:
	case p.inJSON:
		p.jsonPath = attrpath.Join(p.jsonPath, key)
	default:
		p.path = attrpath.Join(p.path, key)
	}
	return p
}

func (p place) String() string {
	switch {
	case p.path == "":
		return "its config"
	case p.jsonPath != "":
		return p.path + ", in its JSON at " + p.jsonPath
	}
	return p.path
}

func (c *markerCheck) say(p place, sentinel error, format string, args ...interface{}) {
	c.errs = append(c.errs, fmt.Errorf("%w: %s: %s: %s", sentinel, c.addr, p, fmt.Sprintf(format, args...)))
}

func (c *markerCheck) walk(v interface{}, p place) {
	if !p.sensitive && !p.inJSON && p.path != "" && c.schema.IsSensitive(c.addr.Type, p.path) {
		if !c.lookup && holdsTyped(v) {
			return // checkSecrets refuses it
		}
		p.sensitive = true
	}
	switch t := v.(type) {
	case map[string]interface{}:
		if c.marker(t, p) {
			return
		}
		for _, k := range sortedMapKeys(t) {
			c.walk(t[k], p.at(k))
		}
	case []interface{}:
		for i, el := range t {
			c.walk(el, p.at(strconv.Itoa(i)))
		}
	case string:
		c.literal(t, p)
		switch doc, _ := core.DecodeEmbedded(t); doc.(type) {
		case map[string]interface{}, []interface{}:
			p.inJSON = true
			c.walk(doc, p)
		}
	}
}

// literal refuses a string like "$ref:payments.aws_vpc.main.id". In JSON it has
// to have an address, because a document can have a text that starts like that.
// `ubx addresses` used to list what a stack has as "@payments.aws_vpc.main.id",
// for a document that ubx no longer reads.
func (c *markerCheck) literal(s string, p place) {
	if rest, is := strings.CutPrefix(s, "@"); is {
		if parts := strings.Split(rest, "."); len(parts) > 3 && c.knows(parts[1]) {
			c.say(p, ErrMarkerStringLiteral, "a string that starts with \"@\" is not a reference. Write %s", c.refForm(p.shows(rest)))
		}
		return
	}
	for _, key := range markerKeys {
		rest, is := strings.CutPrefix(s, key+":")
		if !is {
			continue
		}
		if _, ours := c.address(rest); p.inJSON && !ours {
			return
		}
		form := c.refForm(rest)
		switch {
		case key == markerSecret || p.sensitive:
			form = secretForm(c.secrets)
		case key == markerCross:
			form = crossForm(rest)
		}
		c.say(p, ErrMarkerStringLiteral, "a string that starts with %q is not a reference. Write %s", key+":", form)
		return
	}
}

// marker refuses t if it is a marker, or was meant as one, and can't be in a
// change. done says that it was, or is well-formed.
func (c *markerCheck) marker(t map[string]interface{}, p place) (done bool) {
	if _, has := t[markerSecret]; has {
		if _, ok := core.SecretName(t); !ok && (p.inJSON || c.lookup) {
			c.say(p, ErrSecretShape, "a secret can't be in a JSON string or in a lookup, in any form")
		}
		return true // checkSecrets and resolveValue do the rest
	}
	if v, has := t[markerComputed]; has {
		from, _ := v.(string)
		if inner, ok := v.(map[string]interface{}); ok {
			from, _ = inner["from"].(string)
		}
		c.say(p, ErrMarkerShape, "ubx writes $computed itself, in a plan, and a change can't have it. To use a value of another resource, write %s", c.refForm(p.shows(from)))
		return true
	}
	if _, has := t[markerEphemeral]; has {
		instead := "Write the value"
		if p.sensitive {
			instead = "Write " + secretForm(c.secrets)
		}
		c.say(p, ErrMarkerShape, "$ephemeral stands for a value that ubx did not keep, so there is nothing to send to the provider. %s, or leave the attribute out", instead)
		return true
	}
	if v, has := t[markerCross]; has {
		to, _ := v.(string)
		inner, _ := v.(map[string]interface{})
		if inner != nil {
			to, _ = inner["to"].(string)
		}
		wrong := notAReference(t, inner, p, "to", "ledger_dir", "stack")
		ledger, _ := inner["ledger_dir"].(string)
		stack, _ := inner["stack"].(string)
		if wrong == "" && (ledger == "") == (stack == "") {
			wrong = `it needs exactly one of "ledger_dir" and "stack"`
		}
		c.unread(p, markerCross, wrong, crossForm(p.shows(to)))
		return true
	}
	v, has := t[markerRef]
	if !has || !c.ownsRef(t, p) {
		return false
	}
	to, _ := v.(string)
	inner, _ := v.(map[string]interface{})
	if inner != nil {
		to = c.target(inner)
	}
	wrong := notAReference(t, inner, p, "to")
	if full, ours := c.address(to); wrong == "" && ours && full != strings.TrimSpace(to) {
		wrong = `"to" has to start with the stack`
	}
	c.unread(p, markerRef, wrong, c.refForm(p.shows(to)))
	return true
}

func (c *markerCheck) unread(p place, key, wrong, form string) {
	if wrong != "" {
		c.say(p, ErrMarkerShape, "ubx can't read this %s: %s. Write %s", key, wrong, form)
	}
}

// notAReference is what is wrong with t, whose marker holds inner and can have
// fields in it. inner is nil if it holds something else than an object.
func notAReference(t, inner map[string]interface{}, p place, fields ...string) string {
	if inner == nil {
		return `it has to be an object with "to" in it`
	}
	if len(t) > 1 {
		return "nothing else can be in the object that has it"
	}
	to, has := inner["to"]
	if !has {
		return `it has no "to"`
	}
	for _, k := range sortedMapKeys(inner) {
		if slices.Contains(fields, k) {
			continue
		}
		if p.sensitive {
			return "it has a field that it does not take"
		}
		return fmt.Sprintf("it does not take %q", k)
	}
	target, _ := to.(string)
	if _, _, err := splitRefTarget(target); errors.Is(err, attrpath.ErrMalformed) && !p.sensitive {
		return `the attribute in "to" can't be read: ` + err.Error()
	} else if err != nil {
		return `"to" has to be an address and an attribute of it`
	}
	return ""
}

// shows is s, or nothing where s can't be repeated.
func (p place) shows(s string) string {
	if p.sensitive {
		return ""
	}
	return s
}

// ownsRef reports whether the $ref in t is ubx's, by the rule at the top.
func (c *markerCheck) ownsRef(t map[string]interface{}, p place) bool {
	if kp, ok := c.schema.(KeyPlacer); ok && !p.inJSON && !p.sensitive && !kp.TakesKey(c.addr.Type, p.path, markerRef) {
		return true
	}
	alone, named := len(t) == 1, p.key == "properties"
	switch v := t[markerRef].(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return alone
		}
		_, ours := c.address(v)
		return ours
	case map[string]interface{}:
		_, hasTo := v["to"]
		return hasTo || c.target(v) != "" || alone && !named
	case nil:
		return alone
	case bool:
		return !named
	}
	return true
}

// target is the address in a $ref's object, under "to" or what somebody wrote
// in its place.
func (c *markerCheck) target(inner map[string]interface{}) string {
	if to, ok := inner["to"].(string); ok {
		return to
	}
	for _, k := range sortedMapKeys(inner) {
		if s, ok := inner[k].(string); ok {
			if _, ours := c.address(s); ours {
				return s
			}
		}
	}
	return ""
}

// address is the address that s starts with, and what comes after it, with
// this stack's name before it if s has none.
func (c *markerCheck) address(s string) (addr string, ours bool) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ".")
	typeAt, known := 1, true
	switch {
	case len(parts) > 2 && c.knows(parts[1]):
	case len(parts) > 1 && c.knows(parts[0]):
		typeAt = 0
	case len(parts) > 2 && parts[0] == c.stack:
		known = false
	default:
		return "", false
	}
	for _, part := range parts[:typeAt+2] {
		if part == "" || strings.ContainsAny(part, "#/:") {
			return "", false
		}
	}
	isFile := slices.Contains([]string{"json", "yaml", "yml"}, strings.ToLower(parts[len(parts)-1]))
	if isFile && (!known || len(parts) == typeAt+2) {
		return "", false
	}
	if typeAt == 0 {
		s = c.stack + "." + s
	}
	return s, true
}

// What an error repeats of what somebody wrote as an address.
var (
	plainAddress   = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+){2}$`)
	plainAttribute = regexp.MustCompile(`^[A-Za-z0-9_.\[\]"/-]+$`)
)

// toForm is s as a marker has it, as far as it can be read.
func toForm(s string) string {
	parts := strings.SplitN(strings.TrimSpace(s), ".", 4)
	addr := strings.Join(parts[:min(3, len(parts))], ".")
	if !plainAddress.MatchString(addr) {
		return attributeForm
	}
	if len(parts) == 4 {
		if path, err := attrpath.Canonical(parts[3]); err == nil && plainAttribute.MatchString(path) {
			return addr + "." + strings.ReplaceAll(path, `"`, `\"`)
		}
	}
	return addr + ".<attribute>"
}

// refForm is how to write the reference that s was meant as.
func (c *markerCheck) refForm(s string) string {
	if full, ours := c.address(s); ours {
		s = full
	} else if strings.Count(s, ".") < 3 {
		s = ""
	}
	if stack, _, _ := strings.Cut(strings.TrimSpace(s), "."); stack != c.stack && toForm(s) != attributeForm {
		return crossForm(s)
	}
	return strings.Replace(RefForm, attributeForm, toForm(s), 1)
}

func crossForm(s string) string {
	return strings.Replace(CrossForm, attributeForm, toForm(s), 1)
}
