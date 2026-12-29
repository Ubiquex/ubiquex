package core

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestLedger_AnotherVersion: 2 and 3 are what a ledger from before v0.1.0 has, and
// those of an apply record end at 2. A higher number is one of a newer ubx.
// Nothing reads such an entry, and it is no finding of ubx verify: it says nothing
// about whether somebody changed the ledger.
func TestLedger_AnotherVersion(t *testing.T) {
	is := func(n int) string { return `"schema_version": ` + strconv.Itoa(n) }
	for _, c := range []struct {
		version         int
		proposal, apply error
	}{
		{0, ErrLedgerFromBefore, ErrLedgerFromBefore},
		{2, ErrLedgerFromBefore, ErrLedgerFromBefore},
		{3, ErrLedgerFromBefore, ErrApplyRecordNewerFormat},
		{4, ErrLedgerEntryNewerFormat, ErrApplyRecordNewerFormat},
	} {
		check := func(what string, err, want error) {
			t.Helper()
			if !errors.Is(err, want) || errors.Is(err, ErrCorruptLedgerEntry) || errors.Is(err, ErrLedgerEntryAltered) {
				t.Errorf("version %d, %s: %v, want %v", c.version, what, err, want)
			}
			if want != ErrLedgerFromBefore && (err == nil || !strings.Contains(err.Error(), "Upgrade ubx") || !strings.Contains(err.Error(), "schema_version is "+strconv.Itoa(c.version))) {
				t.Errorf("version %d, %s: %v", c.version, what, err)
			}
		}
		dir := t.TempDir()
		l := Open(dir)
		p, err := acceptIn(l, sampleProposal())
		if err != nil {
			t.Fatal(err)
		}
		rec, err := l.BeginApply(p.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.SealApply(rec, ApplySummary{Outcome: "applied"}); err != nil {
			t.Fatal(err)
		}
		rewrite := func(file string) {
			t.Helper()
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(string(b), is(1)); n != 1 {
				t.Fatalf("%s has the version %d times", file, n)
			}
			if err := os.WriteFile(file, []byte(strings.Replace(string(b), is(1), is(c.version), 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		applies, _ := filepath.Glob(filepath.Join(dir, "ledger", "applies", "*.json"))
		if len(applies) != 1 {
			t.Fatalf("apply records: %q", applies)
		}
		rewrite(applies[0])
		_, err = l.ApplyAttempts(p.ID)
		check("an apply record", err, c.apply)
		_, err = l.ReadApply(p.ID, 1)
		check("one apply record", err, c.apply)
		_, err = l.BeginApply(p.ID)
		check("another apply", err, c.apply)
		_, err = VerifyChain(l)
		check("ubx verify, an apply record", err, c.apply)

		rewrite(filepath.Join(dir, "ledger", "proposals", p.ID+".prop.json"))
		_, err = l.Read(p.ID)
		check("an entry", err, c.proposal)
		_, err = l.Chain()
		check("the chain", err, c.proposal)
		_, err = VerifyChain(l)
		check("ubx verify, an entry", err, c.proposal)
		check("CheckVersion", l.CheckVersion(), c.proposal)
	}
}

// TestLedger_FromBefore_OtherForm: the version is read first. What else an old
// entry has does not fit this ubx's types.
func TestLedger_FromBefore_OtherForm(t *testing.T) {
	dir := t.TempDir()
	id := strings.Repeat("ab", 32)
	for file, content := range map[string]string{
		filepath.Join("ledger", "proposals", id+".prop.json"): `{"schema_version": 3, "id": "` + id + `", "stack": "payments", "kind": "change",
			"delta": {"destroys": ["payments.fake_widget.a"], "modifies": {}}}`,
		filepath.Join(".ubx", "ledger.lock"): id,
	} {
		file = filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Open(dir).Read(id); !errors.Is(err, ErrLedgerFromBefore) {
		t.Errorf("Read: %v", err)
	}
	if _, err := VerifyChain(Open(dir)); !errors.Is(err, ErrLedgerFromBefore) {
		t.Errorf("VerifyChain: %v", err)
	}
}

// TestValidate_AnotherVersion: a plan of another ubx is not accepted.
func TestValidate_AnotherVersion(t *testing.T) {
	for _, version := range []int64{0, 2, 3, 4} {
		p := sampleProposal()
		p.SchemaVersion = version
		if err := Validate(p); !errors.Is(err, ErrInvalidProposal) || !strings.Contains(err.Error(), "Plan the change again") {
			t.Errorf("version %d: %v", version, err)
		}
	}
}
