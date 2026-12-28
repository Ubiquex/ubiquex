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
// of a new resource has the id of another one.
func tagWithRef() obj {
	return obj{"schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments", "intent": obj{"summary": "add app"}, "resources": []any{
		obj{"type": "fake_widget", "name": "main-vpc", "op": "create", "config": obj{"name": "main-vpc"}},
		obj{"type": "fake_widget", "name": "app", "op": "create", "config": obj{"name": "app", "tags": obj{"vpc": obj{"$ref": "payments.fake_widget.main-vpc.id"}}}},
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
		withConfigSearchDir(t, root)
		before := snapshot(t, root)
		out, err := runUbx(t, nil, append(args, "--provider", fakeProviderBinary)...)
		requireExitCode(t, err, 2, out)
		saysAll(t, "ubx "+args[0], err.Error(), []string{": tags.vpc: ", `Write {"$ref": {"to": "payments.fake_widget.` + name + `.id"}}`})
		if !maps.Equal(before, snapshot(t, root)) {
			t.Errorf("ubx %s left something on disk", args[0])
		}
	}
	for _, cmd := range []string{"plan", "resolve"} {
		t.Run(cmd, func(t *testing.T) {
			root, _ := servedFixtureStack(t)
			refused(t, root, "main-vpc", cmd, intent, "--ledger-dir", root)
		})
		t.Run(cmd+", SDK program", func(t *testing.T) {
			requireDeno(t)
			root, _ := servedFixtureStack(t)
			refused(t, root, "main", cmd, program, "--ledger-dir", root)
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
		refused(t, root, "main", "promote", id, "--ledger-dir", source, "--to", root)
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

// TestPlan_ExamplesOfReferences: the examples of $ref and $cross in plan's
// description are planned, with what the tools return in them.
func TestPlan_ExamplesOfReferences(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	h := newChangeHarnessForRoots(t, payments, billingStack(t))
	examples := regexp.MustCompile(`\{"\$(?:ref|cross)": \{[^{}]*\}\}`).FindAllString(toolDescription(t, h.session, "plan"), -1)
	if !slices.Equal(examples, []string{resolver.RefForm, crossExample}) {
		t.Fatalf("plan's description has to give each form once, and has %q", examples)
	}
	var listed stacksJSON
	callToolJSON(t, h.session, "stacks", obj{}, &listed)
	resources := []any{}
	for i, example := range examples {
		// Of payments itself for the $ref, and of billing for the $cross.
		at := slices.IndexFunc(listed.Stacks, func(s stackEntryJSON) bool { return s.Name == []string{"payments", "billing"}[i] })
		filled := strings.NewReplacer("<ledger>", listed.Stacks[at].Ledger, "<stack>.<type>.<name>", listed.Stacks[at].Resources[0], "<attribute>", "name").Replace(example)
		var marker obj
		if err := json.Unmarshal([]byte(filled), &marker); err != nil || strings.Contains(filled, "<") {
			t.Fatalf("%v: %s", err, filled)
		}
		resources = append(resources, obj{"type": "fake_widget", "name": fmt.Sprint("new", i), "op": "create", "config": obj{"name": marker}})
	}
	h.approve(t, h.plan(t, change("both", resources...)).ApprovalURL)
}

// testdata/ledger_malformed_refs was written by the last ubx that planned a
// malformed reference as a value, with the fake provider. a and b are created,
// and b has several: a $ref and a $cross with the address as a string, a
// $computed like that, and a $ref in a JSON string. Then b is changed and has
// none. api is what the provider had after that.
const (
	malformedCreate = "3e061d4d942c669521d4a136a9fe8d707425f2d2ae95c142a2eba1c51975d6b8"
	malformedModify = "6292dfd33624c271298a540875db92d314c97ab308f764a6037827987036b11b"
)

func malformedRefsStack(t *testing.T) *changeHarness {
	t.Helper()
	h := vaultStack(t)
	for path, content := range snapshot(t, filepath.Join("testdata", "ledger_malformed_refs")) {
		to := filepath.Join(h.root, path)
		if file, is := strings.CutPrefix(filepath.ToSlash(path), "api/"); is {
			to = filepath.Join(os.Getenv("FAKEPROVIDER_STATE_DIR"), file)
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, to, content)
	}
	withConfigSearchDir(t, h.root)
	return newChangeHarnessFor(t, h.root, vaultAddr)
}

// TestMalformedRefs_LedgersStillRead: over MCP and in the CLI, and the ledger
// verifies.
func TestMalformedRefs_LedgersStillRead(t *testing.T) {
	h := malformedRefsStack(t)
	before := snapshot(t, h.root)

	var ids []string
	for _, e := range h.history(t, obj{}).Entries {
		if e.Outcome != outcomeApplied {
			t.Errorf("%s: %+v", e.ID, e)
		}
		ids = append(ids, e.ID)
	}
	if !slices.Equal(ids, []string{malformedModify, malformedCreate}) {
		t.Errorf("history: %v", ids)
	}
	if rec := h.why(t, obj{"subject": malformedCreate}).Records[0]; len(rec.Changes) != 2 {
		t.Errorf("why: %+v", rec)
	}
	var held stateJSON
	callToolJSON(t, h.session, "state", obj{"stack": "payments", "address": vaultAddr}, &held)
	saysAll(t, "ubx why", ubx(t, "why", malformedCreate[:12], "--ledger-dir", h.root), []string{`"payments.fake_vault.a.id"`, `"network.fake_vault.a.id"`})
	saysAll(t, "ubx verify", ubx(t, "verify", "--ledger-dir", h.root), []string{"2 proposal(s) checked", "chain: intact"})

	if diff := changed(before, snapshot(t, h.root)); len(diff) > 0 {
		t.Errorf("reading it changed %q", diff)
	}
}

// TestMalformedRefs_Restore: a restore to when b had them puts back what b had.
// It takes them from the ledger, so there is nobody who meant anything else.
func TestMalformedRefs_Restore(t *testing.T) {
	h := malformedRefsStack(t)
	h.restored(t, malformedCreate)
	b := inAPI(t)
	if want := (obj{"ref": obj{"$ref": "payments.fake_vault.a.id"}, "cross": obj{"$cross": "network.fake_vault.a.id"}, "computed": nil}); !reflect.DeepEqual(b["groups"], want) {
		t.Errorf("groups is %v, want %v", b["groups"], want)
	}
	if want := `{"Resource":{"$ref":"payments.fake_vault.a.id"}}`; b["note"] != want {
		t.Errorf("note is %v, want %s", b["note"], want)
	}
	// The same as a change that somebody writes is refused.
	msg := planError(t, h, change("by hand", vault("modify", obj{"note": b["note"], "groups": b["groups"]})))
	if strings.Count(msg, "malformed reference") != 3 {
		t.Errorf("the refusal: %s", msg)
	}
}
