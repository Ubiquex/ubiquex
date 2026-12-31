package cli

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-418: one call reads the ledger once, whatever it asks of it, and the next
// call reads it again.

// countedLedger counts what is read of the store that it is, by proposal.
type countedLedger struct {
	core.LedgerStore
	mu   sync.Mutex
	read ledgerReads
}

type ledgerReads struct{ entries, records, lists map[string]int }

func (c *countedLedger) count(in func(ledgerReads) map[string]int, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	in(c.read)[key]++
}

func (c *countedLedger) ReadProposal(ctx context.Context, id string) ([]byte, error) {
	c.count(func(r ledgerReads) map[string]int { return r.entries }, id)
	return c.LedgerStore.ReadProposal(ctx, id)
}

func (c *countedLedger) ReadApply(ctx context.Context, id string, attempt int64) ([]byte, error) {
	c.count(func(r ledgerReads) map[string]int { return r.records }, id)
	return c.LedgerStore.ReadApply(ctx, id, attempt)
}

func (c *countedLedger) ListApplyAttempts(ctx context.Context, id string) ([]int64, error) {
	c.count(func(r ledgerReads) map[string]int { return r.lists }, id)
	return c.LedgerStore.ListApplyAttempts(ctx, id)
}

// since returns the counts and starts again.
func (c *countedLedger) since() ledgerReads {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.read
	c.read = ledgerReads{map[string]int{}, map[string]int{}, map[string]int{}}
	return was
}

func most(counts map[string]int) int {
	return slices.Max(append(slices.Collect(maps.Values(counts)), 0))
}

// TestOneCall_ReadsTheLedgerOnce: each tool reads each entry and each apply record
// once, however many resources it looks at. The newest entry is read a few times more,
// to see whose ledger it is, and by those that ask for it by name.
func TestOneCall_ReadsTheLedgerOnce(t *testing.T) {
	const resources = 12
	s := newOwnServer(t)
	counted := &countedLedger{LedgerStore: s.ledger.LedgerStore}
	counted.since()
	s.ledger.LedgerStore = counted
	each := func(op, name string) obj {
		var all []any
		for i := range resources {
			all = append(all, obj{"type": "fake_widget", "name": "w" + strconv.Itoa(i), "op": op, "config": obj{"name": name + strconv.Itoa(i)}})
		}
		return obj{"resources": all}
	}
	shipped := func(intent obj) string {
		t.Helper()
		p := s.plan(t, intent)
		if err := s.channel.approve(p.ProposalHash); err != nil {
			t.Fatal(err)
		}
		if out := s.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
			t.Fatalf("%+v", out)
		}
		return p.ProposalHash
	}
	shipped(each("create", "a"))
	for i := range 3 {
		shipped(each("modify", "b"+strconv.Itoa(i)))
	}
	head := shipped(each("modify", "c"))
	chain, err := s.ledger.ledger().Chain()
	if err != nil {
		t.Fatal(err)
	}

	addr := "payments.fake_widget.w3"
	// newest is the entry whose own reads may be itself, and not older.
	check := func(what, newest string, call func(), older, itself int) {
		t.Helper()
		counted.since()
		call()
		read := counted.since()
		if n := read.entries[newest]; n > itself {
			t.Errorf("%s read the newest entry %d times", what, n)
		}
		for _, counts := range []map[string]int{read.entries, read.records, read.lists} {
			delete(counts, newest)
		}
		if len(read.entries) < len(chain)-1 || most(read.entries) > older {
			t.Errorf("%s read %d older entries, one of them %d times", what, len(read.entries), most(read.entries))
		}
		if most(read.records) > older || most(read.lists) > older {
			t.Errorf("%s read an older apply record %d times, and listed those of a proposal %d times", what, most(read.records), most(read.lists))
		}
	}
	tool := func(name string, args obj) func() {
		return func() {
			t.Helper()
			if res := callTool(t, s.session, name, args); res.IsError {
				t.Fatalf("%s: %s", name, toolTextContent(t, res))
			}
		}
	}
	for what, call := range map[string]func(){
		"stacks":            tool("stacks", obj{}),
		"state":             tool("state", obj{"stack": "payments"}),
		"state of one":      tool("state", obj{"stack": "payments", "address": addr}),
		"history":           tool("history", obj{"stack": "payments"}),
		"why of an entry":   tool("why", obj{"stack": "payments", "subject": head}),
		"why of an address": tool("why", obj{"stack": "payments", "subject": addr}),
		"scan":              tool("scan", obj{"stack": "payments"}),
		"plan":              tool("plan", planArgs("payments", each("modify", "d"))),
	} {
		check(what, head, call, 1, 4)
	}

	// An approval and an apply read some of it again: the apply when it has the lock, and
	// both to check the files that the change goes by (ADR 0009). There are more
	// resources than that, so a read for each would show. An apply reads its own record,
	// which is newest here, as it writes it.
	p := s.plan(t, each("modify", "e"))
	check("approve", p.ProposalHash, func() {
		if err := s.channel.approve(p.ProposalHash); err != nil {
			t.Fatal(err)
		}
	}, 5, 2)
	check("apply", p.ProposalHash, func() {
		if out := s.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
			t.Fatalf("%+v", out)
		}
	}, 6, 8)
}

// otherProcessVariable makes this test binary write to the ledger in the directory
// that it names, and end.
const otherProcessVariable = "UBX_TEST_WRITE_TO_LEDGER"

func writeAsOtherProcess(dir string) int {
	l := core.Open(dir)
	head, err := l.Head()
	if err == nil {
		p := stackChange("payments", head, "after-"+head[:8])
		if err = l.SetParent(p, head); err == nil {
			_, err = core.Accept(l, p)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func fromAnotherProcess(t *testing.T, dir string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), otherProcessVariable+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// secretsThen calls then, once, when it is asked for a secret. A plan does that when it
// has read the ledger, and before it is kept.
type secretsThen struct{ then func() }

func (s *secretsThen) Value(context.Context, string, string) (string, bool, error) {
	if then := s.then; then != nil {
		s.then = nil
		then()
	}
	return "made-up", true, nil
}

// TestAnotherProcess_WritesToTheLedger between two calls, and the second sees it.
// It writes during a plan, and nobody can approve that plan.
func TestAnotherProcess_WritesToTheLedger(t *testing.T) {
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	root, during := stackIn(t, "payments", secrets("db_password")), &secretsThen{}
	parts := ubxParts()
	parts.Secrets = during
	h := newChangeHarnessWith(t, parts, root)
	total := func() (out historyJSON) {
		t.Helper()
		callToolJSON(t, h.session, "history", obj{"stack": "payments"}, &out)
		return out
	}
	if out := total(); out.Total != 1 {
		t.Fatalf("%+v", out)
	}
	fromAnotherProcess(t, root)
	if out := total(); out.Total != 2 || historyIDs(out)[0] != ledgerHead(t, root) {
		t.Errorf("the next call does not see what was written: %+v", out)
	}

	before := ledgerHead(t, root)
	during.then = func() { fromAnotherProcess(t, root) }
	p := h.plan(t, change("add b", widget("create", "b", ref("db_password"))))
	now := ledgerHead(t, root)
	if on := h.waiting(t, "payments", p.ProposalHash).Parent; on != before || now == before {
		t.Fatalf("the plan is on %s. The ledger was at %s when it began, and is at %s now", on, before, now)
	}
	if status, page := h.submit(t, p); status != http.StatusConflict || !strings.Contains(page, "This plan is out of date") {
		t.Errorf("the approval of a plan that the ledger has moved past: %d\n%s", status, page)
	}
	if ledgerHead(t, root) != now {
		t.Error("it is in the ledger")
	}
	h.applyError(t, p.ProposalHash)
}
