package cli

import (
	"encoding/json"
	"fmt"
	"html"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// UBI-429. A $join is a text that is put together from texts and references. The
// provider here makes up the id of a vault when it is created.

func join(parts ...any) obj { return obj{"$join": parts} }

// member is a text with a's id in the middle of it.
func member() obj { return join("serviceAccount:", from("a.id"), "/*") }

// everywhere is a config that has member in every kind of place.
func everywhere(t *testing.T) obj {
	t.Helper()
	policy, err := json.Marshal(obj{"Resource": []any{member(), "*"}, "Version": "2012"})
	if err != nil {
		t.Fatal(err)
	}
	return obj{"note": member(), "tags": obj{"a.b": member(), "policy": string(policy)}, "many": []any{obj{"label": "x"}, obj{"label": member()}}}
}

// hasEverywhere checks that b has the text of everywhere, with a's id as it is now.
func hasEverywhere(t *testing.T, when string) {
	t.Helper()
	b, want := inAPI(t), "serviceAccount:"+idOf(t, "a")+"/*"
	tags, many := b["tags"].(obj), b["many"].([]any)
	if b["note"] != want || tags["a.b"] != want || many[1].(obj)["label"] != want || many[0].(obj)["label"] != "x" ||
		tags["policy"] != `{"Resource":["`+want+`","*"],"Version":"2012"}` {
		t.Errorf("%s: want %s, and b is %v", when, want, b)
	}
}

func nothingDrifted(t *testing.T, h *changeHarness) {
	t.Helper()
	var out scanServedJSON
	callToolJSON(t, h.session, "scan", obj{"stack": "payments"}, &out)
	for _, r := range out.Resources {
		if r.Status != "clean" {
			t.Errorf("%s is %s after the apply", r.Address, r.Status)
		}
	}
}

const aComing = `"serviceAccount:" + <payments.fake_vault.a.id, known after that is applied> + "/*"`

// TestJoin_InOneChange: a's id is not known when both are planned. One approval and
// one apply do it, and the page has a line that a person can read.
func TestJoin_InOneChange(t *testing.T) {
	h := referenceStack(t)
	p := h.plan(t, change("both", vaultAs("a", "create", nil), vault("create", everywhere(t))))
	saysAll(t, "the page", p.Render, []string{
		"config.note = " + aComing + "\n",
		`config.tags["a.b"] = ` + aComing + "\n",
		"config.many[1].label = " + aComing + "\n",
		`config.tags.policy = <the JSON text {"Resource":[` + aComing + `,"*"],"Version":"2012"}>` + "\n",
		`depends_on[0] = "payments.fake_vault.a"`,
	})
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	hasEverywhere(t, "created")
	nothingDrifted(t, h)
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (many.1.label, note, tags.policy, tags[\"a.b\"])"})
}

// TestJoin_OfWhatIsThere: the plan has the finished text, says what it is made of,
// and the ledger knows it.
func TestJoin_OfWhatIsThere(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", obj{"zone": "z1", "skip_snapshot": true})))
	config := everywhere(t)
	config["zone"] = join(from("a.zone"), "-", from("a.name"), "-", from("a.skip_snapshot"))
	p := h.plan(t, change("b", vault("create", config)))
	text, made := `"serviceAccount:`+idOf(t, "a")+`/*"`, `put together: "serviceAccount:" + <payments.fake_vault.a.id> + "/*"`
	saysAll(t, "the page", p.Render, []string{
		"config.note = " + text + "  (" + made + ")\n",
		"Resource.0 in it is " + made + "\n",
		`config.zone = "z1-vault-a-true"  (put together: <payments.fake_vault.a.zone> + "-" + <payments.fake_vault.a.name> + "-" + <payments.fake_vault.a.skip_snapshot>)`,
	})
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%s: %+v", out.Outcome, out.ApplyRecord)
	}
	hasEverywhere(t, "created")
	nothingDrifted(t, h)
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (many.1.label, note, tags.policy, tags[\"a.b\"], zone)"})
}

// TestJoin_TheSourceChanges: a gets another id, and then another zone in the same
// change as b.
func TestJoin_TheSourceChanges(t *testing.T) {
	h := referenceStack(t)
	b := func(op string) obj { return vault(op, obj{"note": member(), "zone": join("in ", from("a.zone"))}) }
	vaultApplied(t, h, change("both", vaultAs("a", "create", obj{"zone": "z1"}), b("create")))
	was := idOf(t, "a")
	goneAlone(t, h, "a")
	vaultApplied(t, h, change("a again", vaultAs("a", "create", obj{"zone": "z1"})))
	p := h.plan(t, change("b", b("modify")))
	if radius(p) != [3]int64{0, 1, 0} || idOf(t, "a") == was {
		t.Fatalf("%v, and a is %s and was %s", p.BlastRadius, idOf(t, "a"), was)
	}
	saysAll(t, "the page", p.Render, []string{"    note\n      before  \"serviceAccount:" + was + "/*\"\n      after   \"serviceAccount:" + idOf(t, "a") + "/*\"  (put together: "})
	h.approveAll(t, p)
	h.apply(t, p.ProposalHash)

	vaultApplied(t, h, change("both", vaultAs("a", "modify", obj{"zone": "z2"}), b("modify")))
	if got := inAPI(t)["zone"]; got != "in z2" {
		t.Errorf("zone is %v", got)
	}
	nothingDrifted(t, h)
}

// TestJoin_ChangedSincePlanned: the plan has a's zone in a text, and a gets another
// one before that is approved, or before it is applied.
func TestJoin_ChangedSincePlanned(t *testing.T) {
	for name, approved := range map[string]bool{"approved": true, "waiting": false} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			vaultApplied(t, h, change("a", vaultAs("a", "create", obj{"zone": "z1"})))
			p := h.plan(t, change("b", vault("create", obj{"note": join("in ", from("a.id"), " ", from("a.zone"))})))
			if approved {
				h.approveAll(t, p)
			}
			by := vaultApplied(t, h, change("another", vaultAs("a", "modify", obj{"zone": "z2"})))
			says := []string{"payments.fake_vault.b: note comes from payments.fake_vault.a.zone, and proposal " + by + " has changed that since"}
			if approved {
				saysAll(t, "apply", callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": p.ProposalHash}), says)
				return
			}
			_, body := getPage(t, p.ApprovalURL)
			if strings.Contains(body, `name="token"`) {
				t.Error("the page still offers to approve it")
			}
			saysAll(t, "the page", html.UnescapeString(body), says)
		})
	}
}

// TestJoin_EditedText: somebody edits the text in the plan, and what it says about
// where that is from does not fit any more.
func TestJoin_EditedText(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	l := core.Open(h.root)
	a, b := core.Address{Stack: "payments", Type: "fake_vault", Name: "a"}, core.Address{Stack: "payments", Type: "fake_vault", Name: "b"}
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	source := func(text string) string {
		s, err := core.SourceText(obj{"$join": []any{text, obj{"$computed": obj{"from": a.String() + ".id"}}}})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	recorded := func(note, from string) int {
		p := &core.Proposal{Parent: head, Kind: core.KindChange, Stack: "payments", Delta: core.Delta{Creates: []json.RawMessage{json.RawMessage(
			fmt.Sprintf(`{"stack":"payments","type":"fake_vault","name":"b","config":{"note":%q}}`, note))}}}
		if err := l.AddReferences(p, []core.Reference{{Resource: b, Path: "note", From: from}}); err != nil {
			t.Fatal(err)
		}
		return len(p.Resolution.Inputs)
	}
	text := "user:" + idOf(t, "a")
	if recorded(text, source("user:")) != 1 {
		t.Error("the right one is not recorded")
	}
	for name, from := range map[string]string{
		"another text": source("group:"), "spaces in it": strings.Replace(source("user:"), ":", ": ", 1), "no source": `{"$join":["` + text + `"]}`,
		"not a marker": `{"$join":["user:",{"id":1}]}`,
	} {
		if recorded(text, from) != 0 {
			t.Errorf("%s is recorded: %s", name, from)
		}
	}
}

// TestJoin_Refused: what can't be a part of a text, and the refusal says what to
// write.
func TestJoin_Refused(t *testing.T) {
	h := referenceStack(t)
	t.Setenv("FAKEPROVIDER_MAKES_KEY", "1")
	const form = `{"$join": ["<text>", {"$ref": {"to": "<stack>.<type>.<name>.<attribute>"}}, "<text>"]}`
	secret := obj{"$secret": obj{"name": "db_password"}}
	asSecret := `Have all of the text as one secret, and set an attribute that is sensitive from it: {"$secret": {"name": "`
	for name, c := range map[string]struct {
		v    any
		says []string
	}{
		"a secret":              {join("x", secret), []string{"note: part 2 is a secret", asSecret + "db_password"}},
		"a sensitive attribute": {join("x", from("a.api_key")), []string{"$ref to a sensitive attribute: payments.fake_vault.a.api_key", asSecret}},
		"an object":             {join("x", obj{"a": "b"}), []string{"part 2 is an object", form}},
		"a list":                {join([]any{"a"}), []string{"part 1 is a list", form}},
		"null":                  {join("a", nil), []string{"part 2 is null", form}},
		"a number":              {join("a", 80), []string{`part 2 is not a text. Write it as one: "80"`}},
		"an empty list":         {obj{"$join": []any{}}, []string{"its list is empty. Write " + form}},
		"no list":               {obj{"$join": "a"}, []string{"it has to be a list of texts and references. Write " + form}},
		"something beside it":   {obj{"$join": []any{"a"}, "x": "y"}, []string{"nothing else can be in the object that has it. Write " + form}},
		"an unknown marker":     {join("x", obj{"$env": "HOME"}), []string{"part 2 is an object", form}},
		"a $computed":           {join("x", obj{"$computed": obj{"from": "payments.fake_vault.a.id"}}), []string{"ubx writes $computed itself", `{"$ref": {"to": "payments.fake_vault.a.id"}}`}},
		"one in another":        {join("x", join("y")), []string{"part 2 is a $join itself. Write its parts into this one"}},
		"a malformed $ref":      {join("x", obj{"$ref": "payments.fake_vault.a.id"}), []string{"ubx can't read this $ref", `Write {"$ref": {"to": "payments.fake_vault.a.id"}}`}},
		"a list of the source":  {join("x", from("a.many")), []string{"payments.fake_vault.a.many is a list. Name something in it that is a text, a number or a boolean"}},
		"an object of it":       {join("x", from("a.tags")), []string{"payments.fake_vault.a.tags is an object. Name something in it"}},
		"JSON with a reference": {join(`{"a":{"$ref":{"to":"payments.fake_vault.a.id"}}}`), []string{"part 1 is JSON with a reference in it", "Write all of the JSON as one text"}},
		"JSON from two parts":   {join(`{"a":{"$computed":{"from":`, `"payments.fake_vault.a.id"}}}`), []string{"the text is JSON with a reference in it"}},
	} {
		for where, config := range map[string]obj{"": {"note": c.v}, ", in a list": {"many": []any{obj{"label": c.v}}}} {
			says := slices.Clone(c.says)
			if where != "" {
				for i := range says {
					says[i] = strings.Replace(says[i], "note: ", "many.0.label: ", 1)
				}
			}
			msg := planError(t, h, change("both", vaultAs("a", "create", obj{"tags": obj{"a": "b"}, "many": []any{obj{"label": "x"}}}), vault("create", config)))
			saysAll(t, name+where, msg, append(says, "payments.fake_vault.b"))
			if strings.Contains(msg, "Set both") {
				t.Errorf("%s%s: %s", name, where, msg)
			}
		}
	}
	// And with one that is there already.
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	saysAll(t, "one that is there", planError(t, h, change("b", vault("create", obj{"note": join("x", from("a.api_key"))}))), []string{"payments.fake_vault.a.api_key", asSecret})
	// In a sensitive attribute it is a typed value, which is not repeated.
	msg := planError(t, h, change("b", vault("create", obj{"password": join("hunter2", from("a.id"))})))
	saysAll(t, "in a sensitive attribute", msg, []string{"password", `{"$secret": {"name": "db_password"}}`})
	if strings.Contains(msg, "hunter2") {
		t.Errorf("it repeats the value: %s", msg)
	}
}

// TestJoin_NoTemplates: a text that looks like a template is sent as it is. One with
// an attribute of a resource of the stack in it was meant as a reference.
func TestJoin_NoTemplates(t *testing.T) {
	h := referenceStack(t)
	right := `{"$join": ["<text>", {"$ref": {"to": "payments.fake_vault.a.id"}}, "<text>"]}`
	both := func(note any) obj {
		return change("both", vaultAs("a", "create", nil), vault("create", obj{"note": note}))
	}
	for _, text := range []string{
		"${payments.fake_vault.a.id}", "serviceAccount:${fake_vault.a.id}/*", `serviceAccount:{"$ref": {"to": "payments.fake_vault.a.id"}}`,
		`serviceAccount:{"$ref": "payments.fake_vault.a.id"}/*`, `{"a":"x:${payments.fake_vault.a.id}"}`,
	} {
		saysAll(t, text, planError(t, h, both(text)), []string{"payments.fake_vault.b: note", "ubx has no templates. Write " + right})
	}
	saysAll(t, "in a $join", planError(t, h, both(join("${payments.fake_vault.a.id}"))), []string{"Write " + right})
	vaultApplied(t, h, both("x"))
	for _, text := range []string{
		"${HOME} ${aws_vpc.main.id} ${payments.fake_vault.other.id} ${payments.fake_vault.a} $(date) %{if x}", `x{"$ref": {"to": "payments.fake_vault.other.id"}}`, `x{"$ref": "#/components/schemas/Pet"}`,
	} {
		vaultApplied(t, h, change("b", vault("modify", obj{"note": text})))
		if got := inAPI(t)["note"]; got != text {
			t.Errorf("%q was sent as %q", text, got)
		}
	}
	// Whoever wants exactly that text can have it.
	vaultApplied(t, h, change("b", vault("modify", obj{"note": join("${", "payments.fake_vault.a.id}")})))
	if got := inAPI(t)["note"]; got != "${payments.fake_vault.a.id}" {
		t.Errorf("%q", got)
	}
}

// TestJoin_MadeUpMarkers: a model wrote $concat, and the bucket got a policy with that
// in it.
func TestJoin_MadeUpMarkers(t *testing.T) {
	h := referenceStack(t)
	ref := func(attr string) obj { return obj{"$ref": obj{"to": "payments.fake_vault." + attr}} }
	both := func(v any) obj {
		return change("both", vaultAs("a", "create", nil), vault("create", obj{"note": jsonOf(t, obj{"arn": v})}))
	}
	for _, key := range []string{"$concat", "$format"} {
		saysAll(t, key, planError(t, h, both(obj{key: []any{"arn:", ref("a.id")}})), []string{
			"payments.fake_vault.b: note, in its JSON at arn", `ubx has no marker "` + key + `"`, "write " + resolver.JoinForm,
		})
	}
	// What a document has like that is its own, and so is what has no text or no
	// reference. With a $join of one reference everything can be sent.
	vaultApplied(t, h, both([]any{
		obj{"$or": []any{ref("a.id")}}, obj{"$in": []any{"x", "y"}}, obj{"$in": []any{"x", ref("a.id")}, "n": 1}, obj{"in": []any{"x", ref("a.id")}}, obj{"$in": []any{"x", obj{"$join": []any{ref("a.id")}}}},
	}))
	id := idOf(t, "a")
	want := jsonOf(t, obj{"arn": []any{
		obj{"$or": []any{id}}, obj{"$in": []any{"x", "y"}}, obj{"$in": []any{"x", id}, "n": 1}, obj{"in": []any{"x", id}}, obj{"$in": []any{"x", id}},
	}})
	if got := inAPI(t)["note"]; got != want {
		t.Errorf("sent %v, want %s", got, want)
	}
}

// TestJoin_ALineLooksLikeNoOther: what is in a text can't pass for what ubx says.
func TestJoin_ALineLooksLikeNoOther(t *testing.T) {
	h := referenceStack(t)
	fake := "x\" + <payments.fake_vault.trusted.id, known after that is applied>\n  (from y)"
	p := h.plan(t, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": join(fake, from("a.id"))})))
	saysAll(t, "the page", p.Render, []string{`config.note = "x\" + \u003cpayments.fake_vault.trusted.id, known after that is applied\u003e\n  (from y)" + <payments.fake_vault.a.id, known after that is applied>` + "\n"})
}

// TestJoin_Restore: to before a change of the text and back, and after both
// are gone, with the id that a has then.
func TestJoin_Restore(t *testing.T) {
	for name, inOne := range map[string]bool{"in one change": true, "in two": false} {
		t.Run(name, func(t *testing.T) {
			h := referenceStack(t)
			var before string
			if inOne {
				before = vaultApplied(t, h, change("both", vaultAs("a", "create", nil), vault("create", everywhere(t))))
			} else {
				vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
				before = vaultApplied(t, h, change("b", vault("create", everywhere(t))))
			}
			after := vaultApplied(t, h, change("b", vault("modify", obj{"note": join("user:", from("a.id"))})))
			h.restored(t, before)
			hasEverywhere(t, "restored to before")
			h.restored(t, after)
			if got := inAPI(t)["note"]; got != "user:"+idOf(t, "a") {
				t.Errorf("restored to after: %v", got)
			}
			saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (note)"})

			was := idOf(t, "a")
			vaultApplied(t, h, destroyed("a", "b"))
			p := h.restored(t, before)
			saysAll(t, "the page", p.Render, []string{"config.note = " + aComing})
			hasEverywhere(t, "created again")
			if idOf(t, "a") == was {
				t.Error("a has its old id")
			}
			// Only b is gone. a is there, so the text is known.
			vaultApplied(t, h, destroyed("b"))
			p = h.restored(t, before)
			saysAll(t, "the page", p.Render, []string{`config.note = "serviceAccount:` + idOf(t, "a") + `/*"  (put together: `})
			hasEverywhere(t, "b created again")
			saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"note"})
		})
	}
}

// TestJoin_PartlyKnown: one source is there, and the other one comes with the change.
// The ledger knows both, also in a restore that makes only one of them again.
func TestJoin_PartlyKnown(t *testing.T) {
	h := referenceStack(t)
	vaultApplied(t, h, change("a", vaultAs("a", "create", nil)))
	a := idOf(t, "a")
	both := join("x ", from("a.id"), " ", from("c.id"), " y")
	p := h.plan(t, change("c and b", vaultAs("c", "create", nil), vault("create", obj{"note": both})))
	saysAll(t, "the page", p.Render, []string{
		`config.note = "x ` + a + ` " + <payments.fake_vault.c.id, known after that is applied> + " y"  (put together: "x " + <payments.fake_vault.a.id> + " " + <payments.fake_vault.c.id> + " y")`,
	})
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	check := func(when string) {
		t.Helper()
		if got, want := inAPI(t)["note"], "x "+idOf(t, "a")+" "+idOf(t, "c")+" y"; got != want {
			t.Errorf("%s: %v, want %s", when, got, want)
		}
		for _, name := range []string{"a", "c"} {
			saysAll(t, when, planError(t, h, destroyed(name)), []string{"payments.fake_vault.b (note)"})
		}
	}
	check("applied")
	nothingDrifted(t, h)
	vaultApplied(t, h, destroyed("b", "c"))
	h.restored(t, p.ProposalHash)
	check("restored")
	vaultApplied(t, h, destroyed("a", "b", "c"))
	h.restored(t, p.ProposalHash)
	check("restored, all of it")
}

// TestJoin_ReconcileAndWhy: undoing a change by hand sends the text, and why has the
// parts of one that was not known.
func TestJoin_ReconcileAndWhy(t *testing.T) {
	h := referenceStack(t)
	id := vaultApplied(t, h, change("both", vaultAs("a", "create", nil), vault("create", obj{"note": member()})))
	want := inAPI(t)["note"]
	setInAPI(t, "note", "by hand")
	var p planJSON
	callToolJSON(t, h.session, "plan", obj{"stack": "payments", "summary": "back", "reconcile": obj{"address": vaultAddr, "action": "undo"}}, &p)
	h.approveAll(t, p)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied || inAPI(t)["note"] != want {
		t.Errorf("%+v, and note is %v", out, inAPI(t)["note"])
	}
	saysAll(t, "the refusal", planError(t, h, destroyed("a")), []string{"payments.fake_vault.b (note)"})
	var why struct {
		Records []struct {
			Changes []struct {
				Address    string
				Attributes []struct {
					Path  string
					After any
				}
			}
		}
	}
	callToolJSON(t, h.session, "why", obj{"stack": "payments", "subject": id}, &why)
	found := false
	for _, c := range why.Records[0].Changes {
		for _, attr := range c.Attributes {
			if c.Address == vaultAddr && attr.Path == "note" {
				found = reflect.DeepEqual(attr.After, join("serviceAccount:", obj{"$computed": obj{"from": "payments.fake_vault.a.id"}}, "/*"))
			}
		}
	}
	if !found {
		t.Errorf("why says %+v", why)
	}
}
