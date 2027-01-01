package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// UBI-374. What each wrong form is refused with is in core/resolver
// (TestResolve_MalformedMarkers).

const rightRef = `{"$ref": {"to": "payments.fake_widget.main-vpc.id"}}`

// tagWithRef is the change that an agent made in the real run of UBI-319: a tag
// of a new resource has the id of another one. That run had the stack in it as well,
// which is a reference now (UBI-431).
func tagWithRef() obj {
	return obj{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "intent": obj{"summary": "add app"}, "resources": []any{
		obj{"type": "fake_widget", "name": "main-vpc", "op": "create", "config": obj{"name": "main-vpc"}},
		obj{"type": "fake_widget", "name": "app", "op": "create", "config": obj{"name": "app", "tags": obj{"vpc": obj{"$ref": "fake_widget.main-vpc.id"}}}},
	}}
}

// TestPlan_MalformedReference: plan refuses it before there is anything to
// approve, and what the error says to write is planned.
func TestPlan_MalformedReference(t *testing.T) {
	h := newChangeHarness(t)
	c := tagWithRef()
	saysAll(t, "the refusal", planError(t, h, c), []string{"payments.fake_widget.app: tags.vpc: ", "Write " + rightRef})

	// All of them at once. "main-vpc" is no address, but a tag is a string, so
	// it can't be anything else than a reference.
	two := tagWithRef()
	two["resources"].([]any)[0].(obj)["config"].(obj)["tags"] = obj{"app": obj{"$ref": "main-vpc"}, "next": obj{"$computed": obj{"from": "payments.fake_widget.app.id"}}}
	saysAll(t, "the refusal of three", planError(t, h, two), []string{"payments.fake_widget.app: tags.vpc: ", "payments.fake_widget.main-vpc: tags.app: ", "payments.fake_widget.main-vpc: tags.next: "})

	var right obj
	if err := json.Unmarshal([]byte(rightRef), &right); err != nil {
		t.Fatal(err)
	}
	c["resources"].([]any)[1].(obj)["config"].(obj)["tags"].(obj)["vpc"] = right
	h.approve(t, h.plan(t, c).ApprovalURL)
}

// TestCLI_RefusesMalformedReferences: so does every command that plans what
// somebody wrote, also in an SDK program.
func TestCLI_RefusesMalformedReferences(t *testing.T) {
	program, err := filepath.Abs("testdata/sdk_resolve/malformed_ref_widget.ts")
	if err != nil {
		t.Fatal(err)
	}
	written, err := json.Marshal(tagWithRef())
	if err != nil {
		t.Fatal(err)
	}
	intent := filepath.Join(t.TempDir(), "intent.json")
	writeFile(t, intent, string(written))
	refused := func(t *testing.T, root, name string, args ...string) {
		t.Helper()
		before := snapshot(t, root)
		out, err := runUbx(t, nil, args...)
		requireExitCode(t, err, 2, out)
		saysAll(t, "ubx "+args[0], err.Error(), []string{": tags.vpc: ", `Write {"$ref": {"to": "payments.fake_widget.` + name + `.id"}}`})
		if !maps.Equal(before, snapshot(t, root)) {
			t.Errorf("ubx %s left something on disk", args[0])
		}
	}
	for _, cmd := range []string{"plan", "resolve"} {
		t.Run(cmd, func(t *testing.T) {
			root, _ := servedFixtureStack(t)
			refused(t, root, "main-vpc", cmd, intent, "--ledger", root)
		})
		t.Run(cmd+", SDK program", func(t *testing.T) {
			requireDeno(t)
			root, _ := servedFixtureStack(t)
			refused(t, root, "main", cmd, program, "--ledger", root)
		})
	}
	t.Run("promote", func(t *testing.T) {
		requireDeno(t)
		root, _ := servedFixtureStack(t)
		source := t.TempDir()
		b, err := os.ReadFile(program)
		if err != nil {
			t.Fatal(err)
		}
		id := appendAcceptedProposal(t, source, "payments", []core.IntentSource{{Kind: "document", Ref: program, ContentHash: fmt.Sprintf("sha256:%x", sha256.Sum256(b))}}).ID
		refused(t, root, "main", "promote", id, "--from", source, "--to", root)
	})
}

// TestPlan_DocumentsWithRefs: the $ref of an OpenAPI or JSON Schema document
// gets to the provider as it was written, in a JSON string and in a map, and
// next to a reference of ubx's.
func TestPlan_DocumentsWithRefs(t *testing.T) {
	h := vaultStack(t)
	const openapi = `{"openapi":"3.1.0", "paths":{"/pet":{"$ref":"paths.yaml#/pet"}}, "components":{"schemas":{"Pet":{"properties":{"id":{"type":"integer","maximum":12345678901234567890},"owner":{"$ref":"#/components/schemas/Owner","description":"<b> & c"}}}}}}`
	const schema = `{"$defs":{"a":{"$ref":"payments.v1.Pet.schema.json"},"b":{"$ref":"https://example.com/pet.json"}},"properties":{"$ref":{"type":"string"}}}`
	inMap := obj{"body": obj{"$ref": "#/components/schemas/Pet"}, "other": obj{"$ref": "./pet.yaml", "description": "a pet"}}
	mixed := `{"id":{"$ref":{"to":"payments.fake_vault.a.id"}},"n":12345678901234567890,"body":{"$ref":"#/components/schemas/Pet"}}`
	vaultApplied(t, h, change("documents", vaultAs("a", "create", obj{"note": openapi}),
		vault("create", obj{"note": schema, "groups": inMap, "tags": obj{"policy": mixed, "body": openapi}})))

	if got := inAPIAs(t, "a")["note"]; got != openapi {
		t.Errorf("the OpenAPI document is\n%s", got)
	}
	b := inAPI(t)
	if b["note"] != schema || !reflect.DeepEqual(b["groups"], inMap) {
		t.Errorf("the JSON Schema is\n%s\nand the map is\n%v", b["note"], b["groups"])
	}
	want := `{"body":{"$ref":"#/components/schemas/Pet"},"id":"` + idOf(t, "a") + `","n":12345678901234567890}`
	if tags := b["tags"].(obj); tags["body"] != openapi || tags["policy"] != want {
		t.Errorf("the tags are\n%s\n%s, want\n%s", tags["body"], tags["policy"], want)
	}
}

// TestPlan_ShortReference: {"$ref": "<attribute>"} is the same change as the long form.
// The plan, the page and the provider have nothing of it, and what is there already is
// its value.
func TestPlan_ShortReference(t *testing.T) {
	h := referenceStack(t)
	short := func(attr string) obj { return obj{"$ref": "payments.fake_vault." + attr} }
	with := func(from func(string) obj) planJSON {
		policy, err := json.Marshal(obj{"Resource": []any{from("a.id"), "*"}, "body": obj{"$ref": "#/components/schemas/Pet"}})
		if err != nil {
			t.Fatal(err)
		}
		return h.plan(t, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": from("a.id"), "zone": join("zone-of/", from("a.id")),
			"tags": obj{"policy": string(policy)}, "many": []any{obj{"label": from("a.id")}}, "groups": obj{"g": obj{"owner": from("a.name")}}})))
	}
	body := func(p planJSON) string {
		_, rest, _ := strings.Cut(p.Render, "== CREATE")
		rest, _, _ = strings.Cut(rest, "resolution.resolved_at")
		return rest
	}
	want, p := with(from), with(short)
	if body(p) != body(want) || !strings.Contains(body(p), "config.note = <payments.fake_vault.a.id, known after that is applied>") {
		t.Errorf("the page of the short form is\n%s\nand of the long one\n%s", p.Render, want.Render)
	}
	h.approveAll(t, p)
	h.apply(t, p.ProposalHash)
	id, b := idOf(t, "a"), inAPI(t)
	policy := `{"Resource":["` + id + `","*"],"body":{"$ref":"#/components/schemas/Pet"}}`
	if b["note"] != id || b["zone"] != "zone-of/"+id || b["tags"].(obj)["policy"] != policy || b["many"].([]any)[0].(obj)["label"] != id || b["groups"].(obj)["g"].(obj)["owner"] != "vault-a" {
		t.Errorf("the provider has %v", b)
	}

	// What is there already, and what nothing of the stack is.
	p = h.plan(t, change("another", vaultAs("c", "create", obj{"note": short("a.id")})))
	saysAll(t, "the page", p.Render, []string{`config.note = "` + id + `"`, "payments.fake_vault.a.id"})
	for _, attr := range []string{"nothing.id", "a.nothing"} {
		saysAll(t, "the refusal", planError(t, h, change("another", vaultAs("c", "create", obj{"note": short(attr)}))),
			[]string{"payments.fake_vault.c: note: ", `Write {"$ref": {"to": "payments.fake_vault.` + attr + `"}}`})
	}
}

// TestPlan_ExamplesOfReferences: the examples of $ref, $cross and $join in plan's
// description are planned, with what the tools return in them.
func TestPlan_ExamplesOfReferences(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	h := newChangeHarnessForRoots(t, payments, billingStack(t))
	rest := strings.Replace(toolDescription(t, h.session, "plan"), resolver.JoinForm, "", 1)
	examples := regexp.MustCompile(`\{"\$(?:ref|cross|join)": [\[{][^{}]*\}\}`).FindAllString(rest, -1)
	if !slices.Equal(examples, []string{resolver.RefForm, crossExample}) || rest == toolDescription(t, h.session, "plan") {
		t.Fatalf("plan's description has to give each form once, and has %q", examples)
	}
	examples = append(examples, strings.ReplaceAll(resolver.JoinForm, "<text>", "a text"))
	var listed stacksJSON
	callToolJSON(t, h.session, "stacks", obj{}, &listed)
	resources := []any{}
	for i, example := range examples {
		// Of billing for the $cross, and of payments itself for the others.
		at := slices.IndexFunc(listed.Stacks, func(s stackEntryJSON) bool { return s.Name == []string{"payments", "billing", "payments"}[i] })
		filled := strings.NewReplacer("<ledger>", listed.Stacks[at].Ledger, "<stack>.<type>.<name>", listed.Stacks[at].Resources[0], "<attribute>", "name").Replace(example)
		var marker obj
		if err := json.Unmarshal([]byte(filled), &marker); err != nil || strings.Contains(filled, "<") {
			t.Fatalf("%v: %s", err, filled)
		}
		resources = append(resources, obj{"type": "fake_widget", "name": fmt.Sprint("new", i), "op": "create", "config": obj{"name": marker}})
	}
	h.approve(t, h.plan(t, change("both", resources...)).ApprovalURL)
}

// TestMalformedRefs_Restore: a provider can hold a value that looks like one, and
// adopting the resource records it. A restore puts it back. It takes it from the
// ledger, so there is nobody who meant anything else.
func TestMalformedRefs_Restore(t *testing.T) {
	h := vaultStack(t)
	groups, note := obj{"ref": obj{"$ref": "payments.fake_vault.a.id"}, "cross": obj{"$cross": "network.fake_vault.a.id"}}, `{"Resource":{"$ref":"payments.fake_vault.a.id"}}`
	vaultApplied(t, h, change("add a and b", vaultAs("a", "create", nil), vault("create", obj{"note": "one"})))
	setInAPI(t, "groups", groups)
	setInAPI(t, "note", note)
	then := accepted(t, h, scanProposal(t, h))
	vaultApplied(t, h, change("none of them", vault("modify", obj{"note": "two", "groups": obj{}})))
	h.restored(t, then)
	b := inAPI(t)
	if !reflect.DeepEqual(b["groups"], groups) || b["note"] != note {
		t.Errorf("groups is %v, and note %v", b["groups"], b["note"])
	}
	// In a change that somebody writes, both $ref are references, and the $cross is refused.
	msg := planError(t, h, change("by hand", vault("modify", obj{"note": note, "groups": groups})))
	if strings.Count(msg, "malformed reference") != 1 || !strings.Contains(msg, "groups.cross: ") {
		t.Errorf("the refusal: %s", msg)
	}
}
