package cli

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// UBI-366. apply waits for a human's answer, so that nobody has to go back to
// the agent and say "approved".

// waitTimer is the clock of the wait, which a test moves on by hand.
type waitTimer struct {
	begun  chan time.Duration // one for each wait that has begun
	expire chan time.Time
}

func (h *changeHarness) timed() *waitTimer {
	w := &waitTimer{begun: make(chan time.Duration, 8), expire: make(chan time.Time)}
	h.served.startTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
		w.begun <- d
		return w.expire, func() bool { return true }
	}
	return w
}

func (w *waitTimer) hasBegun(t *testing.T) {
	t.Helper()
	select {
	case d := <-w.begun:
		if d != 45*time.Second {
			t.Errorf("it waits for %s", d)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("apply does not wait")
	}
}

func (w *waitTimer) hasNotBegun(t *testing.T) {
	t.Helper()
	select {
	case <-w.begun:
		t.Error("apply waited")
	default:
	}
}

type applyAnswer struct {
	text    string
	isError bool
	err     error
}

// applying calls apply and does not wait for what it returns.
func applying(ctx context.Context, session *mcp.ClientSession, hash string) <-chan applyAnswer {
	out := make(chan applyAnswer, 1)
	go func() {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "apply", Arguments: obj{"stack": "payments", "proposal_hash": hash}})
		if err != nil {
			out <- applyAnswer{err: err}
			return
		}
		text := ""
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		out <- applyAnswer{text: text, isError: res.IsError}
	}()
	return out
}

func answerOf(t *testing.T, c <-chan applyAnswer) applyAnswer {
	t.Helper()
	select {
	case a := <-c:
		return a
	case <-time.After(20 * time.Second):
		t.Fatal("apply does not return")
		return applyAnswer{}
	}
}

func requireOutcome(t *testing.T, a applyAnswer, outcome string) {
	t.Helper()
	if a.err != nil || a.isError || !strings.Contains(a.text, `"outcome":"`+outcome+`"`) {
		t.Fatalf("want %s, got %+v", outcome, a)
	}
}

func requireRefused(t *testing.T, a applyAnswer, wants ...string) {
	t.Helper()
	if a.err != nil || !a.isError {
		t.Fatalf("want a refusal, got %+v", a)
	}
	saysAll(t, "apply", a.text, wants)
}

// nothingLeft returns a check that no goroutine is running that was not when
// nothingLeft was called.
func nothingLeft(t *testing.T) (check func()) {
	t.Helper()
	http.DefaultClient.CloseIdleConnections()
	before := runtime.NumGoroutine()
	return func() {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			http.DefaultClient.CloseIdleConnections()
			now := runtime.NumGoroutine()
			if now <= before {
				return
			}
			if time.Now().After(end) {
				buf := make([]byte, 1<<20)
				t.Errorf("%d goroutines, %d before:\n%s", now, before, buf[:runtime.Stack(buf, true)])
				return
			}
		}
	}
}

// besidesPlans is every file of the stack but the copies of its plans.
func besidesPlans(t *testing.T, root string) map[string]string {
	t.Helper()
	files := snapshot(t, root)
	for name := range files {
		if strings.HasPrefix(name, filepath.Join(".ubx", "plans")) {
			delete(files, name)
		}
	}
	return files
}

// approvalForm is what the page's button submits, read off the page now.
func approvalForm(t *testing.T, p planJSON) (form url.Values, page string) {
	t.Helper()
	_, page = getPage(t, p.ApprovalURL)
	rh, token, _ := formOf(t, page)
	return url.Values{"rendered_hash": {rh}, "token": {token}, "confirm_destroys": {"yes"}}, page
}

func (g *applyGate) appliedOnce(t *testing.T, hash string) {
	t.Helper()
	attempts, err := core.Open(g.root).ApplyAttempts(hash)
	if err != nil || len(attempts) != 1 || len(attempts[0].Resources) != 1 {
		t.Errorf("the ledger has %d applies of it (%v)", len(attempts), err)
	}
}

const agentIsWaiting = "The agent is waiting and will apply this as soon as you approve."

// TestApplyWaits_AndAppliesOnceApproved: one call, and nobody tells the agent
// anything. The page says what approving does while the agent waits.
func TestApplyWaits_AndAppliesOnceApproved(t *testing.T) {
	g := newApplyGate(t)
	p := g.plan(t, createWidgetB)
	saysAll(t, "next", p.Next, []string{"Say that first. Then call apply with stack payments and this proposal_hash, without waiting for them to say anything",
		"waits up to 45 seconds for their answer, and applies the change as soon as they approve it"})
	if _, page := approvalForm(t, p); strings.Contains(page, agentIsWaiting) {
		t.Error("the page says that the agent waits, and it does not")
	}
	g.resetLaunches(t)
	w, check := g.timed(), nothingLeft(t)

	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	form, page := approvalForm(t, p)
	saysAll(t, "the page", page, []string{"It does not record who. " + agentIsWaiting + " If you decline, the ledger records nothing.</p>"})
	if n := g.launches(t); n != 0 {
		t.Errorf("the provider was started %d time(s) while it waited", n)
	}
	if status, body := postApproval(t, p.ApprovalURL, form, nil); status != http.StatusSeeOther {
		t.Fatalf("approving: %d\n%s", status, body)
	}
	a := answerOf(t, answer)
	requireOutcome(t, a, outcomeApplied)
	saysAll(t, "apply", a.text, []string{core.LoopbackApprover, form.Get("rendered_hash")})
	if n := g.launches(t); n != 1 {
		t.Errorf("the provider was started %d time(s)", n)
	}
	g.appliedOnce(t, p.ProposalHash)
	_, page = getPage(t, p.ApprovalURL)
	saysAll(t, "the page after", page, []string{"The agent was waiting for this and went on to apply it by itself"})
	if strings.Contains(page, "tell it to call") {
		t.Errorf("the page sends the person to the agent:\n%s", page)
	}
	check()
}

func TestApplyWaits_EndsWithADecline(t *testing.T) {
	g := newApplyGate(t)
	p := g.plan(t, createWidgetB)
	getPage(t, p.ApprovalURL)
	g.resetLaunches(t)
	before := besidesPlans(t, g.root)
	w, check := g.timed(), nothingLeft(t)

	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	page := g.decline(t, p, "not on a Friday")
	a := answerOf(t, answer)
	requireRefused(t, a, "not applied: "+saysDeclined+"The reason they gave: not on a Friday")
	saysAll(t, "the page", page, []string{"The agent was waiting for your answer and has it, so you don't have to tell it. If you want the change after all"})
	if strings.Contains(page, "tell it that you declined") {
		t.Errorf("the page sends the person to the agent:\n%s", page)
	}
	if got := changed(before, besidesPlans(t, g.root)); len(got) > 0 || g.launches(t) != 0 {
		t.Errorf("it changed %v, and started the provider %d time(s)", got, g.launches(t))
	}
	check()

	// Nobody waits for this one.
	saysAll(t, "the page", g.decline(t, g.plan(t, createWidget("c")), ""), []string{"so tell it that you declined"})
}

// TestApplyWaits_NoAnswer: it says how to go on, and going on works. What is
// not an approval does not end the wait.
func TestApplyWaits_NoAnswer(t *testing.T) {
	g := newApplyGate(t)
	p := g.plan(t, createWidgetB)
	form, _ := approvalForm(t, p)
	g.resetLaunches(t)
	before := snapshot(t, g.root)
	w, check := g.timed(), nothingLeft(t)

	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	if status, _ := postApproval(t, p.ApprovalURL, form, map[string]string{"Origin": "https://evil.example"}); status != http.StatusForbidden {
		t.Errorf("a forged approval: %d", status)
	}
	select {
	case a := <-answer:
		t.Fatalf("it ended: %+v", a)
	case w.expire <- time.Time{}:
	}
	requireRefused(t, answerOf(t, answer), "not applied: nobody has approved this change yet, and nothing was changed", "waits up to 45 seconds for an answer, and none came",
		p.ApprovalURL, "You can call apply again with the same proposal_hash to go on waiting",
		"If this was the third such call without an answer, stop calling it and ask the human to tell you when they are done")
	if got := changed(before, snapshot(t, g.root)); len(got) > 0 || g.launches(t) != 0 {
		t.Errorf("it changed %v, and started the provider %d time(s)", got, g.launches(t))
	}
	if _, page := approvalForm(t, p); strings.Contains(page, agentIsWaiting) {
		t.Error("the page says that the agent still waits")
	}
	check()

	answer = applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	g.submitForm(t, p, form)
	requireOutcome(t, answerOf(t, answer), outcomeApplied)
	g.appliedOnce(t, p.ProposalHash)
}

// submitForm submits a form that was read off the page before.
func (h *changeHarness) submitForm(t *testing.T, p planJSON, form url.Values) {
	t.Helper()
	if status, body := postApproval(t, p.ApprovalURL, form, nil); status != http.StatusSeeOther {
		t.Fatalf("approving: %d\n%s", status, body)
	}
}

// TestApplyWaits_Cancelled: the client gave up on the call. An approval after
// that is recorded, and applies nothing until apply is called again.
func TestApplyWaits_Cancelled(t *testing.T) {
	g := newApplyGate(t)
	p := g.plan(t, createWidgetB)
	form, _ := approvalForm(t, p)
	g.resetLaunches(t)
	before := snapshot(t, g.root)
	w, check := g.timed(), nothingLeft(t)

	ctx, cancel := context.WithCancel(context.Background())
	answer := applying(ctx, g.session, p.ProposalHash)
	w.hasBegun(t)
	cancel()
	if a := answerOf(t, answer); a.err == nil {
		t.Fatalf("%+v", a)
	}
	// The client's call ends before the server has heard of it.
	eventually(t, "the server stops waiting", func() bool { return !g.served.byName["payments"].waits.awaited(p.ProposalHash) })
	check()
	if got := changed(before, snapshot(t, g.root)); len(got) > 0 {
		t.Errorf("it changed %v", got)
	}

	g.submitForm(t, p, form)
	_, page := getPage(t, p.ApprovalURL)
	saysAll(t, "the page", page, []string{"The agent can now apply it: tell it to call <code>apply</code>"})
	if attempts, _ := core.Open(g.root).ApplyAttempts(p.ProposalHash); len(attempts) != 0 || g.launches(t) != 0 {
		t.Errorf("%d applies, and the provider was started %d time(s)", len(attempts), g.launches(t))
	}
	if out := g.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
	w.hasNotBegun(t)
}

// TestApplyWaits_NobodyListens: if the call was cancelled, or the client has
// gone, an approval at the same moment does not start an apply.
func TestApplyWaits_NobodyListens(t *testing.T) {
	h := newChangeHarness(t)
	st := h.served.byName["payments"]
	p := h.plan(t, createWidgetB)
	data := planBytes(t, h.root, p.ProposalHash)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	closed := make(chan struct{})
	close(closed)
	for range 40 { // select takes any of what is ready
		for want, c := range map[string]struct {
			ctx      context.Context
			stopping chan struct{}
		}{
			"this call was cancelled": {cancelled, nil},
			"this server is stopping": {context.Background(), closed},
		} {
			h.served.stopping = c.stopping
			h.served.startTimer = func(time.Duration) (<-chan time.Time, func() bool) {
				st.planApproved(p.ProposalHash) // as an approval does
				return nil, func() bool { return true }
			}
			st.addPlan(t, p.ProposalHash, data)
			st.waits.opened(p.ProposalHash)
			if err := awaitAnswer(c.ctx, st, p.ProposalHash, &callWait{set: st.set}, asker{session: &mcp.ServerSession{}}); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("%v, want %q", err, want)
			}
		}
	}
}

// TestApplyWaits_EndsWhenThePlanIsDropped, which another plan can do in two
// ways.
func TestApplyWaits_EndsWhenThePlanIsDropped(t *testing.T) {
	for name, drop := range map[string]func(t *testing.T, g *applyGate){
		"enough newer plans": func(t *testing.T, g *applyGate) {
			for i := range maxWaitingPlans {
				g.plan(t, createWidget("w"+string(rune('a'+i))))
			}
		},
		"the ledger moved past it": func(t *testing.T, g *applyGate) {
			g.planApproved(t, createWidget("c"))
			g.plan(t, createWidget("d"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newApplyGate(t)
			p := g.plan(t, createWidgetB)
			getPage(t, p.ApprovalURL)
			w, check := g.timed(), nothingLeft(t)
			answer := applying(context.Background(), g.session, p.ProposalHash)
			w.hasBegun(t)
			drop(t, g)
			requireRefused(t, answerOf(t, answer), "stack payments has no plan "+p.ProposalHash, "Call plan again")
			if _, err := core.Open(g.root).Read(p.ProposalHash); err == nil {
				t.Error("it is in the ledger")
			}
			for _, e := range g.history(t, obj{}).Entries {
				if e.Outcome == outcomeApplied && e.ID != "" && e.Summary == "add widget b" {
					t.Errorf("it was applied: %+v", e)
				}
			}
			check()
		})
	}
}

// TestApplyWaits_ADeclineStandsForTheCall: also if the very same plan waits
// again before the call has looked. One that joins later waits for a new answer.
func TestApplyWaits_ADeclineStandsForTheCall(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	draft, data := readPlan(t, h.root, p.ProposalHash), planBytes(t, h.root, p.ProposalHash)
	st := h.served.byName["payments"]
	keep := func() {
		t.Helper()
		if _, _, err := st.keepPlan(context.Background(), core.Open(h.root), p.ProposalHash, draft, data); err != nil {
			t.Error(err)
		}
	}
	decline := func() {
		t.Helper()
		if ok, err := st.declinePlan(context.Background(), p.ProposalHash, approval.Declined{Reason: "no"}); !ok || err != nil {
			t.Error(ok, err)
		}
	}
	over, done := st.waits.join(p.ProposalHash)
	keep() // planned twice in one second: still the same wait
	select {
	case <-over:
		t.Fatal("planning it again ended the wait")
	default:
	}
	decline()
	keep()
	<-over
	later, doneLater := st.waits.join(p.ProposalHash)
	if d := done(); d == nil || d.Reason != "no" {
		t.Errorf("the call hears %v", d)
	}
	select {
	case <-later:
		t.Error("the later wait is over")
	default:
	}
	if !st.waits.awaited(p.ProposalHash) || doneLater() != nil || st.waits.awaited(p.ProposalHash) {
		t.Error("the later call is not one that waits for an answer")
	}

	h.served.startTimer = func(time.Duration) (<-chan time.Time, func() bool) {
		decline()
		keep()
		return nil, func() bool { return true }
	}
	st.waits.opened(p.ProposalHash)
	if err := awaitAnswer(context.Background(), st, p.ProposalHash, &callWait{set: st.set}, asker{session: &mcp.ServerSession{}}); err == nil || !strings.HasSuffix(err.Error(), "The reason they gave: no") {
		t.Errorf("apply hears %v", err)
	}
}

// TestApplyWaits_ForAReconcile: accepting one needs that no apply runs, and a
// call that waits is none.
func TestApplyWaits_ForAReconcile(t *testing.T) {
	for _, action := range []string{"keep", "undo", "gone"} {
		t.Run(action, func(t *testing.T) {
			h := vaultStack(t)
			vaultApplied(t, h, change("add b", vault("create", obj{"note": "one"})))
			if action == "gone" {
				removeInAPI(t, "b")
			} else {
				setInAPI(t, "note", "somebody's")
			}
			p := h.reconcile(t, strings.Replace(action, "gone", "keep", 1))
			getPage(t, p.ApprovalURL)
			w, check := h.timed(), nothingLeft(t)
			answer := applying(context.Background(), h.session, p.ProposalHash)
			w.hasBegun(t)
			_, page := getPage(t, p.ApprovalURL)
			if strings.Contains(page, agentIsWaiting) != (action != "keep") {
				t.Errorf("the page:\n%s", page)
			}
			if status, body := h.submit(t, p); status != http.StatusSeeOther {
				t.Fatalf("approving: %d\n%s", status, body)
			}
			a := answerOf(t, answer)
			if action == "keep" {
				requireOutcome(t, a, outcomeRecorded)
				saysAll(t, "apply", a.text, []string{"apply isn't needed, and did nothing"})
				saysAll(t, "the page before", page, []string{"It does not record who. That approval is all there is to it: the ledger then records what is there, no resource is touched, and nothing has to be applied. If you decline, the ledger records nothing.</p>"})
			} else {
				requireOutcome(t, a, outcomeApplied)
			}
			check()
		})
	}
}

// TestApplyWaits_TwoCalls for one plan: one applies it. The other waits for that
// and returns the same.
func TestApplyWaits_TwoCalls(t *testing.T) {
	for range 5 {
		g := newApplyGate(t)
		p := g.plan(t, createWidgetB)
		form, _ := approvalForm(t, p)
		w, check := g.timed(), nothingLeft(t)
		one, two := applying(context.Background(), g.session, p.ProposalHash), applying(context.Background(), g.session, p.ProposalHash)
		w.hasBegun(t)
		w.hasBegun(t)
		g.submitForm(t, p, form)
		a, b := answerOf(t, one), answerOf(t, two)
		requireOutcome(t, a, outcomeApplied)
		if a != b {
			t.Errorf("they return\n%+v\n%+v", a, b)
		}
		g.appliedOnce(t, p.ProposalHash)
		check()
	}
}

// TestApplyWaits_OtherCallsGoOn, an apply of another plan included.
func TestApplyWaits_OtherCallsGoOn(t *testing.T) {
	g := newApplyGate(t)
	other := g.planApproved(t, createWidget("c"))
	p := g.plan(t, createWidgetB)
	getPage(t, p.ApprovalURL)
	w := g.timed()
	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)

	var st stateJSON
	callToolJSON(t, g.session, "state", obj{"stack": "payments"}, &st)
	if len(st.Resources) == 0 {
		t.Errorf("%+v", st)
	}
	for _, name := range []string{"stacks", "history", "scan", "schema"} {
		args := obj{"stack": "payments"}
		if name == "stacks" {
			args = obj{}
		}
		if res := callTool(t, g.session, name, args); res.IsError {
			t.Errorf("%s: %s", name, toolTextContent(t, res))
		}
	}
	if v := g.why(t, obj{"subject": p.ProposalHash}).Verdict; v != verdictPending {
		t.Errorf("why: %s", v)
	}
	g.plan(t, createWidget("d"))
	if out := g.apply(t, other); out.Outcome != outcomeApplied {
		t.Errorf("another apply: %+v", out)
	}
	select {
	case a := <-answer:
		t.Fatalf("it ended: %+v", a)
	case w.expire <- time.Time{}:
	}
	requireRefused(t, answerOf(t, answer), "nobody has approved this change yet")
}

// TestApplyWaits_AcceptedElsewhere: the wait does not notice what another
// process accepts, and the call finds it when the wait is over. A call that
// comes after that does not wait.
func TestApplyWaits_AcceptedElsewhere(t *testing.T) {
	for _, by := range []string{"accept", "ship"} {
		t.Run(by, func(t *testing.T) {
			g := newApplyGate(t)
			p := g.plan(t, createWidgetB)
			getPage(t, p.ApprovalURL)
			w := g.timed()
			answer := applying(context.Background(), g.session, p.ProposalHash)
			w.hasBegun(t)
			args, outcome := []string{by, p.ProposalHash, "--ledger-dir", g.root}, outcomeApplied
			if by == "ship" {
				args, outcome = append(args, "--yes", "--provider", g.providerPath()), "already_applied"
			}
			ubx(t, args...)
			select {
			case a := <-answer:
				t.Fatalf("it noticed: %+v", a)
			case w.expire <- time.Time{}:
			}
			requireOutcome(t, answerOf(t, answer), outcome)
			g.appliedOnce(t, p.ProposalHash)
			if out := g.apply(t, p.ProposalHash); out.Outcome != "already_applied" {
				t.Errorf("%+v", out)
			}
			w.hasNotBegun(t)
		})
	}
}

// TestApplyWaits_OnlyForAPlanThatWaits: anything else is answered at once.
func TestApplyWaits_OnlyForAPlanThatWaits(t *testing.T) {
	g := newApplyGate(t)
	w := g.timed()
	saysAll(t, "no such plan", g.applyError(t, strings.Repeat("a", 64)), []string{"has no plan"})
	declined := g.plan(t, createWidget("c"))
	g.decline(t, declined, "no")
	saysAll(t, "a declined one", g.applyError(t, declined.ProposalHash), []string{"The reason they gave: no"})
	approved := g.planApproved(t, createWidgetB)
	if out := g.apply(t, approved); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
	w.hasNotBegun(t)
}

// overPipes serves h's stacks as `ubx mcp` does over stdin and stdout.
// hangUp is what a client that exits does. ended has what serveMCP returned.
func (h *changeHarness) overPipes(t *testing.T, ctx context.Context) (session *mcp.ClientSession, hangUp func(), ended <-chan error) {
	t.Helper()
	return h.overPipesWith(t, ctx, nil)
}

func (h *changeHarness) overPipesWith(t *testing.T, ctx context.Context, opts *mcp.ClientOptions) (session *mcp.ClientSession, hangUp func(), ended <-chan error) {
	t.Helper()
	fromClient, toServer := io.Pipe()
	fromServer, toClient := io.Pipe()
	out := make(chan error, 1)
	go func() {
		out <- serveMCP(ctx, h.served, h.page, &mcp.IOTransport{Reader: fromClient, Writer: toClient})
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, opts).Connect(context.Background(), &mcp.IOTransport{Reader: fromServer, Writer: toServer}, nil)
	if err != nil {
		t.Fatal(err)
	}
	hangUp = func() { toServer.Close(); fromServer.Close() }
	t.Cleanup(hangUp)
	return session, hangUp, out
}

// TestApplyWaits_EndsWithTheServer: when the client goes away, or the server is
// told to stop, it stops now and not when the wait would be over. An approval
// after that applies nothing. Until then the server answers other calls.
func TestApplyWaits_EndsWithTheServer(t *testing.T) {
	for _, how := range []string{"the client goes", "the server is stopped"} {
		t.Run(how, func(t *testing.T) {
			g := newApplyGate(t)
			p := g.plan(t, createWidgetB)
			form, _ := approvalForm(t, p)
			g.resetLaunches(t)
			before := snapshot(t, g.root)
			w, check := g.timed(), nothingLeft(t)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			session, hangUp, ended := g.overPipes(t, ctx)
			answer := applying(context.Background(), session, p.ProposalHash)
			w.hasBegun(t)
			var st stateJSON
			callToolJSON(t, session, "state", obj{"stack": "payments"}, &st)

			if how == "the client goes" {
				hangUp()
			} else {
				stop()
			}
			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatal("the server does not stop")
			}
			hangUp()
			answerOf(t, answer)
			if got := changed(before, snapshot(t, g.root)); len(got) > 0 {
				t.Errorf("it changed %v", got)
			}
			check()
			g.submitForm(t, p, form)
			if attempts, _ := core.Open(g.root).ApplyAttempts(p.ProposalHash); len(attempts) != 0 || g.launches(t) != 0 {
				t.Errorf("%d applies, and the provider was started %d time(s)", len(attempts), g.launches(t))
			}
		})
	}
}

// TestApplyWaits_RealTimer: a served set has one, and the texts name the time
// that is waited.
func TestApplyWaits_RealTimer(t *testing.T) {
	root, _ := servedFixtureStack(t)
	served, err := loadServedStacks([]string{root}, ubxParts(), os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	expired, stop := served.startTimer(time.Nanosecond)
	<-expired
	stop()
	if answerWait >= time.Minute {
		t.Errorf("it waits %s, and many clients give up after a minute", answerWait)
	}
	for what, text := range map[string]string{"apply": applyToolDescription, "ubx mcp --help": strings.Join(strings.Fields(newMCPCmd().Long), " ")} {
		saysAll(t, what, text, []string{"waits up to " + "45 seconds for the answer"})
	}
	if answerWait != 45*time.Second {
		t.Errorf("the texts say 45 seconds, and it is %s", answerWait)
	}
}
