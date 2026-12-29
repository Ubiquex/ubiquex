package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gocloud.dev/blob/memblob"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// UBI-363, ADR 0015: another program can run the MCP server with parts of its
// own. These are such parts. None of them is one that ubx has.

// ownChannel is an approval.Channel without a page.
type ownChannel struct {
	lookup   approval.Lookup
	accepted approval.Accepted
	declined approval.Decline
}

func (c *ownChannel) Request(stack, hash string) (approval.Handle, error) {
	return approval.Handle{Stack: stack, ProposalHash: hash, URL: "https://approve.example/" + stack + "/" + hash, Method: core.MethodLoopback}, nil
}

// approve is what the channel does when its human approves.
func (c *ownChannel) approve(hash string) error {
	ctx := context.Background()
	pend, err := c.lookup(ctx, "payments", hash)
	if err != nil {
		return err
	}
	defer pend.Close()
	if pend.Draft == nil {
		return fmt.Errorf("nothing to approve: %+v", pend)
	}
	rendered, _, err := pend.Ledger.StageRender(pend.Draft)
	if err != nil {
		return err
	}
	if err := pend.Accept(ctx, rendered); err != nil {
		return err
	}
	c.accepted("payments", hash)
	return nil
}

func (c *ownChannel) decline(hash, reason string) error {
	return c.declined(context.Background(), "payments", hash, approval.Declined{Reason: reason})
}

// ownPlans is an approval.Plans that outlives a server: it has everything as
// text, as a database would. fail has an error for each method that is to fail,
// and give changes what Get returns.
type ownPlans struct {
	mu    sync.Mutex
	rows  []string
	added []string
	fail  map[string]error
	give  func(hash string, plan []byte) []byte
}

type ownRow struct {
	Stack, Hash, Plan string
	Answer            *approval.Answer
}

func (o *ownPlans) failing(method string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.fail == nil {
		o.fail = map[string]error{}
	}
	o.fail[method] = err
}

// with has do change the rows of one stack, unless method is to fail.
func (o *ownPlans) with(method, stack string, do func(mine []ownRow) []ownRow) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.fail[method]; err != nil {
		return err
	}
	var mine []ownRow
	var out []string
	for _, text := range o.rows {
		var r ownRow
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			return err
		}
		if r.Stack == stack {
			mine = append(mine, r)
		} else {
			out = append(out, text)
		}
	}
	for _, r := range do(mine) {
		text, err := json.Marshal(r)
		if err != nil {
			return err
		}
		out = append(out, string(text))
	}
	o.rows = out
	return nil
}

func waits(hash string) func(ownRow) bool {
	return func(r ownRow) bool { return r.Answer == nil && r.Hash == hash }
}

func (o *ownPlans) Add(_ context.Context, stack, hash string, plan []byte) error {
	return o.with("Add", stack, func(rows []ownRow) []ownRow {
		o.added = append(o.added, hash)
		rows = slices.DeleteFunc(rows, waits(hash))
		for _, r := range rows {
			if r.Answer != nil && r.Hash == hash {
				r.Answer.Again = true
			}
		}
		return append(rows, ownRow{Stack: stack, Hash: hash, Plan: string(plan)})
	})
}

func (o *ownPlans) Get(_ context.Context, stack, hash string) (plan []byte, ok bool, err error) {
	err = o.with("Get", stack, func(rows []ownRow) []ownRow {
		if i := slices.IndexFunc(rows, waits(hash)); i >= 0 {
			plan, ok = []byte(rows[i].Plan), true
		}
		return rows
	})
	if ok && o.give != nil {
		plan = o.give(hash, plan)
	}
	return plan, ok, err
}

func (o *ownPlans) Waiting(_ context.Context, stack string) (hashes []string, err error) {
	err = o.with("Waiting", stack, func(rows []ownRow) []ownRow {
		for _, r := range rows {
			if r.Answer == nil {
				hashes = append(hashes, r.Hash)
			}
		}
		return rows
	})
	return hashes, err
}

func (o *ownPlans) Remove(_ context.Context, stack, hash string) error {
	return o.with("Remove", stack, func(rows []ownRow) []ownRow { return slices.DeleteFunc(rows, waits(hash)) })
}

func (o *ownPlans) Decline(_ context.Context, stack string, a approval.Answer) (ok bool, err error) {
	err = o.with("Decline", stack, func(rows []ownRow) []ownRow {
		if ok = slices.ContainsFunc(rows, waits(a.Hash)); !ok {
			return rows
		}
		return append(slices.DeleteFunc(rows, waits(a.Hash)), ownRow{Stack: stack, Hash: a.Hash, Answer: &a})
	})
	return ok, err
}

func (o *ownPlans) Answers(_ context.Context, stack string) (answers []approval.Answer, err error) {
	err = o.with("Answers", stack, func(rows []ownRow) []ownRow {
		for _, r := range rows {
			if r.Answer != nil {
				answers = append(answers, *r.Answer)
			}
		}
		return rows
	})
	return answers, err
}

// ownLedger is a core.LedgerStore, for one stack, that keeps a second apply out.
type ownLedger struct {
	core.LedgerStore
	held  atomic.Bool
	locks atomic.Int32
}

func newOwnLedger(t *testing.T) *ownLedger {
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { bucket.Close() })
	return &ownLedger{LedgerStore: ledgerstore.New(bucket)}
}

func (l *ownLedger) LockApply() (func(), error) {
	if !l.held.CompareAndSwap(false, true) {
		return nil, core.ErrApplyRunning
	}
	l.locks.Add(1)
	return func() { l.held.Store(false) }, nil
}

func (l *ownLedger) ledger() *core.Ledger { return core.OpenStore(l) }

// ownSecrets has the values by stack and name. err is what it fails with.
type ownSecrets struct {
	values map[string]string
	err    error
	asked  atomic.Int32
}

func (s *ownSecrets) Value(_ context.Context, stack, name string, _ SecretSource) (string, bool, error) {
	s.asked.Add(1)
	if s.err != nil {
		return "", false, s.err
	}
	v, ok := s.values[stack+"/"+name]
	return v, ok, nil
}

const vaultValue = "Made-up-from-a-vault"

// ownServer is a server for the stack payments whose four parts are the test's.
// The stack's root has a config and nothing else.
type ownServer struct {
	changeHarness
	channel *ownChannel
	plans   *ownPlans
	ledger  *ownLedger
	secrets *ownSecrets
	open    atomic.Int32 // ledgers opened and not closed
}

func newOwnServer(t *testing.T) *ownServer {
	t.Helper()
	t.Setenv("FAKEPROVIDER_MODE", "ok-v6")
	ensureFakeProviderStateDir(t)
	root := t.TempDir()
	writeConfig(t, root, "stack = \"payments\"\n\n[provider]\npath = \""+fakeProviderBinary+"\"\n\n[secrets]\ndb_password = { env = \"UBX_TEST_NOBODY_SETS_THIS\" }\n")
	s := &ownServer{plans: &ownPlans{}, ledger: newOwnLedger(t), secrets: &ownSecrets{values: map[string]string{"payments/db_password": vaultValue}}}
	s.root = root
	s.start(t)
	return s
}

// start starts a server over the stack, with the same parts: the first, or
// another process beside it or after it.
func (s *ownServer) start(t *testing.T) {
	t.Helper()
	parts := serverParts{
		Approval: func(lookup approval.Lookup, accepted approval.Accepted, decline approval.Decline) (approval.Channel, error) {
			s.channel = &ownChannel{lookup, accepted, decline}
			return s.channel, nil
		},
		Plans: s.plans,
		Ledger: func(_ context.Context, stack string) (core.LedgerStore, func() error, error) {
			if stack != "payments" {
				return nil, nil, fmt.Errorf("no ledger for %s", stack)
			}
			s.open.Add(1)
			return s.ledger, func() error { s.open.Add(-1); return nil }, nil
		},
		Secrets: s.secrets,
	}
	served, channel, err := serveWith([]string{s.root}, parts, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	served.startTimer = noTime
	s.served = served
	fromServer, toServer := mcp.NewInMemoryTransports()
	ended := make(chan error, 1)
	ctx, stop := context.WithCancel(context.Background())
	go func() { ended <- serveMCP(ctx, served, channel, fromServer) }()
	t.Cleanup(func() { stop(); <-ended })
	s.session, err = mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, nil).Connect(context.Background(), toServer, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.session.Close() })
}

// nothingHappened is that hash is not in the ledger and nothing was applied.
func (s *ownServer) nothingHappened(t *testing.T, hash string) {
	t.Helper()
	if _, err := s.ledger.ledger().Read(hash); !errors.Is(err, core.ErrProposalNotFound) {
		t.Errorf("the ledger has %s: %v", hash, err)
	}
	if got := madeAtProvider(t); got != "" {
		t.Errorf("the provider holds %q", got)
	}
}

// TestParts_AllFourOwn: a server whose four parts are another program's plans a
// change, has it approved and applies it, and has another declined. Nothing of
// ubx's own parts takes part.
func TestParts_AllFourOwn(t *testing.T) {
	s := newOwnServer(t)
	p := s.plan(t, change("add b", widget("create", "b", ref("db_password"))))
	if p.SecretsNotSet != nil || p.ApprovalURL != "https://approve.example/payments/"+p.ProposalHash {
		t.Errorf("%+v", p)
	}
	if err := s.channel.approve(p.ProposalHash); err != nil {
		t.Fatal(err)
	}
	if out := s.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Fatalf("%+v", out)
	}
	if got := atProvider(t, "b"); !strings.Contains(got, vaultValue) {
		t.Errorf("the provider has %q", got)
	}
	if n := s.ledger.locks.Load(); n < 1 || s.ledger.held.Load() {
		t.Errorf("the ledger's own lock was taken %d time(s), and is held: %v", n, s.ledger.held.Load())
	}
	if attempts, err := s.ledger.ledger().ApplyAttempts(p.ProposalHash); err != nil || len(attempts) != 1 {
		t.Errorf("%d attempts, %v", len(attempts), err)
	}

	no := s.plan(t, createWidget("c"))
	if err := s.channel.decline(no.ProposalHash, "not in this account"); err != nil {
		t.Fatal(err)
	}
	if got := s.applyError(t, no.ProposalHash); got != "not applied: "+saysDeclined+"The reason they gave: not in this account" {
		t.Errorf("%s", got)
	}
	if err := s.channel.approve(no.ProposalHash); err == nil {
		t.Error("approved after it was declined")
	}

	if w := s.why(t, obj{"subject": p.ProposalHash}); w.Verdict != verdictApproved {
		t.Errorf("why: %+v", w)
	}
	if w := s.why(t, obj{"subject": no.ProposalHash}); w.Verdict != verdictDeclined {
		t.Errorf("why: %+v", w)
	}
	for _, own := range []string{"ledger", ".ubx/ledger.lock", ".ubx/salt", ".ubx/apply.lock"} {
		if _, err := os.Stat(filepath.Join(s.root, own)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is there, so ubx's own ledger was used: %v", own, err)
		}
	}
	if n := s.open.Load(); n != 0 {
		t.Errorf("%d ledgers were left open", n)
	}
}

// TestParts_ApplyRunsElsewhere: the lock of a ledger store keeps this server
// from applying while another process does.
func TestParts_ApplyRunsElsewhere(t *testing.T) {
	s := newOwnServer(t)
	p := s.plan(t, createWidgetB)
	if err := s.channel.approve(p.ProposalHash); err != nil {
		t.Fatal(err)
	}
	s.ledger.held.Store(true)
	saysAll(t, "apply", s.applyError(t, p.ProposalHash), []string{"not applied", core.ErrApplyRunning.Error()})
	if got := madeAtProvider(t); got != "" {
		t.Errorf("the provider holds %q", got)
	}
	s.ledger.held.Store(false)
	if out := s.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
}

// TestParts_PlansOutliveTheServer: a plan that one server made waits in the
// next, with the answer that a human gave in between. A call that waits in one
// process learns of an answer given in another when its wait is over.
func TestParts_PlansOutliveTheServer(t *testing.T) {
	s := newOwnServer(t)
	yes, no, later := s.plan(t, createWidgetB), s.plan(t, createWidget("c")), s.plan(t, createWidget("d"))
	if err := s.channel.decline(no.ProposalHash, "no"); err != nil {
		t.Fatal(err)
	}
	before := s.channel
	s.start(t)
	if got := s.applyError(t, no.ProposalHash); !strings.HasSuffix(got, "The reason they gave: no") {
		t.Errorf("%s", got)
	}

	wait := func(hash string, answer func() error) applyAnswer {
		t.Helper()
		w := s.timed()
		s.served.byName["payments"].waits.opened(hash)
		call := applying(context.Background(), s.session, hash)
		w.hasBegun(t)
		if err := answer(); err != nil {
			t.Fatal(err)
		}
		w.expire <- time.Time{}
		return answerOf(t, call)
	}
	requireRefused(t, wait(later.ProposalHash, func() error { return before.decline(later.ProposalHash, "not now") }),
		"not applied: "+saysDeclined+"The reason they gave: not now")
	requireOutcome(t, wait(yes.ProposalHash, func() error { return before.approve(yes.ProposalHash) }), outcomeApplied)
}

// TestParts_AnotherPlanIsRefused: the store gives another plan than the one
// asked for, or changes it. Nobody is asked to approve it, nobody can, and why
// says what is wrong.
func TestParts_AnotherPlanIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		give func(other []byte) func(string, []byte) []byte
		says string
	}{
		"another plan": {func(other []byte) func(string, []byte) []byte {
			return func(string, []byte) []byte { return other }
		}, "it was edited or corrupted after it was made"},
		"a changed plan": {func([]byte) func(string, []byte) []byte {
			return func(_ string, plan []byte) []byte {
				return bytes.Replace(plan, []byte("widget-b"), []byte("widget-x"), 1)
			}
		}, "it was edited or corrupted after it was made"},
		"another stack's plan": {func([]byte) func(string, []byte) []byte {
			return func(_ string, plan []byte) []byte {
				return bytes.Replace(plan, []byte(`"stack": "payments"`), []byte(`"stack": "billing"`), 1)
			}
		}, `is for stack "billing", not "payments"`},
		"nothing that can be read": {func([]byte) func(string, []byte) []byte {
			return func(string, []byte) []byte { return []byte("{") }
		}, "unexpected end of JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newOwnServer(t)
			other, p := s.plan(t, createWidget("a")), s.plan(t, createWidgetB)
			data, ok, err := s.plans.Get(t.Context(), "payments", other.ProposalHash)
			if !ok || err != nil {
				t.Fatal(ok, err)
			}
			s.plans.give = c.give(data)
			for who, err := range map[string]error{"approving": s.channel.approve(p.ProposalHash), "declining": s.channel.decline(p.ProposalHash, "")} {
				if err == nil || !strings.Contains(err.Error(), c.says) {
					t.Errorf("%s: %v", who, err)
				}
			}
			saysAll(t, "apply", s.applyError(t, p.ProposalHash), []string{"not applied: nothing was changed", c.says})
			if w := s.why(t, obj{"subject": p.ProposalHash}); w.Verdict != verdictUnapproved || !strings.Contains(w.VerdictWhy, c.says) {
				t.Errorf("why: %+v", w)
			}
			s.nothingHappened(t, p.ProposalHash)
			s.nothingHappened(t, other.ProposalHash)
		})
	}
}

// TestParts_PlansFail: what cannot be read is never taken for "there is none",
// and what cannot be written is never said to have been done.
func TestParts_PlansFail(t *testing.T) {
	down := errors.New("the store is down")
	planned := func(t *testing.T) (*ownServer, string) {
		s := newOwnServer(t)
		return s, s.plan(t, createWidgetB).ProposalHash
	}
	planError := func(t *testing.T, s *ownServer) string {
		t.Helper()
		return callToolError(t, s.session, "plan", planArgs("payments", createWidget("c")))
	}

	t.Run("reading a plan", func(t *testing.T) {
		s, hash := planned(t)
		s.plans.failing("Get", down)
		for who, err := range map[string]error{"approving": s.channel.approve(hash), "declining": s.channel.decline(hash, "")} {
			if !errors.Is(err, down) || errors.Is(err, approval.ErrNotPending) {
				t.Errorf("%s: %v", who, err)
			}
		}
		saysAll(t, "apply", s.applyError(t, hash), []string{"not applied: nothing was changed, and whether a human has answered is not known", "could not be read", down.Error()})
		saysAll(t, "why", callToolError(t, s.session, "why", obj{"stack": "payments", "subject": hash}), []string{down.Error()})
		saysAll(t, "plan", planError(t, s), []string{down.Error()})
		s.nothingHappened(t, hash)

		s.plans.failing("Get", nil)
		if err := s.channel.approve(hash); err != nil {
			t.Fatal(err)
		}
		s.plans.failing("Get", down)
		if out := s.apply(t, hash); out.Outcome != outcomeApplied {
			t.Errorf("what is approved is in the ledger, and needs no waiting plan: %+v", out)
		}
	})
	for _, method := range []string{"Get", "Answers"} {
		t.Run("while apply waits, "+method, func(t *testing.T) {
			s, hash := planned(t)
			s.served.byName["payments"].waits.opened(hash)
			w := s.timed()
			call := applying(t.Context(), s.session, hash)
			w.hasBegun(t)
			if method == "Answers" { // answered by another process
				if err := s.plans.Remove(t.Context(), "payments", hash); err != nil {
					t.Fatal(err)
				}
			}
			s.plans.failing(method, down)
			w.expire <- time.Time{}
			a := answerOf(t, call)
			requireRefused(t, a, "not applied: nothing was changed, and whether a human has answered is not known", down.Error())
			s.nothingHappened(t, hash)
		})
	}
	t.Run("reading the answers", func(t *testing.T) {
		s, hash := planned(t)
		if err := s.channel.decline(hash, "no"); err != nil {
			t.Fatal(err)
		}
		s.plans.failing("Answers", down)
		if err := s.channel.approve(hash); !errors.Is(err, down) || errors.Is(err, approval.ErrNotPending) {
			t.Errorf("approving: %v", err)
		}
		if err := s.channel.decline(hash, "no"); !errors.Is(err, down) {
			t.Errorf("declining: %v", err)
		}
		saysAll(t, "apply", s.applyError(t, hash), []string{"not applied", down.Error()})
		saysAll(t, "plan", planError(t, s), []string{down.Error()})
		s.nothingHappened(t, hash)
	})
	t.Run("keeping a plan", func(t *testing.T) {
		s, hash := planned(t)
		for method, says := range map[string]string{"Add": "so nobody can approve it", "Waiting": "could not be read"} {
			s.plans.failing(method, down)
			saysAll(t, method, planError(t, s), []string{says, down.Error()})
			s.plans.failing(method, nil)
		}
		if got := s.served.byName["payments"].waitingPlans(t); !slices.Equal(got, []string{hash}) {
			t.Errorf("%v wait", got)
		}
		files, err := filepath.Glob(filepath.Join(s.root, ".ubx", "plans", "*"))
		if err != nil || len(files) != 1 || !strings.Contains(files[0], hash) {
			t.Errorf("plan files: %v, %v", files, err)
		}
	})
	t.Run("keeping an answer", func(t *testing.T) {
		s, hash := planned(t)
		s.plans.failing("Decline", down)
		if err := s.channel.decline(hash, "no"); !errors.Is(err, down) {
			t.Fatalf("the human is told that they declined it: %v", err)
		}
		if got := s.applyError(t, hash); !strings.Contains(got, "the plan is still waiting") {
			t.Errorf("%s", got)
		}
		s.nothingHappened(t, hash)
	})
	t.Run("dropping a plan", func(t *testing.T) {
		s, hash := planned(t)
		s.plans.failing("Remove", down)
		if err := s.channel.approve(hash); err != nil {
			t.Fatalf("it is in the ledger, so it is approved: %v", err)
		}
		saysAll(t, "plan", planError(t, s), []string{"could not be dropped", down.Error()})
		if err := s.channel.approve(hash); err == nil {
			t.Error("approved twice")
		}
		if w := s.why(t, obj{"subject": hash}); w.Verdict != verdictApproved {
			t.Errorf("why: %+v", w)
		}
		if out := s.apply(t, hash); out.Outcome != outcomeApplied {
			t.Errorf("%+v", out)
		}
	})
}

// TestParts_PageSaysThatNothingWasDeclined: the page of ubx, with a store that
// does not keep the answer.
func TestParts_PageSaysThatNothingWasDeclined(t *testing.T) {
	root, _ := servedFixtureStack(t)
	plans := &ownPlans{}
	parts := ubxParts()
	parts.Plans = plans
	h := newChangeHarnessWith(t, parts, root)
	p := h.plan(t, createWidgetB)
	to, form := declineFormOf(t, p.ApprovalURL, "no")
	plans.failing("Decline", errors.New("the store is down"))
	if status, body := postApproval(t, to, form, nil); status != http.StatusInternalServerError || !strings.Contains(body, "Nothing was declined") || !strings.Contains(body, "the store is down") {
		t.Errorf("%d\n%s", status, body)
	}
	if _, body := getPage(t, p.ApprovalURL); !strings.Contains(body, "rendered_hash") {
		t.Errorf("the plan does not wait any more:\n%s", body)
	}
}

// TestParts_SecretsFail: with the value in the error itself, which says that it
// may be anywhere. plan makes no plan, apply applies nothing, and neither
// repeats the error.
func TestParts_SecretsFail(t *testing.T) {
	s := newOwnServer(t)
	withSecret := planArgs("payments", change("add b", widget("create", "b", ref("db_password"))))
	leak := fmt.Errorf("vault: 500 for %s", vaultValue)
	says := []string{"the value of the secret db_password could not be read"}
	noValue := func(what, text string) {
		t.Helper()
		if strings.Contains(text, vaultValue) || strings.Contains(text, "vault: 500") {
			t.Errorf("%s has it: %s", what, text)
		}
	}

	s.secrets.err = leak
	msg := callToolError(t, s.session, "plan", withSecret)
	saysAll(t, "plan", msg, append(says, "nothing was planned"))
	noValue("plan", msg)
	if got := s.served.byName["payments"].waitingPlans(t); len(got) != 0 {
		t.Errorf("%v wait", got)
	}

	s.secrets.err = nil
	var p planJSON
	callToolJSON(t, s.session, "plan", withSecret, &p)
	if err := s.channel.approve(p.ProposalHash); err != nil {
		t.Fatal(err)
	}
	s.secrets.err = leak
	msg = s.applyError(t, p.ProposalHash)
	saysAll(t, "apply", msg, append(says, "nothing was applied"))
	noValue("apply", msg)
	if got := madeAtProvider(t); got != "" {
		t.Errorf("the provider holds %q", got)
	}
	if attempts, err := s.ledger.ledger().ApplyAttempts(p.ProposalHash); err != nil || len(attempts) != 0 {
		t.Errorf("%d attempts, %v", len(attempts), err)
	}

	// A provider that can't be started may print its environment. What it says
	// is not passed on if the values can't be taken out of it.
	cleaned := newStackSecrets(s.served.byName["payments"].file.Config, s.secrets).Clean(t.Context(), fmt.Errorf("panic: %s", vaultValue))
	saysAll(t, "clean", cleaned.Error(), says)
	noValue("clean", cleaned.Error())

	s.secrets.err = nil
	if out := s.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
}

// TestParts_OnlyPlanAddsAPlan (ADR 0012): in the code one function adds a
// waiting plan, and one tool calls it. And none of the other tools adds one, nor
// does a human's answer.
func TestParts_OnlyPlanAddsAPlan(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	page, err := filepath.Glob(filepath.Join("..", "approval", "*.go"))
	if err != nil || len(page) == 0 {
		t.Fatal(page, err)
	}
	var adds, keeps, calls []string
	for _, f := range append(files, page...) {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range parsed.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch of, _ := sel.X.(*ast.Ident); {
				case sel.Sel.Name == "Add" && of != nil && of.Name == "plans", sel.Sel.Name == "Add" && of == nil && strings.HasSuffix(selectorName(sel.X), "Plans"):
					adds = append(adds, fn.Name.Name)
				case sel.Sel.Name == "keepPlan":
					keeps = append(keeps, fn.Name.Name)
				case sel.Sel.Name == "keepAs":
					calls = append(calls, fn.Name.Name)
				}
				return true
			})
		}
	}
	if !slices.Equal(adds, []string{"keepPlan"}) || !slices.Equal(keeps, []string{"keepAs"}) || !slices.Equal(calls, []string{"registerPlanTool"}) {
		t.Errorf("waiting plans are added in %v, which is called in %v, and that in %v", adds, keeps, calls)
	}

	s := newOwnServer(t)
	p, q := s.plan(t, createWidgetB), s.plan(t, createWidget("c"))
	added := []string{p.ProposalHash, q.ProposalHash}
	if !slices.Equal(s.plans.added, added) {
		t.Fatalf("added %v, want %v", s.plans.added, added)
	}
	if err := s.channel.decline(q.ProposalHash, ""); err != nil {
		t.Fatal(err)
	}
	callTool(t, s.session, "apply", obj{"stack": "payments", "proposal_hash": p.ProposalHash})
	if err := s.channel.approve(p.ProposalHash); err != nil {
		t.Fatal(err)
	}
	tools, err := s.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		args := map[string]obj{
			"stacks": {}, "state": {"stack": "payments"}, "schema": {"stack": "payments"}, "history": {"stack": "payments"}, "scan": {"stack": "payments"},
			"why":   {"stack": "payments", "subject": p.ProposalHash},
			"apply": {"stack": "payments", "proposal_hash": p.ProposalHash},
		}[tool.Name]
		if args == nil && tool.Name != "plan" {
			t.Errorf("no call for %s here: does it add a waiting plan?", tool.Name)
		}
		if args != nil {
			if res := callTool(t, s.session, tool.Name, args); res.IsError {
				t.Errorf("%s: %s", tool.Name, toolTextContent(t, res))
			}
		}
	}
	if !slices.Equal(s.plans.added, added) {
		t.Errorf("added %v, want %v", s.plans.added, added)
	}
}

func selectorName(x ast.Expr) string {
	if sel, ok := x.(*ast.SelectorExpr); ok {
		return sel.Sel.Name
	}
	return ""
}

// TestPlans: what approval.Plans asks for, of the one that ubx has and of the
// one these tests have.
func TestPlans(t *testing.T) {
	for name, plans := range map[string]approval.Plans{"memory": approval.NewMemoryPlans(), "own": &ownPlans{}} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			waiting := func(want ...string) {
				t.Helper()
				if got, err := plans.Waiting(ctx, "s"); err != nil || !slices.Equal(got, want) {
					t.Errorf("%v wait, want %v (%v)", got, want, err)
				}
			}
			decline := func(hash, reason string, want bool) {
				t.Helper()
				if ok, err := plans.Decline(ctx, "s", approval.Answer{Hash: hash, Change: "c", Declined: approval.Declined{Reason: reason}}); ok != want || err != nil {
					t.Errorf("declining %s: %v, %v", hash, ok, err)
				}
			}
			for _, h := range []string{"a", "b", "a"} {
				must(plans.Add(ctx, "s", h, []byte("plan "+h)))
			}
			must(plans.Add(ctx, "other", "x", nil))
			waiting("b", "a")
			if data, ok, err := plans.Get(ctx, "s", "a"); string(data) != "plan a" || !ok || err != nil {
				t.Errorf("%s %v %v", data, ok, err)
			}
			if _, ok, err := plans.Get(ctx, "s", "x"); ok || err != nil {
				t.Errorf("another stack's: %v %v", ok, err)
			}
			decline("a", "no", true)
			decline("a", "again", false)
			decline("x", "", false)
			must(plans.Remove(ctx, "s", "b"))
			must(plans.Remove(ctx, "s", "b"))
			waiting()
			must(plans.Add(ctx, "s", "a", []byte("plan a")))
			answers, err := plans.Answers(ctx, "s")
			if want := []approval.Answer{{Hash: "a", Change: "c", Declined: approval.Declined{Reason: "no"}, Again: true}}; err != nil || !slices.Equal(answers, want) {
				t.Errorf("%+v, %v", answers, err)
			}
		})
	}
}

// TestPlanWaits_Forgets: what a server knows about a plan goes with the plan,
// also if another process took it out, unless a call still waits.
func TestPlanWaits_Forgets(t *testing.T) {
	var w planWaits
	w.opened("gone")
	w.opened("waited for")
	_, done := w.join("waited for")
	w.opened("planned again")
	w.opened("still there")
	w.keep([]string{"still there", "planned again"}, false)
	for hash, want := range map[string]bool{"gone": false, "waited for": true, "planned again": false, "still there": true} {
		if got := w.byHash[hash] != nil; got != want {
			t.Errorf("%s: known %v, want %v", hash, got, want)
		}
	}
	done()
	w.keep([]string{"still there"}, true)
	if len(w.byHash) != 1 || !w.byHash["still there"].opened {
		t.Errorf("%v", w.byHash)
	}
	for range 3 {
		_, done := w.join("nobody planned this")
		done()
	}
	if len(w.byHash) != 1 {
		t.Errorf("a call for a plan that does not wait leaves something: %v", w.byHash)
	}
}
