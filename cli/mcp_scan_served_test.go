package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/provider"
)

// UBI-308: scan, the served, read-only comparison with live state.

// noCloudCredentials keeps drift attribution off the network: it fails for
// want of credentials, and says so.
func noCloudCredentials(t *testing.T) {
	t.Helper()
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
		t.Setenv(k, "")
	}
	t.Setenv("AWS_PROFILE", "ubx-test-nonexistent-profile")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "no-such-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "no-such-credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_REGION", "us-east-1")
}

// adopt records addr in root's ledger with state, read by lookup.
func adopt(t *testing.T, root string, addr core.Address, state, lookup string) {
	t.Helper()
	adoptIn(t, core.Open(root), addr, state, lookup)
}

func adoptIn(t *testing.T, l *core.Ledger, addr core.Address, state, lookup string) {
	t.Helper()
	var generic any
	if err := json.Unmarshal([]byte(state), &generic); err != nil {
		t.Fatal(err)
	}
	hash, err := core.ObservedHash(json.RawMessage(state))
	if err != nil {
		t.Fatal(err)
	}
	node, err := json.Marshal(map[string]any{"stack": addr.Stack, "type": addr.Type, "name": addr.Name, "state": generic})
	if err != nil {
		t.Fatal(err)
	}
	head, err := l.Head()
	if err != nil {
		t.Fatal(err)
	}
	p := stackChange(addr.Stack, head, addr.Name)
	p.Kind = core.KindAdoption
	p.BlastRadius = core.BlastRadius{}
	p.Delta.Creates = []json.RawMessage{node}
	p.Resolution.Inputs = []core.ResolutionInput{{Kind: "live_state", Resource: addr.String(), ObservedHash: hash, Lookup: json.RawMessage(lookup)}}
	if _, err := core.Accept(l, p); err != nil {
		t.Fatal(err)
	}
}

func scanCall(t *testing.T, session *mcp.ClientSession, args map[string]any) (scanServedJSON, string) {
	t.Helper()
	call := map[string]any{"stack": "payments"}
	for k, v := range args {
		call[k] = v
	}
	res := callTool(t, session, "scan", call)
	text := toolTextContent(t, res)
	var out scanServedJSON
	if res.IsError {
		t.Fatalf("scan %v returned an error: %s", args, text)
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("scan %v: %v\n%s", args, err, text)
	}
	return out, text
}

func statuses(out scanServedJSON) string {
	var s []string
	for _, r := range out.Resources {
		s = append(s, r.Address+" "+r.Status)
	}
	return strings.Join(s, ", ")
}

// scanFixture is a stack holding one resource of each kind the walk can
// report, against the fake provider: mcp-fixture is as recorded, retagged
// lost its tag outside ubx, and typeless is of a type the provider does
// not have.
func scanFixture(t *testing.T) *applyGate {
	t.Helper()
	noCloudCredentials(t)
	g := newApplyGate(t)
	adoptViaCLI(t, g.root, "payments", "fake_widget", "retagged", `{"name":"retagged-widget","tags":{"env":"prod"}}`, nil)
	// What the fake provider holds for retagged-widget from here on is
	// what another stack's ship left there: no tags.
	seedShippedWidget(t, t.TempDir(), "elsewhere", "retagged")
	adopt(t, g.root, core.Address{Stack: "payments", Type: "no_such_type", Name: "typeless"}, `{"id":"t-1"}`, `{"id":"t-1"}`)
	return g
}

func TestMCPScan_WalksTheStack(t *testing.T) {
	g := scanFixture(t)
	before, head := snapshot(t, g.root), ledgerHead(t, g.root)

	out, text := scanCall(t, g.session, nil)
	if got, want := statuses(out), "payments.fake_widget.mcp-fixture clean, payments.fake_widget.retagged drifted, payments.no_such_type.typeless unreadable"; got != want {
		t.Fatalf("got  %s\nwant %s\n%s", got, want, text)
	}
	if want := (scanServedSummary{Total: 3, Clean: 1, Drifted: 1, Unreadable: 1}); out.Summary != want {
		t.Errorf("summary %+v, want %+v", out.Summary, want)
	}
	clean, drifted, unreadable := out.Resources[0], out.Resources[1], out.Resources[2]
	if clean.Reason != "" || clean.Diff != nil || clean.Attribution != nil || clean.State != nil {
		t.Errorf("clean carries more than its status: %+v", clean)
	}
	if len(drifted.Diff) != 1 || drifted.Diff[0].Path != "tags.env" || string(drifted.Diff[0].Before) != `"prod"` || drifted.Diff[0].After != nil {
		t.Errorf("diff: %s", text)
	}
	if len(drifted.Attribution) != 1 || drifted.Attribution[0].Kind != "cloudtrail_unattributed" || drifted.Attribution[0].Reason != core.ReasonNotLogged {
		t.Errorf("attribution: %+v", drifted.Attribution)
	}
	if !strings.Contains(unreadable.Reason, "no_such_type") {
		t.Errorf("reason: %q", unreadable.Reason)
	}

	// By address, each reads the same, alone.
	for _, want := range out.Resources {
		one, _ := scanCall(t, g.session, map[string]any{"address": want.Address})
		if fmt.Sprintf("%+v", one.Resources) != fmt.Sprintf("%+v", []scanServedResource{want}) || one.Summary.Total != 1 {
			t.Errorf("by address: %+v\nin the walk: %+v", one, want)
		}
	}

	// It proposed nothing and wrote nothing: this ledger has a salt.
	if got := changed(before, snapshot(t, g.root)); len(got) != 0 {
		t.Errorf("scan changed the stack root: %v", got)
	}
	if now := ledgerHead(t, g.root); now != head {
		t.Errorf("scan moved the head from %s to %s", head, now)
	}
	if strings.Contains(text, "proposal") {
		t.Errorf("scan returned a proposal:\n%s", text)
	}
}

func TestMCPScan_EmptyStack(t *testing.T) {
	root := withFakeProvider(t, ubxRoot(t))
	session := connectMCPTestClientServing(t, root)
	before := snapshot(t, root)
	out, text := scanCall(t, session, nil)
	if out.Summary.Total != 0 || !strings.Contains(text, `"resources":[]`) {
		t.Errorf("an empty stack: %s", text)
	}
	if got := changed(before, snapshot(t, root)); len(got) != 0 {
		t.Errorf("with nothing to read, scan wrote %v", got)
	}
}

// TestMCPScan_WritesOnlyTheSalt: on a stack with no salt, looking at a
// resource the ledger does not know creates it, and nothing else. The
// resource comes back unmanaged with its live state, and with no proposal
// to adopt it.
func TestMCPScan_WritesOnlyTheSalt(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	root := withFakeProvider(t, ubxRoot(t))
	session := connectMCPTestClientServing(t, root)
	args := map[string]any{"type": "fake_widget", "name": "found", "lookup": `{"name":"found-widget","tags":{"env":"prod"}}`}

	before := snapshot(t, root)
	out, text := scanCall(t, session, args)
	if statuses(out) != "payments.fake_widget.found unmanaged" || out.Summary != (scanServedSummary{Total: 1, Unmanaged: 1}) {
		t.Fatalf("got %s", text)
	}
	var state map[string]any
	if err := json.Unmarshal(out.Resources[0].State, &state); err != nil || state["name"] != "found-widget" || state["id"] != "computed-id-found-widget" {
		t.Errorf("state: %s", out.Resources[0].State)
	}
	if strings.Contains(text, "proposal") || out.Resources[0].Diff != nil || out.Resources[0].Attribution != nil {
		t.Errorf("unmanaged carries more than its state:\n%s", text)
	}
	if got, want := strings.Join(changed(before, snapshot(t, root)), ","), ".gitignore,"+filepath.Join(".ubx", "salt"); got != want {
		t.Errorf("scan changed %s, want %s", got, want)
	}
}

// TestMCPScan_RefusedCalls: what scan does not accept it refuses before a
// provider is started or anything is written.
func TestMCPScan_RefusedCalls(t *testing.T) {
	g := newApplyGate(t)
	destroyed := seedShippedWidget(t, g.root, "payments", "old")
	planOut, err := runUbx(t, nil, "terminate", destroyed, "--provider", fakeProviderBinary, "--ledger-dir", g.root)
	if err != nil {
		t.Fatalf("terminate: %v\n%s", err, planOut)
	}
	if out, err := runUbx(t, nil, "ship", mustExtractPlanHash(t, g.root, planOut), "--provider", fakeProviderBinary, "--ledger-dir", g.root, "--yes", "--confirm-destroys"); err != nil {
		t.Fatalf("ship: %v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(g.root, ".ubx", "salt")); err != nil {
		t.Fatal(err)
	}
	before, launched := snapshot(t, g.root), g.launches(t)

	lookup := `{"name":"mcp-fixture"}`
	for name, c := range map[string]struct {
		args map[string]any
		want string
	}{
		"another stack":        {map[string]any{"address": "billing.fake_widget.invoice"}, `belongs to stack "billing", not "payments"`},
		"not an address":       {map[string]any{"address": "mcp-fixture"}, "is not of the form"},
		"unknown address":      {map[string]any{"address": "payments.fake_widget.nobody"}, "holds no live resource at payments.fake_widget.nobody"},
		"both forms":           {map[string]any{"address": g.addr, "lookup": lookup}, "not both"},
		"type alone":           {map[string]any{"type": "fake_widget"}, "type, name and lookup are all required"},
		"no lookup":            {map[string]any{"type": "fake_widget", "name": "x"}, "type, name and lookup are all required"},
		"lookup alone":         {map[string]any{"lookup": lookup}, "type, name and lookup are all required"},
		"dotted type":          {map[string]any{"type": "fake.widget", "name": "x", "lookup": lookup}, "holds a dot"},
		"lookup not JSON":      {map[string]any{"type": "fake_widget", "name": "x", "lookup": "x"}, "must be a JSON object"},
		"lookup not an object": {map[string]any{"type": "fake_widget", "name": "x", "lookup": `["x"]`}, "must be a JSON object"},
		"empty lookup":         {map[string]any{"type": "fake_widget", "name": "x", "lookup": "{}"}, "must be a JSON object"},
		"known, with a lookup": {map[string]any{"type": "fake_widget", "name": "mcp-fixture", "lookup": lookup}, "a lookup from the call is not accepted. Call scan with address " + g.addr},
		"destroyed, by lookup": {map[string]any{"type": "fake_widget", "name": "old", "lookup": lookup}, "records " + destroyed + " as destroyed, so a lookup from the call is not accepted. Call scan with address " + destroyed},
	} {
		c.args["stack"] = "payments"
		if msg := callToolError(t, g.session, "scan", c.args); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %s\nwant %q", name, msg, c.want)
		}
	}
	if got := changed(before, snapshot(t, g.root)); len(got) != 0 {
		t.Errorf("refused calls changed the stack root: %v", got)
	}
	if n := g.launches(t) - launched; n != 0 {
		t.Errorf("refused calls started the provider %d time(s)", n)
	}
}

// TestMCPScan_AnotherServedStacksAddressIsRefused: serving a stack does
// not make its resources another's.
func TestMCPScan_AnotherServedStacksAddressIsRefused(t *testing.T) {
	payments, _ := servedFixtureStack(t)
	session := connectMCPTestClientServing(t, payments, billingStack(t))
	const address = "billing.fake_widget.invoice"
	if msg := callToolError(t, session, "scan", map[string]any{"stack": "payments", "address": address}); !strings.Contains(msg, `belongs to stack "billing"`) {
		t.Errorf("payments: %s", msg)
	}
	res := callTool(t, session, "scan", map[string]any{"stack": "billing", "address": address})
	if res.IsError || !strings.Contains(toolTextContent(t, res), address) {
		t.Errorf("billing itself: %s", toolTextContent(t, res))
	}
}

// TestMCPScan_SchemaIsReadOnly: the input is exactly the five fields the
// design gives it. A write, proposal or provider parameter added later
// fails here, and a call that sends one is refused by the schema.
func TestMCPScan_SchemaIsReadOnly(t *testing.T) {
	g := newApplyGate(t)
	res, err := g.session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name != "scan" {
			continue
		}
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties           map[string]json.RawMessage `json:"properties"`
			AdditionalProperties json.RawMessage            `json:"additionalProperties"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatal(err)
		}
		var fields []string
		for f := range schema.Properties {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		if got := strings.Join(fields, " "); got != "address lookup name stack type" || string(schema.AdditionalProperties) != "false" {
			t.Errorf("scan takes %s, additionalProperties %s", got, schema.AdditionalProperties)
		}
	}
	before, launched := snapshot(t, g.root), g.launches(t)
	for _, field := range []string{"propose", "out"} {
		_, err := g.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "scan", Arguments: map[string]any{"stack": "payments", field: "adopt"}})
		if err == nil {
			err = errors.New(callToolError(t, g.session, "scan", map[string]any{"stack": "payments", field: "adopt"}))
		}
		if !strings.Contains(err.Error(), "unexpected additional properties") {
			t.Errorf("%s: %v", field, err)
		}
	}
	if got := changed(before, snapshot(t, g.root)); len(got) != 0 || g.launches(t) != launched {
		t.Errorf("a rejected call changed %v and started the provider %d time(s)", got, g.launches(t)-launched)
	}
}

// liveProviders stands in for the providers behind a [providers] table.
// Each key offers widgetTypes, with secret marked sensitive, and answers a
// read from live. Reads are recorded as "<key> <type> <lookup>".
type liveProviders struct {
	mu    sync.Mutex
	types map[string][]string // key -> types offered
	live  func(ctx context.Context, lookup string) (string, error)
	reads []string
}

type liveProvider struct {
	provider.Provider
	key string
	all *liveProviders
}

func (p liveProvider) Schema(context.Context) (*provider.Schemas, error) {
	block := provider.Block{Attributes: []provider.Attribute{{Name: "id", Computed: true}, {Name: "note", Optional: true}, {Name: "secret", Optional: true, Sensitive: true}}}
	block.NestedBlocks = []provider.NestedBlock{{TypeName: "login", Nesting: provider.NestingList, Block: provider.Block{Attributes: []provider.Attribute{{Name: "user", Optional: true}, {Name: "password", Optional: true, Sensitive: true}}}}}
	s := &provider.Schemas{Provider: &provider.Schema{}, Resources: map[string]*provider.Schema{}}
	for _, typ := range p.all.types[p.key] {
		s.Resources[typ] = &provider.Schema{Block: block}
	}
	return s, nil
}

func (p liveProvider) Configure(context.Context, *provider.Schema, json.RawMessage) error { return nil }

func (p liveProvider) ReadResource(ctx context.Context, _ *provider.Schema, typ string, lookup json.RawMessage) (json.RawMessage, error) {
	p.all.mu.Lock()
	var key bytes.Buffer
	_ = json.Compact(&key, lookup)
	p.all.reads = append(p.all.reads, p.key+" "+typ+" "+key.String())
	p.all.mu.Unlock()
	out, err := p.all.live(ctx, string(lookup))
	return json.RawMessage(out), err
}

func (l *liveProviders) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	reads := strings.Join(l.reads, "; ")
	l.reads = nil
	return reads
}

// serveLive serves a payments stack whose [providers] table is l's keys.
func serveLive(t *testing.T, l *liveProviders) (root string, session *mcp.ClientSession) {
	t.Helper()
	noCloudCredentials(t)
	orig := newDynamicLaunch
	t.Cleanup(func() { newDynamicLaunch = orig })
	newDynamicLaunch = func(salt []byte, _ map[string]map[string]any) launchFunc {
		return func(_ context.Context, key, _ string) (executor.Applier, io.Closer, error) {
			return newApplier(liveProvider{key: key, all: l}, salt, key), io.NopCloser(nil), nil
		}
	}
	root = t.TempDir()
	config := "stack = \"payments\"\n"
	for key := range l.types {
		config += "\n[providers." + key + "]\nsource = \"ubiquex/" + key + "\"\n"
	}
	writeConfig(t, root, config)
	return root, connectMCPTestClientServing(t, root)
}

func paymentsAddr(typ, name string) core.Address {
	return core.Address{Stack: "payments", Type: typ, Name: name}
}

// createdBy ships a widget called name in root's ledger, recorded as made
// by source at version.
func createdBy(t *testing.T, root, name, source, version string) {
	t.Helper()
	entry := strings.NewReplacer(`"billing"`, `"payments"`, `"invoice"`, `"`+name+`"`, "PARENT", ledgerHead(t, root),
		`"config": {`, `"provider": {"source": "`+source+`", "version": "`+version+`"}, "config": {`).Replace(billingEntry)
	writeHandWrittenEntry(t, root, entry, "2026-08-01T09:06:00Z", name)
}

// TestMCPScan_ReadsThroughTheRecordedProvider: two declared providers offer
// the type. The one the ledger recorded is used for the resource that has
// one; for one that has none the type decides, and here it cannot.
func TestMCPScan_ReadsThroughTheRecordedProvider(t *testing.T) {
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget", "only_one"}, "two": {"fake_widget"}},
		live: func(context.Context, string) (string, error) { return `{"id":"made-id","name":"made"}`, nil }}
	root, session := serveLive(t, l)
	createdBy(t, root, "made", "two", "")
	adopt(t, root, paymentsAddr("fake_widget", "adopted"), `{"id":"a"}`, `{"id":"a"}`)
	adopt(t, root, paymentsAddr("only_one", "adopted"), `{"id":"made-id","name":"made"}`, `{"id":"b"}`)

	out, text := scanCall(t, session, map[string]any{"address": "payments.fake_widget.made"})
	if reads := l.take(); out.Resources[0].Status != scanClean || !strings.HasPrefix(reads, "two fake_widget ") || strings.Contains(reads, "one ") {
		t.Errorf("made by two: read by %q\n%s", reads, text)
	}
	out, text = scanCall(t, session, map[string]any{"address": "payments.fake_widget.adopted"})
	if reads := l.take(); out.Resources[0].Status != scanUnreadable || reads != "" || !strings.Contains(out.Resources[0].Reason, "one") || !strings.Contains(out.Resources[0].Reason, "two") {
		t.Errorf("offered by both, recorded by neither: read by %q\n%s", reads, text)
	}
	out, text = scanCall(t, session, map[string]any{"address": "payments.only_one.adopted"})
	if reads := l.take(); out.Resources[0].Status != scanClean || !strings.HasPrefix(reads, `one only_one {"id":"b"}`) {
		t.Errorf("offered by one: read by %q\n%s", reads, text)
	}
}

// TestMCPScan_RecordedProviderTheStackDoesNotDeclare: a resource is not
// read through some other provider because the config has moved on. Nothing
// is acquired: these sources do not exist.
func TestMCPScan_RecordedProviderTheStackDoesNotDeclare(t *testing.T) {
	for name, c := range map[string]struct{ config, want string }{
		"single, other source": {"[provider]\nsource = \"acme/other\"\nversion = \"1.0.0\"\n", "does not declare it"},
		"table, other source":  {"[thirdparty_providers]\n\"acme/other\" = \"1.0.0\"\n", "does not declare it"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeConfig(t, root, "stack = \"payments\"\n\n"+c.config)
			createdBy(t, root, "made", "acme/widgets", "1.0.0")
			out, text := scanCall(t, connectMCPTestClientServing(t, root), nil)
			if len(out.Resources) != 1 || out.Resources[0].Status != scanUnreadable ||
				!strings.HasPrefix(out.Resources[0].Reason, "the ledger recorded provider acme/widgets") || !strings.Contains(out.Resources[0].Reason, c.want) {
				t.Errorf("got %s\nwant %q", text, c.want)
			}
		})
	}
}

// TestMCPScan_PathProviderRecordsNoName: a resource made through a provider
// configured by path has a recorded provider with no name. It is read by
// the path, and by type once the stack has a table. The path also reads a
// resource recorded under a name, which it cannot compare.
func TestMCPScan_PathProviderRecordsNoName(t *testing.T) {
	root, _ := servedFixtureStack(t)
	address := seedShippedWidget(t, root, "payments", "made")
	out, text := scanCall(t, connectMCPTestClientServing(t, root), map[string]any{"address": address})
	if out.Resources[0].Status != scanClean {
		t.Errorf("by path: %s", text)
	}
	createdBy(t, root, "named", "acme/widgets", "1.0.0")
	out, text = scanCall(t, connectMCPTestClientServing(t, root), map[string]any{"address": "payments.fake_widget.named"})
	if out.Resources[0].Status == scanUnreadable || strings.Contains(text, "_version") {
		t.Errorf("recorded under a name, by path: %s", text)
	}
	withFakeDynamicLaunch(t)
	writeConfig(t, root, "stack = \"payments\"\n\n[providers.fake]\nsource = \"ubiquex/fake\"\n")
	out, text = scanCall(t, connectMCPTestClientServing(t, root), map[string]any{"address": address})
	if out.Resources[0].Status != scanClean {
		t.Errorf("by a table: %s", text)
	}
}

// TestMCPScan_UsesTheLookupFromAfterTheLastChange: a modify changed what
// identifies the resource. The change's own plan recorded the old key, and
// its apply the new one, which is the one that finds it.
func TestMCPScan_UsesTheLookupFromAfterTheLastChange(t *testing.T) {
	root, _ := servedFixtureStack(t)
	address := seedShippedWidget(t, root, "payments", "renamed")
	resolveAcceptShip(t, t.TempDir(), root, nil, `{
  "schema_version": 1, "kind": "ubx:intent/v1", "stack": "payments",
  "intent": {"summary": "rename it"},
  "resources": [{"type": "fake_widget", "name": "renamed", "op": "modify", "config": {"name": "new-name"}}],
  "destroys": []
}`, "rename")
	out, text := scanCall(t, connectMCPTestClientServing(t, root), map[string]any{"address": address})
	if out.Resources[0].Status != scanClean {
		t.Errorf("a renamed resource, unchanged since: %s", text)
	}
}

// TestMCPScan_NotFoundIsNotUnreadable: a known resource the provider has
// nothing for is not_found, and its reason claims no deletion. One it fails
// on and one with no recorded lookup are unreadable. None of the reasons
// tells the agent to supply a lookup, which would be refused.
func TestMCPScan_NotFoundIsNotUnreadable(t *testing.T) {
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget"}}, live: func(_ context.Context, lookup string) (string, error) {
		if strings.Contains(lookup, "gone") {
			return "", nil
		}
		return "", errors.New("access denied")
	}}
	root, session := serveLive(t, l)
	for _, name := range []string{"gone", "denied"} {
		adopt(t, root, paymentsAddr("fake_widget", name), `{"id":"`+name+`"}`, `{"id":"`+name+`"}`)
	}
	adopt(t, root, paymentsAddr("fake_widget", "keyless"), `{"id":"k"}`, "")
	out, text := scanCall(t, session, nil)
	if statuses(out) != "payments.fake_widget.denied unreadable, payments.fake_widget.gone not_found, payments.fake_widget.keyless unreadable" {
		t.Fatalf("got %s", text)
	}
	if want := (scanServedSummary{Total: 3, NotFound: 1, Unreadable: 2}); out.Summary != want || !strings.Contains(text, `"not_found":1`) {
		t.Errorf("summary %+v, want %+v\n%s", out.Summary, want, text)
	}
	for i, want := range []string{"access denied", "the resource no longer exists, or that lookup no longer finds it", "recorded no lookup"} {
		if r := out.Resources[i]; !strings.Contains(r.Reason, want) || strings.Contains(r.Reason, "--lookup") || strings.Contains(r.Reason, "deleted") {
			t.Errorf("%s: %q, want %q", r.Address, r.Reason, want)
		}
	}
	// For one the ledger does not know, the lookup is the caller's to fix.
	out, text = scanCall(t, session, map[string]any{"type": "fake_widget", "name": "x", "lookup": `{"id":"gone"}`})
	if out.Resources[0].Status != scanUnreadable || !strings.Contains(out.Resources[0].Reason, "lookup") {
		t.Errorf("unknown: %s", text)
	}
}

// TestMCPScan_StopsAtItsTimeLimit: a provider that never answers does not
// hold the call, and what was not read says so.
func TestMCPScan_StopsAtItsTimeLimit(t *testing.T) {
	limit := scanTimeLimit
	t.Cleanup(func() { scanTimeLimit = limit })
	scanTimeLimit = 200 * time.Millisecond
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget"}}, live: func(ctx context.Context, lookup string) (string, error) {
		if strings.Contains(lookup, `"a"`) {
			return `{"id":"a"}`, nil
		}
		<-ctx.Done()
		return "", ctx.Err()
	}}
	root, session := serveLive(t, l)
	for _, name := range []string{"a", "b", "c"} {
		adopt(t, root, paymentsAddr("fake_widget", name), `{"id":"`+name+`"}`, `{"id":"`+name+`"}`)
	}
	out, _ := scanCall(t, session, nil)
	if out.Summary != (scanServedSummary{Total: 3, Clean: 1, Unreadable: 2}) {
		t.Fatalf("got %+v", out)
	}
	for _, r := range out.Resources[1:] {
		if !strings.Contains(r.Reason, "reached its 200ms limit") {
			t.Errorf("%s: %q", r.Address, r.Reason)
		}
	}
	if reads := l.take(); strings.Contains(reads, `"c"`) {
		t.Errorf("c was read after the limit: %s", reads)
	}
}

// TestMCPScan_SensitiveValuesAreFingerprints: in an unmanaged resource's
// state, on both sides of a diff, and for a value the ledger holds in the
// clear because the provider did not call it sensitive when it was
// recorded. A value that has not changed is not drift, however recorded.
func TestMCPScan_SensitiveValuesAreFingerprints(t *testing.T) {
	live := `{"id":"s","note":"n","secret":"hunter2","login":[{"user":"u","password":"swordfish"}]}`
	l := &liveProviders{types: map[string][]string{"one": {"fake_widget"}}, live: func(context.Context, string) (string, error) { return live, nil }}
	root, session := serveLive(t, l)
	hidden := func(what, text string) {
		t.Helper()
		for _, value := range []string{"hunter2", "swordfish", "rotated", "changed-pw"} {
			if strings.Contains(text, value) {
				t.Errorf("%s returns %s:\n%s", what, value, text)
			}
		}
	}

	out, text := scanCall(t, session, map[string]any{"type": "fake_widget", "name": "s", "lookup": `{"id":"s"}`})
	hidden("unmanaged", text)
	if out.Resources[0].Status != scanUnmanaged || strings.Count(text, core.RedactedMarkerKey) != 2 {
		t.Fatalf("unmanaged: %s", text)
	}

	// Recorded as it is recorded today, and recorded in the clear.
	adopt(t, root, paymentsAddr("fake_widget", "fingerprinted"), string(out.Resources[0].State), `{"id":"s"}`)
	adopt(t, root, paymentsAddr("fake_widget", "in-the-clear"), live, `{"id":"s"}`)
	out, text = scanCall(t, session, nil)
	hidden("unchanged", text)
	if out.Summary != (scanServedSummary{Total: 2, Clean: 2}) {
		t.Errorf("unchanged: %s", text)
	}

	live = `{"id":"s","note":"m","secret":"rotated","login":[{"user":"u","password":"changed-pw"}]}`
	out, text = scanCall(t, session, nil)
	hidden("drifted", text)
	if out.Summary != (scanServedSummary{Total: 2, Drifted: 2}) {
		t.Fatalf("drifted: %s", text)
	}
	for _, r := range out.Resources {
		if len(r.Diff) != 3 || r.Diff[0].Path != "login" || r.Diff[1].Path != "note" || r.Diff[2].Path != "secret" ||
			!core.IsRedactedValue(r.Diff[2].Before) || !core.IsRedactedValue(r.Diff[2].After) || string(r.Diff[1].After) != `"m"` {
			t.Errorf("%s: %+v", r.Address, r.Diff)
		}
	}
	// The same old value has one fingerprint, whichever way it was held.
	if a, b := out.Resources[0].Diff, out.Resources[1].Diff; string(a[2].Before) != string(b[2].Before) || string(a[0].Before) != string(b[0].Before) {
		t.Errorf("fingerprints differ:\n%s\n%s", a, b)
	}
}
