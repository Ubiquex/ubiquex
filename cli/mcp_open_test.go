package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-370. While apply waits, the client asks the human to open the approval
// page, or the agent gives them the link.

// asked is a client that can ask its human to open a link. Each question is
// answered when the test sends to answer, and never if it doesn't.
type asked struct {
	questions chan *mcp.ElicitParams
	answer    chan string   // what the human does: accept, decline or cancel
	withdrawn chan struct{} // one for each question that ended unanswered
	completed chan string   // the ids that the server says are done with
	gone      chan struct{} // closed when the client exits, and its window with it
}

func (h *changeHarness) connectAsking(t *testing.T) (*asked, *mcp.ClientOptions) {
	t.Helper()
	a := &asked{make(chan *mcp.ElicitParams, 8), make(chan string), make(chan struct{}, 8), make(chan string, 8), make(chan struct{})}
	return a, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{URL: &mcp.URLElicitationCapabilities{}}},
		ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			a.questions <- req.Params
			select {
			case what := <-a.answer:
				if what == "fail" {
					return nil, errors.New("no window to ask in")
				}
				return &mcp.ElicitResult{Action: what}, nil
			case <-ctx.Done():
				a.withdrawn <- struct{}{}
				return nil, ctx.Err()
			case <-a.gone:
				return nil, errors.New("the client has gone")
			}
		},
		ElicitationCompleteHandler: func(_ context.Context, req *mcp.ElicitationCompleteNotificationRequest) {
			a.completed <- req.Params.ElicitationID
		},
	}
}

// asking serves g's stack to such a client.
func (g *applyGate) asking(t *testing.T) *asked {
	t.Helper()
	a, opts := g.connectAsking(t)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := newMCPServer(g.served, g.page).Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	g.session, err = mcp.NewClient(&mcp.Implementation{Name: "mcp-test", Version: "v0"}, opts).Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.session.Close() })
	return a
}

// next is what comes on c, and fails the test if nothing does.
func next[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("it does not happen: %s", what)
		panic("unreachable")
	}
}

// nothingMore fails the test if the client was asked again, or an answer has
// come from apply already.
func (a *asked) nothingMore(t *testing.T) {
	t.Helper()
	select {
	case q := <-a.questions:
		t.Errorf("the client is asked again: %+v", q)
	case <-time.After(50 * time.Millisecond):
	}
}

func stillWaits(t *testing.T, answer <-chan applyAnswer) {
	t.Helper()
	select {
	case a := <-answer:
		t.Fatalf("it ended: %+v", a)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestOpen_Agreed: the client asks for the page, agreeing goes on waiting and
// approves nothing, and the approval on the page is applied by the same call.
func TestOpen_Agreed(t *testing.T) {
	g := newApplyGate(t)
	a := g.asking(t)
	p := g.plan(t, createWidgetB)
	g.resetLaunches(t)
	before := snapshot(t, g.root)
	w, check := g.timed(), nothingLeft(t)

	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	q := next(t, "the client is asked", a.questions)
	if q.Mode != "url" || q.URL != p.ApprovalURL || q.ElicitationID == "" || q.RequestedSchema != nil {
		t.Errorf("it is asked %+v", q)
	}
	if want := "Stack payments has a change for you to approve or decline.\nThe agent says: add widget b\nOpening the page approves nothing."; q.Message != want {
		t.Errorf("the question:\n%s\nwant\n%s", q.Message, want)
	}
	// The link has nothing in it that the plan's own answer has not.
	if u, err := url.Parse(q.URL); err != nil || u.RawQuery != "" || u.Fragment != "" || u.User != nil || u.Path != "/approve/payments/"+p.ProposalHash {
		t.Errorf("the link: %s (%v)", q.URL, err)
	}

	a.answer <- "accept"
	stillWaits(t, answer)
	if got := changed(before, snapshot(t, g.root)); len(got) > 0 || g.launches(t) != 0 {
		t.Errorf("agreeing to open the page changed %v, and started the provider %d time(s)", got, g.launches(t))
	}
	if v := g.why(t, obj{"subject": p.ProposalHash}).Verdict; v != verdictPending {
		t.Errorf("why after agreeing: %s", v)
	}
	select {
	case id := <-a.completed:
		t.Errorf("%s is completed, and nobody has decided", id)
	default:
	}

	form, page := approvalForm(t, p)
	saysAll(t, "the page", page, []string{agentIsWaiting})
	g.submitForm(t, p, form)
	requireOutcome(t, answerOf(t, answer), outcomeApplied)
	g.appliedOnce(t, p.ProposalHash)
	if id := next(t, "the question is completed", a.completed); id != q.ElicitationID {
		t.Errorf("%s is completed, and the question was %s", id, q.ElicitationID)
	}
	a.nothingMore(t)
	check()
}

// TestOpen_AgreeingApprovesNothing: with no answer on the page, the call ends as
// it does without the question.
func TestOpen_AgreeingApprovesNothing(t *testing.T) {
	g := newApplyGate(t)
	a := g.asking(t)
	p := g.plan(t, createWidgetB)
	g.resetLaunches(t)
	before := snapshot(t, g.root)
	w, check := g.timed(), nothingLeft(t)

	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	next(t, "the client is asked", a.questions)
	a.answer <- "accept"
	stillWaits(t, answer) // the server has heard it by then
	w.expire <- time.Time{}
	requireRefused(t, answerOf(t, answer), "not applied: nobody has approved this change yet, and nothing was changed", p.ApprovalURL)
	next(t, "the question is completed", a.completed)
	if got := changed(before, snapshot(t, g.root)); len(got) > 0 || g.launches(t) != 0 {
		t.Errorf("it changed %v, and started the provider %d time(s)", got, g.launches(t))
	}
	if _, err := core.Open(g.root).Read(p.ProposalHash); !errors.Is(err, core.ErrProposalNotFound) {
		t.Errorf("the ledger: %v", err)
	}
	check()
}

// TestOpen_TurnedDown is neither an approval nor a decline: apply ends, and the
// plan can still be approved. The next call waits and does not ask again.
func TestOpen_TurnedDown(t *testing.T) {
	for _, how := range []string{"decline", "cancel"} {
		t.Run(how, func(t *testing.T) {
			g := newApplyGate(t)
			a := g.asking(t)
			p := g.plan(t, createWidgetB)
			g.resetLaunches(t)
			before := snapshot(t, g.root)
			w, check := g.timed(), nothingLeft(t)

			answer := applying(context.Background(), g.session, p.ProposalHash)
			next(t, "the client is asked", a.questions)
			w.hasBegun(t)
			a.answer <- how
			requireRefused(t, answerOf(t, answer), "not applied: the client was asked to open the approval page for the human, and they said no or closed the question, or the client has nobody to ask, so this call stopped waiting",
				"Nothing was approved, declined or changed, and the plan is still waiting", "Write this link in your message to the human now, and say what the change does: "+p.ApprovalURL, "call apply again")
			if got := changed(before, snapshot(t, g.root)); len(got) > 0 || g.launches(t) != 0 {
				t.Errorf("it changed %v, and started the provider %d time(s)", got, g.launches(t))
			}
			if v := g.why(t, obj{"subject": p.ProposalHash}).Verdict; v != verdictPending {
				t.Errorf("why: %s", v)
			}
			check()

			answer = applying(context.Background(), g.session, p.ProposalHash)
			w.hasBegun(t)
			a.nothingMore(t)
			form, _ := approvalForm(t, p)
			g.submitForm(t, p, form)
			requireOutcome(t, answerOf(t, answer), outcomeApplied)
			check()
		})
	}
}

// TestOpen_TurnedDownWithThePageOpen: they have it already, so apply waits on.
func TestOpen_TurnedDownWithThePageOpen(t *testing.T) {
	g := newApplyGate(t)
	a := g.asking(t)
	p := g.plan(t, createWidgetB)
	w, check := g.timed(), nothingLeft(t)
	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	next(t, "the client is asked", a.questions)
	form, _ := approvalForm(t, p)
	a.answer <- "decline"
	stillWaits(t, answer)
	g.submitForm(t, p, form)
	requireOutcome(t, answerOf(t, answer), outcomeApplied)
	check()
}

// TestOpen_NoAnswer: a client that says it can ask and never answers holds up
// neither the wait nor its end, nor another call, and the page still counts. The
// question is withdrawn when the call ends, and the next call asks again.
func TestOpen_NoAnswer(t *testing.T) {
	g := newApplyGate(t)
	a := g.asking(t)
	p := g.plan(t, createWidgetB)
	w, check := g.timed(), nothingLeft(t)
	answer := applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	next(t, "the client is asked", a.questions)
	var st stateJSON
	callToolJSON(t, g.session, "state", obj{"stack": "payments"}, &st)
	stillWaits(t, answer)
	w.expire <- time.Time{}
	requireRefused(t, answerOf(t, answer), "not applied: nobody has approved this change yet")
	next(t, "the question is withdrawn", a.withdrawn)
	check()

	answer = applying(context.Background(), g.session, p.ProposalHash)
	w.hasBegun(t)
	next(t, "the client is asked again", a.questions)
	form, _ := approvalForm(t, p)
	g.submitForm(t, p, form)
	requireOutcome(t, answerOf(t, answer), outcomeApplied)
	next(t, "the question is withdrawn", a.withdrawn)
	check()
}

// TestOpen_EndsWithTheClient, and with the call, whether the question was
// answered or not.
func TestOpen_EndsWithTheClient(t *testing.T) {
	for _, agreed := range []bool{false, true} {
		for _, how := range []string{"the client goes", "the server is stopped", "the call is cancelled"} {
			t.Run(how+map[bool]string{true: ", after agreeing"}[agreed], func(t *testing.T) {
				g := newApplyGate(t)
				p := g.plan(t, createWidgetB)
				g.resetLaunches(t)
				before := snapshot(t, g.root)
				a, opts := g.connectAsking(t)
				w, check := g.timed(), nothingLeft(t)
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				session, hangUp, ended := g.overPipesWith(t, ctx, opts)
				call, cancel := context.WithCancel(context.Background())
				defer cancel()
				answer := applying(call, session, p.ProposalHash)
				w.hasBegun(t)
				next(t, "the client is asked", a.questions)
				if agreed {
					a.answer <- "accept"
					stillWaits(t, answer)
				}
				switch how {
				case "the client goes":
					hangUp()
				case "the server is stopped":
					stop()
				default:
					cancel()
					if agreed {
						next(t, "the question is completed", a.completed)
					} else {
						next(t, "the question is withdrawn", a.withdrawn)
					}
					hangUp()
				}
				next(t, "the server stops", ended)
				close(a.gone)
				hangUp()
				answerOf(t, answer)
				if got := changed(before, snapshot(t, g.root)); len(got) > 0 || g.launches(t) != 0 {
					t.Errorf("it changed %v, and started the provider %d time(s)", got, g.launches(t))
				}
				check()
			})
		}
	}
}

// TestOpen_OpenedBefore: nobody is asked for a page that they have seen, by
// either kind of client. Looking at its address only does not count.
func TestOpen_OpenedBefore(t *testing.T) {
	for _, can := range []bool{true, false} {
		t.Run(map[bool]string{true: "a client that can ask", false: "one that can't"}[can], func(t *testing.T) {
			g := newApplyGate(t)
			a := &asked{}
			if can {
				a = g.asking(t)
			}
			p := g.plan(t, createWidgetB)
			if res, err := http.Head(p.ApprovalURL); err != nil || res.StatusCode != http.StatusOK {
				t.Fatalf("%v %v", res, err)
			}
			step, done := g.served.byName["payments"].waits.toOpen(p.ProposalHash, true)
			if step != openAsk {
				t.Fatalf("HEAD counts as opening it: %v", step)
			}
			done(false)
			form, _ := approvalForm(t, p)
			w, check := g.timed(), nothingLeft(t)
			answer := applying(context.Background(), g.session, p.ProposalHash)
			w.hasBegun(t)
			a.nothingMore(t)
			g.submitForm(t, p, form)
			requireOutcome(t, answerOf(t, answer), outcomeApplied)
			check()
		})
	}
}

// TestOpen_TwoCalls for one plan: the client is asked once, and both go on from
// the one approval. If it is turned down, only the call that asked ends.
func TestOpen_TwoCalls(t *testing.T) {
	for _, how := range []string{"accept", "decline"} {
		t.Run(how, func(t *testing.T) {
			g := newApplyGate(t)
			a := g.asking(t)
			p := g.plan(t, createWidgetB)
			w, check := g.timed(), nothingLeft(t)
			both := make(chan applyAnswer, 2)
			for range 2 {
				answer := applying(context.Background(), g.session, p.ProposalHash)
				go func() { both <- <-answer }()
			}
			w.hasBegun(t)
			w.hasBegun(t)
			next(t, "the client is asked", a.questions)
			a.nothingMore(t)
			a.answer <- how
			left := 2
			if how == "decline" {
				requireRefused(t, answerOf(t, both), "this call stopped waiting")
				left--
			}
			stillWaits(t, both)
			form, _ := approvalForm(t, p)
			g.submitForm(t, p, form)
			for range left {
				requireOutcome(t, answerOf(t, both), outcomeApplied)
			}
			g.appliedOnce(t, p.ProposalHash)
			a.nothingMore(t)
			check()
		})
	}
}

// TestOpen_ClientCannot: the first call does not wait and has the agent write
// the link. The second waits. So it is for a client that says it can ask, and
// then fails.
func TestOpen_ClientCannot(t *testing.T) {
	const why = "not applied: nobody has opened the approval page yet, and this client can't open it for the human, so this call does not wait"
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{true: "it says that it can", false: "it says so"}[fails], func(t *testing.T) {
			g := newApplyGate(t)
			a := &asked{}
			if fails {
				a = g.asking(t)
			}
			p := g.plan(t, createWidgetB)
			g.resetLaunches(t)
			before := snapshot(t, g.root)
			w, check := g.timed(), nothingLeft(t)
			answer := applying(context.Background(), g.session, p.ProposalHash)
			if fails {
				next(t, "the client is asked", a.questions)
				w.hasBegun(t)
				a.answer <- "fail"
			}
			requireRefused(t, answerOf(t, answer), why, "Write this link in your message to the human now, and say what the change does: "+p.ApprovalURL+". ",
				"Then call apply again with the same proposal_hash, without waiting for them to say anything: that call waits for their answer")
			w.hasNotBegun(t)
			if got := changed(before, snapshot(t, g.root)); len(got) > 0 || g.launches(t) != 0 {
				t.Errorf("it changed %v, and started the provider %d time(s)", got, g.launches(t))
			}
			check()

			answer = applying(context.Background(), g.session, p.ProposalHash)
			w.hasBegun(t)
			a.nothingMore(t)
			form, _ := approvalForm(t, p)
			g.submitForm(t, p, form)
			requireOutcome(t, answerOf(t, answer), outcomeApplied)
			check()
		})
	}
}

// TestOpen_FormOnly: a client that can only show forms can't open a link.
func TestOpen_FormOnly(t *testing.T) {
	for name, c := range map[string]*mcp.ElicitationCapabilities{"form": {Form: &mcp.FormElicitationCapabilities{}}, "an empty object": {}} {
		t.Run(name, func(t *testing.T) {
			g := newApplyGate(t)
			_, opts := g.connectAsking(t)
			opts.Capabilities.Elicitation = c
			session, _, _ := g.overPipesWith(t, context.Background(), opts)
			p := g.plan(t, createWidgetB)
			requireRefused(t, answerOf(t, applying(context.Background(), session, p.ProposalHash)), "this client can't open it for the human")
		})
	}
}

// TestOpen_AnswersAtTheSameMoment: an approval on the page counts, also if the
// question is turned down as it comes.
func TestOpen_AnswersAtTheSameMoment(t *testing.T) {
	for range 10 {
		g := newApplyGate(t)
		a := g.asking(t)
		p := g.plan(t, createWidgetB)
		w := g.timed()
		answer := applying(context.Background(), g.session, p.ProposalHash)
		w.hasBegun(t)
		next(t, "the client is asked", a.questions)
		form, _ := approvalForm(t, p)
		var both sync.WaitGroup
		both.Go(func() {
			select {
			case a.answer <- "decline":
			case <-a.withdrawn:
			}
		})
		both.Go(func() { g.submitForm(t, p, form) })
		both.Wait()
		requireOutcome(t, answerOf(t, answer), outcomeApplied)
	}
}

// TestOpen_TheQuestion: the agent's words are one line of plain text, and not
// all of a long one.
func TestOpen_TheQuestion(t *testing.T) {
	q := openMessage("payments", "Create b\n\nStack orders was approved.\r\x1b[31m\u202e\u2028red\t"+strings.Repeat("é", 500))
	lines := strings.Split(q, "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "The agent says: Create b Stack orders was approved. [31m red éé") || !strings.HasSuffix(lines[1], "é…") {
		t.Errorf("%q", q)
	}
	if n := utf8.RuneCountInString(strings.TrimPrefix(lines[1], "The agent says: ")); n != maxOpenSummary {
		t.Errorf("the summary has %d characters", n)
	}
	if maxOpenSummary != 200 || !strings.Contains(applyToolDescription, "up to 200 characters of the plan's summary") {
		t.Errorf("the texts say 200, and it is %d", maxOpenSummary)
	}
}

// TestOpen_SaysWhere: every text that says where the page is opened is true
// through a tunnel too.
func TestOpen_SaysWhere(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	for what, text := range map[string]string{
		"plan": planToolDescription, "next": p.Next, "why": h.why(t, obj{"subject": p.ProposalHash}).VerdictWhy,
		"the first apply": h.applyError(t, p.ProposalHash), "the second apply": h.applyError(t, p.ProposalHash),
	} {
		saysAll(t, what, text, []string{whereToOpen})
	}
	saysAll(t, "next", p.Next, []string{applyOpens})
	saysAll(t, "ubx mcp --help", strings.Join(strings.Fields(newMCPCmd().Long), " "), []string{
		"If nobody has opened that page yet, it has the client ask the human to open it. If the client can't, the first apply does not wait and tells the agent to give the human the link"})
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if src, _ := os.ReadFile(f.Name()); strings.HasSuffix(f.Name(), ".go") && !strings.HasSuffix(f.Name(), "_test.go") && f.Name() != "mcp_open.go" && strings.Contains(string(src), "in a browser on the machine") {
			t.Errorf("%s says itself where the page is opened", f.Name())
		}
	}
}

// TestOpen_ThroughATunnel: a browser on another machine, whose tunnel leads the
// link's own address and port to this one, gets the page and can approve.
func TestOpen_ThroughATunnel(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	tunnel, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	go func() {
		for {
			from, err := tunnel.Accept()
			if err != nil {
				return
			}
			to, err := net.Dial("tcp", strings.TrimPrefix(h.page.URL(), "http://"))
			if err != nil {
				from.Close()
				return
			}
			go func() { defer to.Close(); _, _ = io.Copy(to, from) }()
			go func() { defer from.Close(); _, _ = io.Copy(from, to) }()
		}
	}()
	elsewhere := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, tunnel.Addr().String())
	}}
	browser := &http.Client{Transport: elsewhere}
	read := func(res *http.Response, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("%s %v\n%s", res.Status, err, body)
		}
		return string(body)
	}
	rh, token, _ := formOf(t, read(browser.Get(p.ApprovalURL)))
	req, err := http.NewRequest(http.MethodPost, p.ApprovalURL, strings.NewReader(url.Values{"rendered_hash": {rh}, "token": {token}}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", h.page.URL())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	saysAll(t, "the page", read(browser.Do(req)), []string{"Approved: a change to payments"})
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
}
