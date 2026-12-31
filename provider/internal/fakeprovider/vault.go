package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
	ctymsgpack "github.com/zclconf/go-cty/cty/msgpack"

	"github.com/ubiquex/ubiquex/internal/decimal"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// fake_vault (mode vault-v6, UBI-355) has a sensitive attribute of every
// kind that a schema can describe, and it answers a read as a real provider
// does. What its API returns comes from the API. What the API never returns
// is left as it is in the state the read was sent.
//
// The API is one JSON file for each name in FAKEPROVIDER_STATE_DIR, which
// this mode needs. A test can change a file to change the resource behind
// ubx's back. reads.jsonl there has the state that each read was sent.
//
//	FAKEPROVIDER_UNRETURNED   the attributes the API never returns: dot-paths
//	                          separated by commas, "password,many.token"
//	FAKEPROVIDER_ECHO         if set, a read that is sent more than the id and
//	                          name returns that, and does not ask the API
//	FAKEPROVIDER_MAKES_KEY    if set, the API makes an api_key for a resource
//	                          that was given none, and keeps the one it has
//	FAKEPROVIDER_ZONE         the zone the API gives a resource that was given
//	                          none and has none yet
//	FAKEPROVIDER_REFERENCES   if set, the API gives every resource an id that
//	                          none had before, and refuses what a real one
//	                          does: a value that is the id of a resource it no
//	                          longer has, a name in use, and to destroy a
//	                          resource whose id another one has as a value.
//	                          applies.jsonl has what it did, in order
//	FAKEPROVIDER_SETTINGS     its own settings, see ownSettings. What it is set up
//	                          with goes to FAKEPROVIDER_CONFIGURED
//	FAKEPROVIDER_APPLY_MODE   "fail" changes nothing and returns an error,
//	                          "fail-quoting" one that has both states in it,
//	                          "apply-then-fail" changes it and does too, and
//	                          "lying-destroy" says it destroyed and did not
type vaultServerV6 struct {
	tfplugin6.UnimplementedProviderServer
}

func attr(name, typ string, sensitive bool) *tfplugin6.Schema_Attribute {
	return &tfplugin6.Schema_Attribute{Name: name, Type: []byte(typ), Optional: true, Sensitive: sensitive}
}

func nestedAttr(name string, nesting tfplugin6.Schema_Object_NestingMode, attrs ...*tfplugin6.Schema_Attribute) *tfplugin6.Schema_Attribute {
	return &tfplugin6.Schema_Attribute{Name: name, Optional: true, NestedType: &tfplugin6.Schema_Object{Attributes: attrs, Nesting: nesting}}
}

func labelAndToken() []*tfplugin6.Schema_Attribute {
	return []*tfplugin6.Schema_Attribute{attr("label", `"string"`, false), attr("token", `"string"`, true)}
}

var vaultBlock = &tfplugin6.Schema_Block{
	Attributes: []*tfplugin6.Schema_Attribute{
		{Name: "id", Type: []byte(`"string"`), Computed: true},
		{Name: "name", Type: []byte(`"string"`), Required: true},
		attr("note", `"string"`, false),
		attr("skip_snapshot", `"bool"`, false),
		attr("password", `"string"`, true),
		{Name: "api_key", Type: []byte(`"string"`), Optional: true, Computed: true, Sensitive: true},
		{Name: "zone", Type: []byte(`"string"`), Optional: true, Computed: true},
		attr("settings", `["map","string"]`, false),
		attr("tags", `["map","string"]`, false),
		attr("groups", `["map",["map","string"]]`, false),
		attr("report", `["list",["object",{"title":"string","body":"string"}]]`, false),
		nestedAttr("one", tfplugin6.Schema_Object_SINGLE, labelAndToken()...),
		nestedAttr("many", tfplugin6.Schema_Object_LIST, labelAndToken()...),
		nestedAttr("some", tfplugin6.Schema_Object_SET, labelAndToken()...),
		nestedAttr("keyed", tfplugin6.Schema_Object_MAP, labelAndToken()...),
		nestedAttr("deep", tfplugin6.Schema_Object_SINGLE,
			attr("label", `"string"`, false),
			nestedAttr("parts", tfplugin6.Schema_Object_LIST, labelAndToken()...)),
		nestedAttr("hosts", tfplugin6.Schema_Object_LIST,
			attr("label", `"string"`, false),
			attr("tags", `["map","string"]`, false),
			nestedAttr("users", tfplugin6.Schema_Object_MAP, labelAndToken()...)),
	},
	BlockTypes: []*tfplugin6.Schema_NestedBlock{{
		TypeName: "login",
		Nesting:  tfplugin6.Schema_NestedBlock_LIST,
		Block:    &tfplugin6.Schema_Block{Attributes: labelAndToken()},
	}},
}

var vaultType = func() cty.Type {
	types := attrTypes(vaultBlock.Attributes)
	for _, b := range vaultBlock.BlockTypes {
		types[b.TypeName] = cty.List(cty.Object(attrTypes(b.Block.Attributes)))
	}
	return cty.Object(types)
}()

func attrTypes(attrs []*tfplugin6.Schema_Attribute) map[string]cty.Type {
	out := map[string]cty.Type{}
	for _, a := range attrs {
		if a.NestedType == nil {
			t, err := ctyjson.UnmarshalType(a.Type)
			if err != nil {
				panic(err)
			}
			out[a.Name] = t
			continue
		}
		t := cty.Object(attrTypes(a.NestedType.Attributes))
		switch a.NestedType.Nesting {
		case tfplugin6.Schema_Object_LIST:
			t = cty.List(t)
		case tfplugin6.Schema_Object_SET:
			t = cty.Set(t)
		case tfplugin6.Schema_Object_MAP:
			t = cty.Map(t)
		}
		out[a.Name] = t
	}
	return out
}

func (vaultServerV6) GetProviderSchema(context.Context, *tfplugin6.GetProviderSchema_Request) (*tfplugin6.GetProviderSchema_Response, error) {
	return &tfplugin6.GetProviderSchema_Response{
		Provider:        &tfplugin6.Schema{Block: &tfplugin6.Schema_Block{Attributes: ownSettings()}},
		ResourceSchemas: map[string]*tfplugin6.Schema{"fake_vault": {Version: 1, Block: vaultBlock}},
	}, nil
}

func (vaultServerV6) ConfigureProvider(ctx context.Context, req *tfplugin6.ConfigureProvider_Request) (*tfplugin6.ConfigureProvider_Response, error) {
	if settings := ownSettings(); settings != nil && configuredFile() != "" {
		return recordConfigured(ctx, req, settings)
	}
	return &tfplugin6.ConfigureProvider_Response{}, nil
}

func (vaultServerV6) ReadResource(_ context.Context, req *tfplugin6.ReadResource_Request) (*tfplugin6.ReadResource_Response, error) {
	sent, err := decodeVault(req.CurrentState.GetMsgpack())
	if err != nil {
		return nil, err
	}
	if err := logRead(sent); err != nil {
		return nil, err
	}
	if os.Getenv("FAKEPROVIDER_ECHO") != "" && known(sent) > 2 {
		return &tfplugin6.ReadResource_Response{NewState: req.CurrentState}, nil
	}
	name, _ := sent["name"].(string)
	if id, _ := sent["id"].(string); name == "" { // what a Terraform state file gives
		name = strings.TrimPrefix(id, "vault-")
	}
	held, err := vaultFile(name)
	if err != nil || held == nil {
		return &tfplugin6.ReadResource_Response{}, err
	}
	for _, path := range strings.Split(os.Getenv("FAKEPROVIDER_UNRETURNED"), ",") {
		if path != "" {
			asSent(held, sent, strings.Split(path, "."))
		}
	}
	out, err := encodeVault(held)
	return &tfplugin6.ReadResource_Response{NewState: out}, err
}

func (vaultServerV6) PlanResourceChange(_ context.Context, req *tfplugin6.PlanResourceChange_Request) (*tfplugin6.PlanResourceChange_Response, error) {
	return &tfplugin6.PlanResourceChange_Response{PlannedState: req.ProposedNewState, PlannedPrivate: []byte("fakeprovider-planned-private")}, nil
}

func (vaultServerV6) ApplyResourceChange(_ context.Context, req *tfplugin6.ApplyResourceChange_Request) (*tfplugin6.ApplyResourceChange_Response, error) {
	failed := &tfplugin6.ApplyResourceChange_Response{Diagnostics: []*tfplugin6.Diagnostic{{
		Severity: tfplugin6.Diagnostic_ERROR, Summary: "the request failed", Detail: "fakeprovider: nobody knows whether it went through"}}}
	applying.Lock()
	defer applying.Unlock()
	mode := os.Getenv("FAKEPROVIDER_APPLY_MODE")
	if mode == "fail" {
		return failed, nil
	}
	if mode == "fail-quoting" {
		prior, err := decodeVault(req.PriorState.GetMsgpack())
		if err != nil {
			return nil, err
		}
		planned, err := decodeVault(req.PlannedState.GetMsgpack())
		if err != nil {
			return nil, err
		}
		failed.Diagnostics[0].Detail = fmt.Sprintf("bad request: %v, was %v", planned, prior)
		return failed, nil
	}
	planned, err := decodeVault(req.PlannedState.GetMsgpack())
	if err != nil {
		return nil, err
	}
	if planned == nil {
		prior, err := decodeVault(req.PriorState.GetMsgpack())
		if err != nil {
			return nil, err
		}
		name, _ := prior["name"].(string)
		if refusal, err := checkReferences(prior, nil); err != nil || refusal != nil {
			return refusal, err
		}
		if mode != "lying-destroy" {
			if err := os.Remove(vaultPath(name)); err != nil {
				return nil, err
			}
		}
		if mode == "apply-then-fail" {
			return failed, nil
		}
		return &tfplugin6.ApplyResourceChange_Response{}, nil
	}
	if refusal, err := checkReferences(nil, planned); err != nil || refusal != nil {
		return refusal, err
	}
	if planned["id"] == nil {
		if planned["id"], err = vaultID(planned["name"]); err != nil {
			return nil, err
		}
	}
	if planned["api_key"] == nil && os.Getenv("FAKEPROVIDER_MAKES_KEY") != "" {
		held, err := vaultFile(fmt.Sprint(planned["name"]))
		if err != nil {
			return nil, err
		}
		if planned["api_key"] = held["api_key"]; planned["api_key"] == nil {
			planned["api_key"] = "Made-up-by-the-API"
		}
	}
	if zone := os.Getenv("FAKEPROVIDER_ZONE"); planned["zone"] == nil && zone != "" {
		planned["zone"] = zone
	}
	raw, err := json.Marshal(planned)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(vaultPath(fmt.Sprint(planned["name"])), raw, 0o644); err != nil {
		return nil, err
	}
	if mode == "apply-then-fail" {
		return failed, nil
	}
	out, err := encodeVault(planned)
	return &tfplugin6.ApplyResourceChange_Response{NewState: out}, err
}

// known is how many attributes of state have a value.
func known(state map[string]any) (n int) {
	for _, v := range state {
		if l, ok := v.([]any); v != nil && (!ok || len(l) > 0) {
			n++
		}
	}
	return n
}

func vaultPath(name string) string {
	return filepath.Join(fakeProviderStateDir(), url.PathEscape(name)+".json")
}

// vaultFile is what the API has under name, nil if nothing.
func vaultFile(name string) (map[string]any, error) {
	raw, err := os.ReadFile(vaultPath(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held map[string]any
	return held, decimal.Unmarshal(raw, &held)
}

func logRead(sent map[string]any) error {
	raw, err := json.Marshal(sent)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(fakeProviderStateDir(), "reads.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(raw, '\n'))
	return err
}

// asSent gives held, at path, the value that sent has there. An element of a
// list or a set goes with the one that has the same label.
func asSent(held, sent any, path []string) {
	switch h := held.(type) {
	case map[string]any:
		s, _ := sent.(map[string]any)
		if len(path) == 1 {
			h[path[0]] = s[path[0]]
			return
		}
		inner := h[path[0]]
		if keyed, ok := inner.(map[string]any); ok && (path[0] == "keyed" || path[0] == "users") {
			sentKeyed, _ := s[path[0]].(map[string]any)
			for k, el := range keyed {
				asSent(el, sentKeyed[k], path[1:])
			}
			return
		}
		asSent(inner, s[path[0]], path[1:])
	case []any:
		s, _ := sent.([]any)
		for _, el := range h {
			label := func(v any) any { m, _ := v.(map[string]any); return m["label"] }
			i := slices.IndexFunc(s, func(v any) bool { return reflect.DeepEqual(label(v), label(el)) })
			if i < 0 {
				asSent(el, nil, path)
				continue
			}
			asSent(el, s[i], path)
		}
	}
}

// decodeVault is a state as JSON values, with null for what is unknown. A
// null state is nil.
func decodeVault(raw []byte) (map[string]any, error) {
	v, err := ctymsgpack.Unmarshal(raw, vaultType)
	if err != nil {
		return nil, fmt.Errorf("fakeprovider: decode: %w", err)
	}
	if v.IsNull() {
		return nil, nil
	}
	v = cty.UnknownAsNull(v)
	b, err := ctyjson.Marshal(v, vaultType)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, decimal.Unmarshal(b, &out)
}

func encodeVault(state map[string]any) (*tfplugin6.DynamicValue, error) {
	b, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	v, err := ctyjson.Unmarshal(b, vaultType)
	if err != nil {
		return nil, err
	}
	raw, err := ctymsgpack.Marshal(v, vaultType)
	return &tfplugin6.DynamicValue{Msgpack: raw}, err
}

// madeIDs is every id the API gave out with FAKEPROVIDER_REFERENCES.
func madeIDs() ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(fakeProviderStateDir(), "ids"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return strings.Fields(string(raw)), err
}

func vaultID(name any) (string, error) {
	if os.Getenv("FAKEPROVIDER_REFERENCES") == "" {
		return fmt.Sprintf("vault-%v", name), nil
	}
	ids, err := madeIDs()
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("id-%03d", len(ids)+1)
	return id, appendLine("ids", id)
}

func appendLine(file, line string) error {
	f, err := os.OpenFile(filepath.Join(fakeProviderStateDir(), file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line + "\n")
	return err
}

// applying keeps one request from being checked while another is made.
var applying sync.Mutex

// checkReferences is what the API refuses with FAKEPROVIDER_REFERENCES: to
// destroy destroys, or to have a resource as planned.
func checkReferences(destroys, planned map[string]any) (*tfplugin6.ApplyResourceChange_Response, error) {
	if os.Getenv("FAKEPROVIDER_REFERENCES") == "" {
		return nil, nil
	}
	refuse := func(format string, args ...any) (*tfplugin6.ApplyResourceChange_Response, error) {
		return &tfplugin6.ApplyResourceChange_Response{Diagnostics: []*tfplugin6.Diagnostic{{
			Severity: tfplugin6.Diagnostic_ERROR, Summary: "the request was refused", Detail: "fakeprovider: " + fmt.Sprintf(format, args...)}}}, nil
	}
	made, err := madeIDs()
	if err != nil {
		return nil, err
	}
	held := map[string]map[string]any{} // by id
	files, err := filepath.Glob(filepath.Join(fakeProviderStateDir(), "*.json"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		name, err := url.PathUnescape(strings.TrimSuffix(filepath.Base(f), ".json"))
		if err != nil {
			return nil, err
		}
		v, err := vaultFile(name)
		if err != nil {
			return nil, err
		}
		held[fmt.Sprint(v["id"])] = v
	}
	if destroys != nil {
		for id, v := range held {
			if id != destroys["id"] && names(v, fmt.Sprint(destroys["id"])) {
				return refuse("%v is in use by %v", destroys["name"], v["name"])
			}
		}
		return nil, appendLine("applies.jsonl", fmt.Sprintf("destroy %v", destroys["name"]))
	}
	what := "modify"
	if planned["id"] == nil {
		what = "create"
		for _, v := range held {
			if v["name"] == planned["name"] {
				return refuse("the name %v is in use", v["name"])
			}
		}
	}
	for _, id := range made {
		if held[id] == nil && names(planned, id) {
			return refuse("there is no %s, which %v refers to", id, planned["name"])
		}
	}
	return nil, appendLine("applies.jsonl", fmt.Sprintf("%s %v", what, planned["name"]))
}

// names reports whether v refers to id, but for its own.
func names(v map[string]any, id string) bool {
	for k, el := range v {
		if raw, _ := json.Marshal(el); k != "id" && strings.Contains(string(raw), id) {
			return true
		}
	}
	return false
}
