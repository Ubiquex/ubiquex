package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/internal/decimal"
)

// renderFixture is a proposal touching every part of the renderer: a create
// with nested config, markers and an empty object; a modify with a value
// set, a value changed and a value removed; a destroy carrying its whole
// state; intent with every ambiguity field; resolution evidence; and the
// remaining hashed fields.
func renderFixture() *Proposal {
	return &Proposal{
		SchemaVersion:    SchemaVersion,
		Stack:            "payments",
		Parent:           "7f3c1a9e0b2d4c6e8f1a3b5c7d9e0f2a4b6c8d0e1f3a5b7c9d1e3f5a7b9c1d3e",
		ParentAcceptance: "2b4d6f8091a3c5e7f9b1d3e5f708192a3b4c5d6e7f8091a2b3c4d5e6f7081920",
		Kind:             KindChange,
		Intent: Intent{
			Summary: "add a read replica for payments and retire the old cache",
			Sources: []IntentSource{
				{Kind: SourceKindDocument, Ref: "stack.ts", ContentHash: "sha256:abc"},
			},
			Assumptions: []AmbiguityNote{
				{Text: "replica lives in the same subnet group", Affects: []string{"payments.aws_db_instance.payments-db-replica"}},
			},
			Questions: []Question{
				{Text: "keep the cache snapshot?", Blocking: false},
			},
		},
		Delta: Delta{
			Creates: []json.RawMessage{
				json.RawMessage(`{
					"stack": "payments",
					"type": "aws_db_instance",
					"name": "payments-db-replica",
					"config": {
						"engine": "postgres",
						"instance_class": "db.r6g.large",
						"allocated_storage": 100,
						"password": {"$secret": {"name": "db_password"}},
						"replicate_source_db": {"$computed": {"from": "payments.aws_db_instance.payments-db.identifier"}},
						"tags": {"Environment": "prod", "Owner": "payments-team"},
						"parameter_overrides": {}
					},
					"depends_on": ["payments.aws_db_instance.payments-db"]
				}`),
			},
			Modifies: []Modification{
				{
					Target: Address{Stack: "payments", Type: "aws_s3_bucket", Name: "payments-logs"},
					Before: map[string]json.RawMessage{
						"tags.Environment": json.RawMessage(`"staging"`),
						"versioning":       json.RawMessage(`false`),
					},
					After: map[string]json.RawMessage{
						"tags.Environment": json.RawMessage(`"prod"`),
						"lifecycle_days":   json.RawMessage(`30`),
					},
					Provider: &ProviderRef{Source: "registry.terraform.io/hashicorp/aws", Version: "6.2.0"},
				},
			},
			Destroys: []DestroyEntry{
				{
					Address: Address{Stack: "payments", Type: "aws_elasticache_cluster", Name: "payments-cache"},
					State:   json.RawMessage(`{"engine":"redis","node_type":"cache.t3.micro","num_cache_nodes":1}`),
				},
			},
		},
		Resolution: Resolution{
			ResolvedAt: "2026-11-15T12:00:00Z",
			Inputs: []ResolutionInput{
				{Kind: "live_state", Resource: "payments.aws_s3_bucket.payments-logs", ObservedHash: "sha256:def"},
			},
		},
		CostDelta:   CostDelta{MonthlyUSD: json.RawMessage(`"142.50"`)},
		BlastRadius: BlastRadius{Creates: 1, Modifies: 1, Destroys: 1},
		InvariantsChecked: []InvariantCheck{
			{Policy: "no-public-buckets", Verdict: "pass"},
		},
		Status: StatusDraft,
	}
}

func mustRender(t *testing.T, p *Proposal) []byte {
	t.Helper()
	out, err := RenderProposal(p)
	if err != nil {
		t.Fatalf("RenderProposal: %v", err)
	}
	return out
}

// TestRenderProposal_Golden fixes the output format. A change to it shows
// up as a diff to testdata/render/proposal.v1.golden, never as a silent
// change to what approvers see. Until v0.1.0 is released, regenerate it with
// UBX_UPDATE_GOLDEN=1. After that a change needs a new RendererVersion with a
// file of its own, because approvals hold the bytes of this one.
func TestRenderProposal_Golden(t *testing.T) {
	now := renderFixture()
	mod := &now.Delta.Modifies[0]
	mod.After[`tags["app.kubernetes.io/name"]`] = json.RawMessage(`"api"`)
	mod.After["tags.aws:owner"] = json.RawMessage(`"payments"`)
	replica := Address{Stack: "payments", Type: "aws_db_instance", Name: "payments-db-replica"}
	bucket := Address{Stack: "payments", Type: "aws_s3_bucket", Name: "payments-logs"}
	now.Resolution.Inputs = append(now.Resolution.Inputs,
		ResolutionInput{Kind: inputKindRestoreTarget, From: strings.Repeat("ab", 32), Status: effectAll + " 2026-11-01T09:30:00Z"},
		NotRestored(replica, "master_user_secret.0.secret_arn", NotRestoredNewValue),
		NotRestored(mod.Target, `tags_all["a.b"]`, NotRestoredProviderSets),
		NotRestored(mod.Target, "password", NotRestoredNotReturned),
		OldValue(replica, "kms_key_id", true, bucket, "arn"),
		OldValue(mod.Target, `tags_all["a.b"]`, false, bucket, "id"))

	// Next to a value, on what is in a string of JSON, on a list, and on one
	// that a modify leaves as it is.
	create := string(now.Delta.Creates[0])
	for old, new := range map[string]string{
		`"depends_on": [`:       `"depends_on": ["` + now.Delta.Destroys[0].Address.String() + `", `,
		`"engine": "postgres",`: `"engine": "postgres", "kms_key_id": "k-1", "groups": ["sg-1", "sg-2"], "zones": ["a", "b"], "policy": "{\"Resource\":\"b-1\"}",`,
	} {
		create = strings.Replace(create, old, new, 1)
	}
	now.Delta.Creates[0] = json.RawMessage(create)
	key := "payments.aws_kms_key.main"
	for _, ref := range []Reference{
		{Resource: replica, Path: "kms_key_id", From: key + ".key_id"},
		{Resource: replica, Path: "groups.1", From: "payments.aws_security_group.db.id"},
		{Resource: replica, Path: "zones", From: "payments.aws_vpc.main.zones"},
		{Resource: replica, Path: "policy.Resource", From: `payments.aws_s3_bucket.payments-logs.tags["a.b"]`},
		{Resource: mod.Target, Path: "tags.Environment", From: "payments.aws_vpc.main.tags.env"},
		{Resource: mod.Target, Path: `tags["a.b"]`, From: key + ".arn"},
	} {
		now.Resolution.Inputs = append(now.Resolution.Inputs, ref.input())
	}
	for _, resource := range []Address{replica, mod.Target} {
		now.Resolution.Inputs = append(now.Resolution.Inputs, Dependency{Resource: resource, On: Address{Stack: "payments", Type: "aws_vpc", Name: "main"}}.input())
	}
	now.Resolution.Inputs = append(now.Resolution.Inputs, ResolutionInput{Kind: inputKindSettingsKept, From: strings.Repeat("cd", 32)})
	now.Resolution.Providers = []StackProvider{
		{Source: "aws", Version: "5.0.0", Schema: "ubiquex/aws", Config: ProviderSettings{"region": "eu-central-1", "account_id": "123456789012"}},
		{Source: "hashicorp/random", Version: "3.6.2"},
		{Source: "prod", Version: "1.4.0", Schema: "acme/kubernetes", Config: ProviderSettings{"server": "https://prod.example.com/a/very/long/path/to/it", "namespace": "a name with spaces", "token": SecretRef("k8s"), "login": map[string]any{"user": "ubx", "mfa": true}}},
	}

	notConfigured := keepFixture()
	notConfigured.Intent.Sources = []IntentSource{{Kind: "audit_unattributed", Reason: ReasonNotConfigured, Backend: "kubernetes"}}

	var got []byte
	for _, p := range append([]*Proposal{now, keepFixture(), undoFixture(), goneFixture()}, settingsFixtures(t)...) {
		got = append(append(got, mustRender(t, p)...), "\n--------\n\n"...)
	}
	got = append(got, mustRender(t, notConfigured)...)

	path := filepath.Join("testdata", "render", "proposal.v1.golden")
	if os.Getenv("UBX_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wantGolden(t, path, got)
}

// TestRenderProposal_EarlierCreateMayHaveGoneThrough: under a create, the
// approver reads that the resource may be there already and which proposal
// asked for it (UBI-353). It stands under that create only.
func TestRenderProposal_EarlierCreateMayHaveGoneThrough(t *testing.T) {
	p := sampleProposal()
	p.Delta = widgetDelta([]string{"maybe", "new"}, nil, nil)
	earlier := strings.Repeat("ab", 32)
	p.Resolution.Inputs = []ResolutionInput{EarlierCreate(Address{Stack: "payments", Type: "fake_widget", Name: "maybe"}, earlier)}
	under := func(render []byte, name string) string {
		_, after, ok := strings.Cut(string(render), "+ create payments.fake_widget."+name+"\n")
		if !ok {
			t.Fatalf("no create of %s:\n%s", name, render)
		}
		line, _, _ := strings.Cut(after, "\n")
		return line
	}
	got := mustRender(t, p)
	if line := under(got, "maybe"); !strings.Contains(line, "may be there already") || !strings.Contains(line, earlier) {
		t.Errorf("under the create: %q", line)
	}
	if line := under(got, "new"); strings.Contains(line, "there already") {
		t.Errorf("under another create: %q", line)
	}
}

func wantGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("render does not match %s byte for byte:\ngot:\n%s\nwant:\n%s", path, got, want)
	}
}

// TestRenderProposal_UncheckedDestroySaysSo: under a destroy, the approver
// reads whether any other stack was looked in for what depends on it
// (UBI-349). Each destroy is judged by its own evidence, and one with none
// was not checked.
func TestRenderProposal_UncheckedDestroySaysSo(t *testing.T) {
	p := sampleProposal()
	p.Delta = Delta{}
	p.Resolution.Inputs = nil
	for _, name := range []string{"cleared", "nothing-to-check", "not-performed", "unrecorded"} {
		addr := Address{Stack: "payments", Type: "t", Name: name}
		p.Delta.Destroys = append(p.Delta.Destroys, DestroyEntry{Address: addr, State: json.RawMessage(`{"id":"1"}`)})
		in := ResolutionInput{Kind: "cross_stack_orphan_check", Resource: addr.String()}
		switch name {
		case "cleared":
			in.Status, in.CheckedLedgerDirs = "checked_clear", []string{"/network"}
		case "nothing-to-check":
			in.Status = "checked_clear"
		case "not-performed":
			in.Status = "not_performed"
		case "unrecorded":
			continue
		}
		p.Resolution.Inputs = append(p.Resolution.Inputs, in)
	}
	got := string(mustRender(t, p))
	for name, unchecked := range map[string]bool{"cleared": false, "nothing-to-check": true, "not-performed": true, "unrecorded": true} {
		_, after, ok := strings.Cut(got, "- destroy payments.t."+name+"\n")
		if !ok {
			t.Fatalf("no destroy of %s:\n%s", name, got)
		}
		if next, _, _ := strings.Cut(after, "\n"); (next == "    "+uncheckedDestroy) != unchecked {
			t.Errorf("under the destroy of %s: %q", name, next)
		}
	}
}

// TestRenderProposal_CostNobodyWorkedOut: the 0 that every writer records
// when nothing priced the change is not shown as a cost of 0, and a real
// figure, or anything else recorded beside it, is shown.
func TestRenderProposal_CostNobodyWorkedOut(t *testing.T) {
	const none = "cost_delta: not worked out. Nothing priced this change.\n"
	for raw, want := range map[string]string{
		`0`: none, `"0"`: none, `""`: none, `null`: none, ``: none,
		`12`:       "cost_delta.monthly_usd = 12\n",
		`"-12.50"`: "cost_delta.monthly_usd = \"-12.50\"\n",
	} {
		p := sampleProposal()
		p.CostDelta = CostDelta{MonthlyUSD: json.RawMessage(raw)}
		if raw == "" {
			p.CostDelta = CostDelta{}
		}
		got := string(mustRender(t, p))
		if !strings.Contains(got, "\n"+want) || strings.Count(got, "cost_delta") != 1 {
			t.Errorf("monthly_usd %s: want %q once in:\n%s", raw, want, got)
		}
	}
}

func TestRenderProposal_BeginsWithVersionLine(t *testing.T) {
	got := mustRender(t, renderFixture())
	if !bytes.HasPrefix(got, []byte(RendererVersion+"\n")) {
		t.Fatalf("render does not begin with %q:\n%s", RendererVersion, got)
	}
}

// TestRenderProposal_DoubleRun is the double-run rule applied from
// outside: many renders of one proposal, and renders of the same logical
// proposal authored with different key and delta order, are byte-identical.
func TestRenderProposal_DoubleRun(t *testing.T) {
	first := mustRender(t, renderFixture())
	for i := 0; i < 50; i++ {
		if got := mustRender(t, renderFixture()); !bytes.Equal(got, first) {
			t.Fatalf("run %d differs from run 0:\n%s\nvs\n%s", i, got, first)
		}
	}

	a := sampleProposal()
	a.Delta.Creates = []json.RawMessage{
		json.RawMessage(`{"stack":"payments","type":"aws_db_instance","name":"x","config":{"engine":"postgres","version":"16"}}`),
		json.RawMessage(`{"stack":"payments","type":"aws_db_instance","name":"y"}`),
	}
	b := sampleProposal()
	b.Delta.Creates = []json.RawMessage{
		json.RawMessage(`{"name":"y","type":"aws_db_instance","stack":"payments"}`),
		json.RawMessage(`{"config":{"version":"16","engine":"postgres"},"name":"x","type":"aws_db_instance","stack":"payments"}`),
	}
	if ra, rb := mustRender(t, a), mustRender(t, b); !bytes.Equal(ra, rb) {
		t.Fatalf("same logical proposal rendered differently:\n%s\nvs\n%s", ra, rb)
	}
}

// TestRenderProposal_NoEnvironment: nothing from the process environment
// reaches the output.
func TestRenderProposal_NoEnvironment(t *testing.T) {
	before := mustRender(t, renderFixture())
	t.Setenv("TZ", "Pacific/Chatham")
	t.Setenv("LANG", "tr_TR.UTF-8")
	t.Setenv("LC_ALL", "tr_TR.UTF-8")
	t.Setenv("USER", "someone-else")
	if after := mustRender(t, renderFixture()); !bytes.Equal(before, after) {
		t.Fatalf("render changed with the environment:\n%s\nvs\n%s", before, after)
	}
}

// TestRenderProposal_RendersEveryValue walks the proposal's hashed content
// and requires every leaf value to appear in the render, as canonical JSON.
// This is Q5's criterion (2026-11-15): the render shows every value the
// proposal holds, and a reference renders as the reference.
func TestRenderProposal_RendersEveryValue(t *testing.T) {
	p := renderFixture()
	got := string(mustRender(t, p))

	canon, err := canonicalProposalBytes(p)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(canon))
	dec.UseNumber()
	var doc interface{}
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	var walk func(path string, v interface{})
	walk = func(path string, v interface{}) {
		switch t2 := v.(type) {
		case map[string]interface{}:
			if isValueMarker(t2) {
				want := renderValue(t2)
				if !strings.Contains(got, want) {
					t.Errorf("%s: marker %s missing from render", path, want)
				}
				return
			}
			for k, el := range t2 {
				walk(path+"."+k, el)
			}
		case []interface{}:
			for _, el := range t2 {
				walk(path+"[]", el)
			}
		default:
			want := renderValue(t2)
			// Header fields (stack, kind, parent) render bare; accept
			// either form there.
			if s, ok := t2.(string); ok && strings.Contains(got, s) {
				return
			}
			if !strings.Contains(got, want) {
				t.Errorf("%s: value %s missing from render", path, want)
			}
		}
	}
	walk("", doc)
}

func TestRenderProposal_SecretRendersAsReference(t *testing.T) {
	got := string(mustRender(t, renderFixture()))
	want := `config.password = {"$secret":{"name":"db_password"}}`
	if !strings.Contains(got, want) {
		t.Fatalf("secret reference not rendered whole as %q:\n%s", want, got)
	}
}

// TestRenderProposal_NamesSecrets: the approver reads which declared secrets
// are used, that a name is what they approve, and for a modify which secret
// the attribute was set from before (ADR 0013).
func TestRenderProposal_NamesSecrets(t *testing.T) {
	p := sampleProposal()
	p.Delta = Delta{
		Creates: []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"db","name":"new","config":{"password":{"$secret":{"name":"new_pw"}},"name":"n"}}`)},
		Modifies: []Modification{{
			Target: Address{Stack: "payments", Type: "db", Name: "old"},
			Before: map[string]json.RawMessage{"password": json.RawMessage(`{"$redacted":{"sha256":"ab"}}`), "users": json.RawMessage(`[{"pw":{"$redacted":{"sha256":"cd"}}}]`)},
			After:  map[string]json.RawMessage{"password": json.RawMessage(`{"$secret":{"name":"second_pw"}}`), "users": json.RawMessage(`[]`)},
			BeforeSecrets: map[string]json.RawMessage{
				"password":   json.RawMessage(`{"$secret":{"name":"first_pw"}}`),
				"users.0.pw": json.RawMessage(`{"$secret":{"name":"user_pw"}}`),
			},
		}},
	}
	got := string(mustRender(t, p))
	for _, want := range []string{
		"\nIt sets something from \"new_pw\", \"second_pw\", which the stack's settings name as secrets.\n" + namesNotValues + "\n",
		`    config.password = {"$secret":{"name":"new_pw"}}` + "\n",
		`    password
      before  {"$redacted":{"sha256":"ab"}}
              set from {"$secret":{"name":"first_pw"}}
      after   {"$secret":{"name":"second_pw"}}
    users
      before  [{"pw":{"$redacted":{"sha256":"cd"}}}]
              users.0.pw set from {"$secret":{"name":"user_pw"}}
      after   []
`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the page does not have:\n%s\nin:\n%s", want, got)
		}
	}
	if strings.Contains(got, "before_secrets") {
		t.Errorf("shown twice:\n%s", got)
	}
	p.Delta = widgetDelta([]string{"plain"}, nil, nil)
	if got := string(mustRender(t, p)); strings.Contains(got, "You approve the names") {
		t.Errorf("a change without a secret says it:\n%s", got)
	}
}

// TestRenderProposal_SecretsSentAgain: under a modify, the approver reads which
// secrets may be sent again although their attributes stay as they are, and
// why. Under one it does not concern there is nothing of it.
func TestRenderProposal_SecretsSentAgain(t *testing.T) {
	p := sampleProposal()
	note := jsonMap("note", `"two"`)
	p.Delta = Delta{Modifies: []Modification{
		{Target: Address{Stack: "payments", Type: "db", Name: "a"}, After: note, UnchangedSecrets: jsonMap("password", `{"$secret":{"name":"db_pw"}}`)},
		{Target: Address{Stack: "payments", Type: "db", Name: "b"}, After: note},
	}}
	got := string(mustRender(t, p))
	want := "      after   \"two\"\n    " + MaySendAgain + "\n      password  {\"$secret\":{\"name\":\"db_pw\"}}\n"
	if !strings.Contains(got, want) || strings.Count(got, MaySendAgain) != 1 || strings.Contains(got, "unchanged_secrets") || strings.Contains(got, "It sets something from") {
		t.Errorf("the page does not have, once:\n%s\nin:\n%s", want, got)
	}
}

// TestRenderProposal_ValuesCannotForgeStructure: a value carrying a newline
// and a fake section header, or a right-to-left override, stays inside its
// own quoted value.
func TestRenderProposal_ValuesCannotForgeStructure(t *testing.T) {
	p := sampleProposal()
	p.Delta.Creates = []json.RawMessage{
		json.RawMessage(`{"stack":"payments","type":"aws_s3_bucket","name":"b","config":{"note":"ok\n\n== DESTROY (1) ==\n- destroy payments.aws_db_instance.payments-db","label":"safe\u202Eetats"}}`),
	}
	got := string(mustRender(t, p))
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "== DESTROY") || strings.HasPrefix(line, "- destroy") {
			t.Fatalf("a value forged a line of the render: %q\n%s", line, got)
		}
	}
	if strings.ContainsRune(got, '\u202E') {
		t.Fatalf("right-to-left override reached the render unescaped:\n%s", got)
	}
	if !strings.Contains(got, `"safe\u202eetats"`) {
		t.Fatalf("right-to-left override not rendered as an escape:\n%s", got)
	}
}

// TestRenderProposal_NotAffectedByUnhashedFields: id, status and acceptance
// are outside the hashed content, so a pending proposal and the same
// proposal once accepted render identically. A render can be recomputed
// later from an accepted ledger entry and compared.
func TestRenderProposal_NotAffectedByUnhashedFields(t *testing.T) {
	pending := mustRender(t, renderFixture())
	accepted := renderFixture()
	accepted.ID = "deadbeef"
	accepted.Status = StatusAccepted
	accepted.Acceptance = &Acceptance{Method: "local", Approvers: []string{"x"}, AcceptedAt: "2026-11-15T12:00:00Z"}
	if got := mustRender(t, accepted); !bytes.Equal(got, pending) {
		t.Fatalf("unhashed fields changed the render:\n%s\nvs\n%s", got, pending)
	}
}

func TestRenderProposal_NamesTheProposalHash(t *testing.T) {
	p := renderFixture()
	hash, err := Hash(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(mustRender(t, p)); !strings.Contains(got, "proposal        "+hash+"\n") {
		t.Fatalf("render does not name proposal hash %s:\n%s", hash, got)
	}
}

// TestRenderProposal_UnknownFieldsStillRender: a field the renderer has no
// layout for still reaches the approver.
func TestRenderProposal_UnknownFieldsStillRender(t *testing.T) {
	p := sampleProposal()
	p.Delta.Creates = []json.RawMessage{
		json.RawMessage(`{"stack":"payments","type":"t","name":"n","future_field":{"x":"y"}}`),
	}
	got := string(mustRender(t, p))
	if !strings.Contains(got, `    future_field.x = "y"`) {
		t.Fatalf("unknown create field missing from render:\n%s", got)
	}
}

func TestRenderProposal_RefusesWhatCannotHash(t *testing.T) {
	if _, err := RenderProposal(nil); err == nil {
		t.Fatal("nil proposal rendered")
	}
	p := sampleProposal()
	p.Delta.Creates = []json.RawMessage{json.RawMessage(`{"stack":"payments","type":"t","name":"n","config":{"ratio":1e999}}`)}
	if _, err := RenderProposal(p); !errors.Is(err, decimal.ErrTooLong) {
		t.Fatalf("a number that is too long: got %v, want decimal.ErrTooLong", err)
	}
}
