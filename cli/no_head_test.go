package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-426: a ledger that has entries and no head is no new stack.

// hasB is a stack that has b, in a directory or a remote store.
func hasB(t *testing.T, where string) *recordedStack {
	t.Helper()
	s := newRecordedStack(t)
	if where == "remote" {
		s.inARemoteStore(t)
	}
	s.approve(t, s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1"}))
	s.applied(t, vaultAs("b", "create", obj{"note": "one"}))
	return s
}

// loseHead takes away what says which entry of s is the newest, and returns its id.
func loseHead(t *testing.T, s *recordedStack) string {
	t.Helper()
	head, err := s.ledger().Head()
	if err != nil {
		t.Fatal(err)
	}
	if s.bucket == nil {
		if err := os.Remove(filepath.Join(s.root, ".ubx", "ledger.lock")); err != nil {
			t.Fatal(err)
		}
		return head
	}
	for key := range inStore(t, s) {
		if strings.HasPrefix(key, "head") {
			if err := s.bucket.Delete(t.Context(), key); err != nil {
				t.Fatal(err)
			}
		}
	}
	return head
}

// restoreHead does what the error says.
func restoreHead(t *testing.T, s *recordedStack, hash string) {
	t.Helper()
	if s.bucket == nil {
		writeFile(t, filepath.Join(s.root, ".ubx", "ledger.lock"), hash+"\n")
		return
	}
	if err := s.bucket.WriteAll(t.Context(), "head-hint", []byte(hash+"\n"), nil); err != nil {
		t.Fatal(err)
	}
}

// inStore is snapshot for where s has its ledger.
func inStore(t *testing.T, s *recordedStack) map[string]string {
	t.Helper()
	if s.bucket == nil {
		return snapshot(t, s.root)
	}
	all := map[string]string{}
	for iter := s.bucket.List(nil); ; {
		o, err := iter.Next(t.Context())
		if err != nil {
			return all
		}
		b, err := s.bucket.ReadAll(t.Context(), o.Key)
		if err != nil {
			t.Fatal(err)
		}
		all[o.Key] = string(b)
	}
}

// TestNoHead_EveryCommand: each command that takes a ledger refuses one that lost
// its head, names the hash that belongs there, and changes nothing. With that hash
// put back, all of it is there again.
func TestNoHead_EveryCommand(t *testing.T) {
	for name, c := range triedCommands {
		for _, where := range []string{"directory", "remote"} {
			if c.only != "" && c.only != where {
				continue
			}
			t.Run(name+", "+where, func(t *testing.T) {
				s := hasB(t, where)
				setInAPI(t, "note", "by hand")
				args := append(c.args(t, s), "--ledger", s.at)
				newest := loseHead(t, s)
				before := inStore(t, s)
				s.started(t)
				out, err := runUbx(t, nil, args...)
				if exitCode(err) != 2 {
					t.Errorf("it ended with %d:\n%s", exitCode(err), out)
				}
				where := map[bool]string{true: "ledger.lock", false: "head-hint"}[s.bucket == nil]
				saysAll(t, "the refusal", errText(err), []string{core.ErrNoLedgerHead.Error(), newest, where})
				if got := changed(before, inStore(t, s)); len(got) > 0 {
					t.Errorf("it changed %q", got)
				}
				if got := s.started(t); got != "" {
					t.Errorf("it started %s", got)
				}

				restoreHead(t, s, newest)
				saysAll(t, "verify, after that", s.ok(t, "verify"), []string{"chain: intact"})
				s.applied(t, vaultAs("after", "create", obj{"note": "one"}))
				s.ok(t, "verify")
			})
		}
	}
}

// TestNoHead_Promote: from one, and to one.
func TestNoHead_Promote(t *testing.T) {
	from, to := promoteTarget(t), promoteTarget(t)
	id := appendAcceptedProposalAfter(t, from, "payments", mustHead(t, core.Open(from)), []core.IntentSource{
		{Kind: "document", Ref: sdkResolveTSEntryPath, ContentHash: sdkResolveTSContentHash},
	}).ID
	for _, root := range []string{to, from} {
		lost := filepath.Join(root, ".ubx", "ledger.lock")
		head, err := os.ReadFile(lost)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(lost); err != nil {
			t.Fatal(err)
		}
		if _, err := runUbx(t, nil, "promote", id, "--from", from, "--to", to); exitCode(err) != 2 || !strings.Contains(errText(err), core.ErrNoLedgerHead.Error()) {
			t.Errorf("%v", err)
		}
		writeFile(t, lost, string(head))
	}
}

// TestNoHead_EveryTool of a server that runs while the head goes. Then it can't be
// started, with the name of the stack or without.
func TestNoHead_EveryTool(t *testing.T) {
	for _, where := range []string{"directory", "remote"} {
		t.Run(where, func(t *testing.T) {
			s := hasB(t, where)
			h := s.served(t)
			newest := loseHead(t, s)
			before := inStore(t, s)
			calls := map[string][]obj{
				"apply":   {{"proposal_hash": newest}},
				"history": {{}},
				"plan": {
					{"change": obj{"resources": []any{}}, "summary": "x"},
					{"settings": obj{}, "summary": "x"},
					{"restore": obj{"to": newest}, "summary": "x"},
					{"reconcile": obj{"address": vaultAddr, "action": "keep"}, "summary": "x"},
				},
				"scan":   {{}, {"address": vaultAddr}},
				"schema": {{}, {"type": "fake_vault"}},
				"stacks": {{}},
				"state":  {{}, {"address": vaultAddr}},
				"why":    {{"subject": newest}, {"subject": vaultAddr}},
			}
			tools, err := h.session.ListTools(t.Context(), nil)
			if err != nil || len(tools.Tools) != len(calls) {
				t.Fatalf("there are %d tools, and %d are tried (%v)", len(tools.Tools), len(calls), err)
			}
			for tool, tries := range calls {
				for _, args := range tries {
					if tool != "stacks" {
						args["stack"] = "payments"
					}
					res := callTool(t, h.session, tool, args)
					text := toolTextContent(t, res)
					if !res.IsError || !strings.Contains(text, core.ErrNoLedgerHead.Error()) || !strings.Contains(text, newest) {
						t.Errorf("%s %v: %s", tool, args, text)
					}
				}
			}
			if got := changed(before, inStore(t, s)); len(got) > 0 {
				t.Errorf("the tools changed %q", got)
			}
			for _, serve := range []string{s.at, "payments=" + s.at} {
				if _, err := runUbx(t, nil, "mcp", "--serve", serve); err == nil || !strings.Contains(errText(err), newest) {
					t.Errorf("mcp --serve %s: %v", serve, err)
				}
			}
		})
	}
}

// TestNoHead_StoreGCKeepsTheChain of a ledger that has its head back, and none of
// the other objects that said what comes after what.
func TestNoHead_StoreGCKeepsTheChain(t *testing.T) {
	s := hasB(t, "remote")
	newest := loseHead(t, s)
	orphan := storeGCFixtureOrphan(t, ledgerstore.New(s.bucket), newest, "orphan")
	if _, err := s.run(t, "store", "gc", "--yes"); exitCode(err) != 2 {
		t.Errorf("without a head, gc ends with %v", err)
	}
	restoreHead(t, s, newest)
	before := inStore(t, s)
	s.ok(t, "store", "gc", "--yes")
	if got := changed(before, inStore(t, s)); len(got) != 1 || !strings.Contains(got[0], orphan.ID) {
		t.Errorf("gc changed %q, and only %s is an orphan", got, orphan.ID)
	}
}

// TestNoHead_Reset: it starts over, and only if it is told to. What was there is kept.
func TestNoHead_Reset(t *testing.T) {
	s := hasB(t, "directory")
	newest := loseHead(t, s)
	before := snapshot(t, s.root)
	_, err := s.run(t, "init", "--reset-ledger")
	if exitCode(err) != 2 {
		t.Errorf("%v", err)
	}
	saysAll(t, "the refusal", errText(err), []string{newest, "--force"})
	if got := changed(before, snapshot(t, s.root)); len(got) > 0 {
		t.Errorf("it changed %q", got)
	}

	s.ok(t, "init", "--reset-ledger", "--force")
	kept, err := filepath.Glob(filepath.Join(s.root, "ledger-before-*", "proposals", newest+".prop.json"))
	if err != nil || len(kept) != 1 {
		t.Errorf("the old entries are at %q (%v)", kept, err)
	}
	s.approve(t, s.settings("1.4.0", "1.4.0", core.ProviderSettings{"region": "eu-west-1"}))
	s.ok(t, "verify")
}
