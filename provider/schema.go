package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/attrplace"
	"github.com/ubiquex/ubiquex/provider/tfplugin5"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// Schemas is ubx's protocol-agnostic view of a provider's full schema dump,
// translated from whichever wire protocol (tfplugin5 or tfplugin6) the
// launched binary actually speaks.
type Schemas struct {
	Provider    *Schema
	Resources   map[string]*Schema
	DataSources map[string]*Schema
}

// Schema is one resource/data-source/provider schema.
type Schema struct {
	Version int64
	Block   Block
}

// Block is a schema block: flat attributes plus nested blocks (which are
// themselves blocks, recursively). Real provider config decoding treats
// nested blocks as ordinary object/collection-typed attributes of the
// enclosing object — see blockObjectType in ctyvalue.go — so ubx must
// model them, not just flatten to attributes; a provider like AWS rejects
// a config object with the wrong attribute count otherwise.
type Block struct {
	Attributes   []Attribute
	NestedBlocks []NestedBlock
	Description  string // the provider's own words, "" if it has none
}

// Attribute is one attribute of a schema block. Type is the raw ctyjson
// type spec (e.g. `"string"`, `["list","string"]`), as the provider sent it. It
// is byte-identical on the wire in both tfplugin5 and tfplugin6. An attribute
// that has a Nesting has none, because the provider sent its attributes
// instead: CtyType and TypeJSON make the type for whoever needs it.
//
// Description is the provider's own real, wire-carried prose (UBI-152) —
// present in both protocols' Schema_Attribute (proto field 3), but
// genuinely empty for many real providers (confirmed live: 0/15 non-empty
// for hashicorp/aws's aws_iam_role, 0/100 for hashicorp/azurerm's
// azurerm_storage_account) and genuinely populated for others (29/30 for
// hashicorp/google's google_compute_instance, 516/528 recursively for
// hashicorp/kubernetes's kubernetes_deployment_v1). Carried through
// verbatim, empty string when the real provider genuinely didn't set
// one — never a placeholder invented here.
type Attribute struct {
	Name        string
	Type        json.RawMessage
	Description string
	Required    bool
	Optional    bool
	Computed    bool
	Sensitive   bool

	// Nesting is what the attributes below are in: one object, or a list, a set
	// or a map of them. It is NestingInvalid for an attribute that has a Type.
	Nesting NestingMode

	// NestedAttributes is what this attribute's object has, or each object in it,
	// if the provider sent it as attributes (NestedType, which only protocol v6
	// has). A type says nothing about who sets a value or what it is for, so this
	// is the only place that does. All that a type says is in here as well.
	//
	// Equal ones share memory (reader), so nothing may write to one.
	NestedAttributes []Attribute
}

// NestingMode mirrors tfplugin's Schema.NestedBlock.NestingMode, unified
// across v5 and v6 (identical enum in both).
type NestingMode int

const (
	NestingInvalid NestingMode = iota
	NestingSingle
	NestingList
	NestingSet
	NestingMap
	NestingGroup
)

// NestedBlock is one nested block type within a Block. MaxItems is
// carried through from the wire (tfplugin's own Schema.NestedBlock.max_items
// -- unlike the newer plugin-framework Schema.Object.max_items, which the
// tfplugin6 proto itself documents as "never used in the protocol, and
// have no effect on validation," the classic NestedBlock field is real,
// SDKv2-era metadata, confirmed live against the real hashicorp/aws
// provider). 0 means "not declared" (no real limit, or a provider that
// never bothered setting it -- confirmed live, UBI-63 session 2: this
// same resource's own aws_ecr_repository.encryption_configuration
// reports max_items=0 despite AWS's own real API only ever allowing one,
// so "not declared" genuinely happens even for a conventionally
// single-instance block) -- never treated as "exactly zero items
// allowed." Retained as real, informational schema metadata even though
// ctyvalue.go's own bare-object-acceptance no longer branches on it
// (see encodeNestedBlockValue's own doc comment for why: a bare object
// is unconditionally valid shorthand for one instance regardless of
// MaxItems, not just when MaxItems==1).
type NestedBlock struct {
	TypeName string
	Nesting  NestingMode
	Block    Block
	MaxItems int64
}

// Place is what s says about the place at path, which has the index of a list
// element or the key of a map as a segment. It satisfies attrplace.Placer.
func (s *Schema) Place(path string) attrplace.Place {
	if s == nil {
		return attrplace.Place{}
	}
	keys, err := attrpath.Split(path)
	if err != nil {
		return attrplace.Place{}
	}
	var at attrplace.Place
	in := level{attrs: s.Block.Attributes, blocks: s.Block.NestedBlocks} // what the schema names here
	named, nesting := true, NestingInvalid                               // nesting is what is around it, if that comes first
	ty := cty.NilType                                                    // of a value that the schema has only a type for
	for _, k := range keys {
		if !named {
			at.Named, at.Many, at.Set = false, false, false
			switch {
			case ty == cty.NilType:
			case ty.IsListType(), ty.IsSetType(), ty.IsMapType():
				ty = ty.ElementType()
			case ty.IsObjectType() && ty.HasAttribute(k):
				ty = ty.AttributeType(k)
			default:
				ty = cty.NilType
			}
			if ty != cty.NilType {
				at.Many, at.Set = ty.IsListType() || ty.IsSetType(), ty.IsSetType()
			}
			continue
		}
		if nesting == NestingMap || (nesting == NestingList || nesting == NestingSet) && isIndex(k) {
			nesting = NestingInvalid
			at.Named, at.Many, at.Set = false, false, false
			continue
		}
		nesting = NestingInvalid // one block can stand without the list around it
		if i := slices.IndexFunc(in.attrs, func(a Attribute) bool { return a.Name == k }); i >= 0 {
			a := in.attrs[i]
			at = attrplace.Place{Named: true, Computed: a.Computed, Required: a.Required, Owned: at.Owned || a.Computed && !a.Optional && !a.Required}
			if nesting = a.Nesting; nesting == NestingInvalid {
				named = false
				if ty, err = a.CtyType(); err != nil {
					ty = cty.NilType
				}
				at.Many, at.Set = ty != cty.NilType && (ty.IsListType() || ty.IsSetType()), ty != cty.NilType && ty.IsSetType()
				continue
			}
			in = level{attrs: a.NestedAttributes}
		} else if i := slices.IndexFunc(in.blocks, func(nb NestedBlock) bool { return nb.TypeName == k }); i >= 0 {
			nb := in.blocks[i]
			at = attrplace.Place{Named: true, Owned: at.Owned}
			nesting, in = nb.Nesting, level{attrs: nb.Block.Attributes, blocks: nb.Block.NestedBlocks}
		} else {
			return attrplace.Place{}
		}
		at.Many, at.Set = nesting == NestingList || nesting == NestingSet, nesting == NestingSet
	}
	return at
}

func isIndex(k string) bool {
	_, err := strconv.Atoi(k)
	return err == nil
}

// IsComputedAt reports whether the provider can decide the value at path, or of
// an attribute that path is in. path is an attribute's path in a resource's state, with
// the index of a list element or the key of a map as a segment.
func (s *Schema) IsComputedAt(path string) bool {
	if s == nil {
		return false
	}
	l := level{attrs: s.Block.Attributes, blocks: s.Block.NestedBlocks}
	computed, isKey := false, false
	keys, err := attrpath.Split(path)
	if err != nil {
		return false
	}
	for _, seg := range keys {
		if isKey {
			isKey = false
			continue
		}
		at := slices.IndexFunc(l.attrs, func(a Attribute) bool { return a.Name == seg })
		if at < 0 && !slices.ContainsFunc(l.blocks, func(nb NestedBlock) bool { return nb.TypeName == seg }) {
			continue // an index, or inside a value that has no schema of its own
		}
		if at >= 0 {
			computed = computed || l.attrs[at].Computed
		}
		l, _, isKey = l.at(seg)
	}
	return computed
}

// CanLack reports whether a resource can be without the attribute at path, because that
// or what it is in is optional and the provider puts nothing there itself.
func (s *Schema) CanLack(path string) bool {
	keys, err := attrpath.Split(path)
	if s == nil || err != nil {
		return false
	}
	attrs := s.Block.Attributes
	for _, k := range keys {
		i := slices.IndexFunc(attrs, func(a Attribute) bool { return a.Name == k })
		if i < 0 {
			return false
		}
		if a := attrs[i]; a.Optional && !a.Computed && !a.Required {
			return true
		}
		attrs = attrs[i].NestedAttributes
	}
	return false
}

// TakesKey reports whether what is at path can be an object with key in it. It
// is false only where the schema rules that out: in an attribute that takes a
// string, for example, or a block that has no such attribute. path is what
// IsComputedAt takes.
func (s *Schema) TakesKey(path, key string) bool {
	at, ok := s.typeAt(path)
	if !ok {
		return true
	}
	if at.IsListType() || at.IsSetType() {
		at = at.ElementType()
	}
	return !at.IsPrimitiveType() && (!at.IsObjectType() || at.HasAttribute(key))
}

// IsText reports whether what is at path is a text, a number or a boolean. It is
// true if the schema does not say.
func (s *Schema) IsText(path string) bool {
	at, ok := s.typeAt(path)
	return !ok || at.IsPrimitiveType() || at == cty.DynamicPseudoType
}

// typeAt is the type of what is at path, as IsComputedAt takes it. ok is false if the
// schema does not say.
func (s *Schema) typeAt(path string) (at cty.Type, ok bool) {
	if s == nil {
		return at, false
	}
	at, err := blockObjectType(s.Block)
	if err != nil {
		return at, false
	}
	var keys []string
	if path != "" {
		if keys, err = attrpath.Split(path); err != nil {
			return at, false
		}
	}
	for _, k := range keys {
		if at.IsListType() || at.IsSetType() {
			at = at.ElementType()
			if _, err := strconv.Atoi(k); err == nil {
				continue
			}
			// One block can stand without the list around it.
		}
		switch {
		case at.IsMapType():
			at = at.ElementType()
		case at.IsObjectType() && at.HasAttribute(k):
			at = at.AttributeType(k)
		default:
			return at, false
		}
	}
	return at, true
}

// CtyType is the type of a's value.
func (a Attribute) CtyType() (cty.Type, error) {
	if a.Nesting == NestingInvalid {
		ty, err := ctyjson.UnmarshalType(a.Type)
		if err != nil {
			return cty.NilType, fmt.Errorf("parse type: %w", err)
		}
		return ty, nil
	}
	atys := make(map[string]cty.Type, len(a.NestedAttributes))
	for _, in := range a.NestedAttributes {
		ty, err := in.CtyType()
		if err != nil {
			return cty.NilType, fmt.Errorf("nested attribute %q: %w", in.Name, err)
		}
		atys[in.Name] = ty
	}
	obj := cty.Object(atys)
	switch a.Nesting {
	case NestingList:
		return cty.List(obj), nil
	case NestingSet:
		return cty.Set(obj), nil
	case NestingMap:
		return cty.Map(obj), nil
	}
	return obj, nil
}

// TypeJSON is the type of a's value as ctyjson has it. For an attribute with
// attributes in it that is as long as everything below it, so it is made when
// somebody asks and never for a whole schema.
func (a Attribute) TypeJSON() (json.RawMessage, error) {
	if a.Nesting == NestingInvalid {
		return a.Type, nil
	}
	return a.appendType(nil, map[string][]byte{})
}

// appendType is b with a's type behind it, byte for byte what ctyjson.MarshalType
// makes of CtyType. That one goes through all below an attribute again for each
// attribute around it. leaves is the types without attributes that were written
// before.
func (a Attribute) appendType(b []byte, leaves map[string][]byte) ([]byte, error) {
	if a.Nesting == NestingInvalid {
		leaf, ok := leaves[string(a.Type)]
		if !ok {
			ty, err := a.CtyType()
			if err != nil {
				return nil, err
			}
			if leaf, err = ctyjson.MarshalType(ty); err != nil {
				return nil, err
			}
			leaves[string(a.Type)] = leaf
		}
		return append(b, leaf...), nil
	}
	around := map[NestingMode]string{NestingList: `["list",`, NestingSet: `["set",`, NestingMap: `["map",`}[a.Nesting]
	b = append(b, around...)
	b = append(b, `["object",{`...)
	in := make(map[string]Attribute, len(a.NestedAttributes))
	for _, n := range a.NestedAttributes {
		in[cty.NormalizeString(n.Name)] = n
	}
	for i, name := range slices.Sorted(maps.Keys(in)) {
		if i > 0 {
			b = append(b, ',')
		}
		key, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		b = append(append(b, key...), ':')
		if b, err = in[name].appendType(b, leaves); err != nil {
			return nil, fmt.Errorf("nested attribute %q: %w", name, err)
		}
	}
	b = append(b, `}]`...)
	if around != "" {
		b = append(b, ']')
	}
	return b, nil
}

// reader makes ubx's schemas out of a provider's answer. It looks at each
// attribute of the answer once.
type reader struct {
	types map[string]json.RawMessage // the types that it has read and found good

	// nested is what is in the attributes that it has read, by what all of them
	// say (key). A schema can have the same object in it in thousands of places,
	// and here it is one.
	nested map[string][]Attribute
	key    []byte
}

func newReader() *reader {
	return &reader{types: map[string]json.RawMessage{}, nested: map[string][]Attribute{}}
}

func (r *reader) schema(s *tfplugin6.Schema) (*Schema, error) {
	if s == nil {
		return nil, nil
	}
	block, err := r.block(s.Block)
	if err != nil {
		return nil, err
	}
	return &Schema{Version: s.Version, Block: block}, nil
}

func (r *reader) block(b *tfplugin6.Schema_Block) (Block, error) {
	if b == nil {
		return Block{}, nil
	}
	out := Block{Description: b.Description}
	for _, a := range b.Attributes {
		at, err := r.attribute(a)
		if err != nil {
			return Block{}, fmt.Errorf("attribute %q: %w", a.Name, err)
		}
		out.Attributes = append(out.Attributes, at)
	}
	for _, nb := range b.BlockTypes {
		nested, err := r.block(nb.Block)
		if err != nil {
			return Block{}, fmt.Errorf("block %q: %w", nb.TypeName, err)
		}
		out.NestedBlocks = append(out.NestedBlocks, NestedBlock{
			TypeName: nb.TypeName,
			Nesting:  nestingModeFromV6(nb.Nesting),
			Block:    nested,
			MaxItems: nb.MaxItems,
		})
	}
	return out, nil
}

// attribute is a with everything below it. a has a Type or a NestedType, never
// both.
func (r *reader) attribute(a *tfplugin6.Schema_Attribute) (Attribute, error) {
	out := Attribute{
		Name:        a.Name,
		Type:        json.RawMessage(a.Type),
		Description: a.Description,
		Required:    a.Required,
		Optional:    a.Optional,
		Computed:    a.Computed,
		Sensitive:   a.Sensitive,
	}
	if a.NestedType == nil {
		return out, nil
	}
	out.Type = nil
	switch a.NestedType.Nesting {
	case tfplugin6.Schema_Object_LIST:
		out.Nesting = NestingList
	case tfplugin6.Schema_Object_SET:
		out.Nesting = NestingSet
	case tfplugin6.Schema_Object_MAP:
		out.Nesting = NestingMap
	default: // SINGLE, or one that ubx doesn't know: a bare object
		out.Nesting = NestingSingle
	}
	out.NestedAttributes = make([]Attribute, 0, len(a.NestedType.Attributes))
	for _, in := range a.NestedType.Attributes {
		nested, err := r.attribute(in)
		if err == nil && in.NestedType == nil {
			nested.Type, err = r.goodType(in.Type)
		}
		if err != nil {
			return Attribute{}, fmt.Errorf("nested attribute %q: %w", in.Name, err)
		}
		out.NestedAttributes = append(out.NestedAttributes, nested)
	}
	out.NestedAttributes = r.once(out.NestedAttributes)
	return out, nil
}

// once is attrs, or what it has already that is equal. What is in attrs has been
// through it, so two of them are equal below if they are the same slice there.
func (r *reader) once(attrs []Attribute) []Attribute {
	k := r.key[:0]
	for _, a := range attrs {
		for _, text := range []string{a.Name, a.Description, string(a.Type)} {
			k = strconv.AppendInt(k, int64(len(text)), 10)
			k = append(append(k, ' '), text...)
		}
		for _, is := range []bool{a.Required, a.Optional, a.Computed, a.Sensitive} {
			k = strconv.AppendBool(k, is)
		}
		k = strconv.AppendInt(k, int64(a.Nesting), 10)
		k = append(k, ' ')
		k = strconv.AppendUint(k, uint64(reflect.ValueOf(a.NestedAttributes).Pointer()), 16)
		k = append(k, ',')
	}
	r.key = k
	if known, ok := r.nested[string(k)]; ok {
		return known
	}
	r.nested[string(k)] = attrs
	return attrs
}

// goodType is raw, if it is a type. There are few different ones in a schema, so
// each is parsed once and kept once.
func (r *reader) goodType(raw []byte) (json.RawMessage, error) {
	if known, ok := r.types[string(raw)]; ok {
		return known, nil
	}
	if _, err := ctyjson.UnmarshalType(raw); err != nil {
		return nil, fmt.Errorf("parse type: %w", err)
	}
	r.types[string(raw)] = raw
	return raw, nil
}

func nestingModeFromV6(m tfplugin6.Schema_NestedBlock_NestingMode) NestingMode {
	switch m {
	case tfplugin6.Schema_NestedBlock_SINGLE:
		return NestingSingle
	case tfplugin6.Schema_NestedBlock_LIST:
		return NestingList
	case tfplugin6.Schema_NestedBlock_SET:
		return NestingSet
	case tfplugin6.Schema_NestedBlock_MAP:
		return NestingMap
	case tfplugin6.Schema_NestedBlock_GROUP:
		return NestingGroup
	default:
		return NestingInvalid
	}
}

func (r *reader) schemas(m map[string]*tfplugin6.Schema) (map[string]*Schema, error) {
	if m == nil {
		return nil, nil
	}
	out := make(map[string]*Schema, len(m))
	for k, v := range m {
		schema, err := r.schema(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[k] = schema
	}
	return out, nil
}

func schemaFromV5(s *tfplugin5.Schema) *Schema {
	if s == nil {
		return nil
	}
	return &Schema{Version: s.Version, Block: blockFromV5(s.Block)}
}

func blockFromV5(b *tfplugin5.Schema_Block) Block {
	if b == nil {
		return Block{}
	}
	out := Block{Description: b.Description}
	for _, a := range b.Attributes {
		out.Attributes = append(out.Attributes, Attribute{
			Name:        a.Name,
			Type:        json.RawMessage(a.Type),
			Description: a.Description,
			Required:    a.Required,
			Optional:    a.Optional,
			Computed:    a.Computed,
			Sensitive:   a.Sensitive,
		})
	}
	for _, nb := range b.BlockTypes {
		out.NestedBlocks = append(out.NestedBlocks, NestedBlock{
			TypeName: nb.TypeName,
			Nesting:  nestingModeFromV5(nb.Nesting),
			Block:    blockFromV5(nb.Block),
			MaxItems: nb.MaxItems,
		})
	}
	return out
}

func nestingModeFromV5(m tfplugin5.Schema_NestedBlock_NestingMode) NestingMode {
	switch m {
	case tfplugin5.Schema_NestedBlock_SINGLE:
		return NestingSingle
	case tfplugin5.Schema_NestedBlock_LIST:
		return NestingList
	case tfplugin5.Schema_NestedBlock_SET:
		return NestingSet
	case tfplugin5.Schema_NestedBlock_MAP:
		return NestingMap
	case tfplugin5.Schema_NestedBlock_GROUP:
		return NestingGroup
	default:
		return NestingInvalid
	}
}

func schemaMapFromV5(m map[string]*tfplugin5.Schema) map[string]*Schema {
	if m == nil {
		return nil
	}
	out := make(map[string]*Schema, len(m))
	for k, v := range m {
		out[k] = schemaFromV5(v)
	}
	return out
}
