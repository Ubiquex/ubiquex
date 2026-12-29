package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// writeHandWrittenEntry appends a hand-written proposal to the ledger in
// ledgerDir the way the git directory store keeps it:
// ledger/proposals/<id>.prop.json, and the head in .ubx/ledger.lock. The
// entry's "id" is the placeholder "ID", filled in from the content hash,
// and its "parent" must already name the current head ("" for the first).
//
// Each name in shipped is a create of the entry's own stack whose apply is
// then recorded as succeeded, so the fold counts it.
func writeHandWrittenEntry(t *testing.T, ledgerDir, entryJSON, at string, shipped ...string) string {
	t.Helper()
	var p core.Proposal
	if err := json.Unmarshal([]byte(entryJSON), &p); err != nil {
		t.Fatal(err)
	}
	if p.Parent == "" {
		p.Parent = begun(t, core.Open(ledgerDir), p.Stack)
		entryJSON = strings.Replace(entryJSON, `"parent": ""`, `"parent": "`+p.Parent+`"`, 1)
	}
	named(t, core.Open(ledgerDir), &p)
	entryJSON = strings.Replace(entryJSON, `"parent": "`+p.Parent+`"`, parentIn(t, core.Open(ledgerDir), p.Parent), 1)
	id, err := core.Hash(&p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ledgerDir, "ledger", "proposals"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ledgerDir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := strings.Replace(entryJSON, `"id": "ID"`, `"id": "`+id+`"`, 1)
	writeFile(t, filepath.Join(ledgerDir, "ledger", "proposals", id+".prop.json"), entry)
	writeFile(t, filepath.Join(ledgerDir, ".ubx", "ledger.lock"), id+"\n")

	// The ship, recorded through the engine's own apply-record API. Apply
	// records are sealed by hash and verify checks them, so they are written by
	// the code that owns them rather than forged by hand.
	l := core.Open(ledgerDir)
	rec, err := l.BeginApply(id)
	if err != nil {
		t.Fatal(err)
	}
	// The provider result is what the fold reads back as the resource's
	// state, so it is the create's own config plus the id a provider
	// would have assigned.
	results := map[string]json.RawMessage{}
	for _, raw := range p.Delta.Creates {
		var c struct {
			Name   string                 `json:"name"`
			Config map[string]interface{} `json:"config"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		if c.Config == nil {
			c.Config = map[string]interface{}{}
		}
		c.Config["id"] = c.Name + "-id"
		b, err := json.Marshal(c.Config)
		if err != nil {
			t.Fatal(err)
		}
		results[c.Name] = b
	}
	for _, name := range shipped {
		if results[name] == nil {
			t.Fatalf("shipped %q is not a create in the entry", name)
		}
		rec.Resources = append(rec.Resources, &core.ResourceApply{
			Address: core.Address{Stack: p.Stack, Type: "fake_widget", Name: name},
			Transitions: []core.Transition{
				{State: "pending", At: at},
				{State: "in_flight", At: at},
				{State: "applied", At: at},
			},
			ProviderResult: results[name],
			// The lookup a real ship derives: id plus fake_widget's one
			// required attribute, so a later ship's freshness read of
			// this resource matches what the fold holds.
			Lookup: core.DeriveLookupFromResult(results[name], []string{"name"}),
		})
	}
	if _, err := l.SealApply(rec, core.ApplySummary{
		Outcome: "applied", StartedAt: at, FinishedAt: at, ResourcesApplied: int64(len(shipped)),
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// acceptedUnchecked puts p in l with an id and an acceptance that check out,
// although no command accepts it. Somebody can write such an entry by hand, and
// apply looks for it.
func acceptedUnchecked(t *testing.T, l *core.Ledger, p *core.Proposal) *core.Proposal {
	t.Helper()
	if err := l.Append(acceptedOf(t, named(t, l, p))); err != nil {
		t.Fatal(err)
	}
	return p
}

// acceptedOf gives p an id and an acceptance, and puts it nowhere.
func acceptedOf(t *testing.T, p *core.Proposal) *core.Proposal {
	t.Helper()
	hash, err := core.Hash(p)
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.Status = hash, core.StatusAccepted
	p.Acceptance = &core.Acceptance{Method: core.MethodLocal, Approvers: []string{"someone"}, AcceptedAt: "2026-12-20T00:00:00Z"}
	return p
}
