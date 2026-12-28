package cli

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// UBI-364. A person can decline a plan on the approval page, and the agent
// hears that they did and why.

var declineForm = regexp.MustCompile(`(?s)<form class="decline" method="post" action="([^"]+)">(.*?)</form>`)

// declineFormOf is where the page's second form goes and what it submits,
// with reason typed into it. It fails if a browser would not submit the form as
// it is.
func declineFormOf(t *testing.T, pageURL, reason string) (string, url.Values) {
	t.Helper()
	_, body := getPage(t, pageURL)
	form := declineForm.FindStringSubmatch(body)
	if form == nil {
		t.Fatalf("the page has no form to decline:\n%s", body)
	}
	if strings.Contains(form[2], "required") || strings.Contains(form[2], "confirm_destroys") {
		t.Errorf("declining asks for more than a click:\n%s", form[2])
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		t.Fatal(err)
	}
	to, err := u.Parse(html.UnescapeString(form[1]))
	if err != nil {
		t.Fatal(err)
	}
	return to.String(), url.Values{
		"rendered_hash": {renderedHashField.FindStringSubmatch(form[2])[1]},
		"token":         {tokenField.FindStringSubmatch(form[2])[1]},
		"reason":        {reason},
	}
}

// decline does what a person does, and returns the page they see then.
func (h *changeHarness) decline(t *testing.T, p planJSON, reason string) string {
	t.Helper()
	to, form := declineFormOf(t, p.ApprovalURL, reason)
	if status, body := postApproval(t, to, form, nil); status != http.StatusSeeOther {
		t.Fatalf("declining: status %d\n%s", status, body)
	}
	status, body := getPage(t, p.ApprovalURL)
	if status != http.StatusOK || !strings.Contains(body, "Declined: a change to payments") {
		t.Fatalf("the page after declining: status %d\n%s", status, body)
	}
	return body
}

func (h *changeHarness) applyError(t *testing.T, hash string) string {
	t.Helper()
	return callToolError(t, h.session, "apply", obj{"stack": "payments", "proposal_hash": hash})
}

const saysDeclined = "the human declined this change on the approval page. Nothing was changed, and this plan can no longer be approved. Talk to them about what they want before you call plan again. "

// TestDecline_SaysWhy: the reason gets to the agent as it was written, line
// breaks and all, and the page shows it as text.
func TestDecline_SaysWhy(t *testing.T) {
	const reason = "Not \"b\", <b>c</b> & d.\nAsk {{.Hash}} on Monday: 5 € \\n"
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	saysAll(t, "next", p.Next, []string{"approve it there if it is right, or decline it", "If they declined it, apply says so and gives their reason"})
	getPage(t, p.ApprovalURL)
	saysAll(t, "apply before", h.applyError(t, p.ProposalHash), []string{"nobody has approved this change yet", "or decline it"})
	saysAll(t, "why before", h.why(t, obj{"subject": p.ProposalHash}).VerdictWhy, []string{"approves or declines it at approval_url"})

	// A browser sends line breaks so.
	page := h.decline(t, p, "  "+strings.ReplaceAll(reason, "\n", "\r\n")+"\r\n")
	if want := "<blockquote>" + html.EscapeString(reason) + "</blockquote>"; !strings.Contains(html.UnescapeString(page), html.UnescapeString(want)) || strings.Contains(page, "<b>c</b>") {
		t.Errorf("the page:\n%s", page)
	}
	if got, want := h.applyError(t, p.ProposalHash), "not applied: "+saysDeclined+"The reason they gave: "+reason; !strings.HasSuffix(got, want) {
		t.Errorf("apply:\n%s\nwant\n%s", got, want)
	}
	for _, subject := range []string{p.ProposalHash, p.ProposalHash[:12]} {
		w := h.why(t, obj{"subject": subject})
		if w.Verdict != verdictDeclined || w.VerdictWhy != saysDeclined+"The reason they gave: "+reason || w.ApprovalURL != "" || len(w.Records) != 0 || w.Subject.Proposal != p.ProposalHash {
			t.Errorf("why %s: %+v", subject, w)
		}
	}
}

// TestDecline_NeedsNoReasonAndNoTick: also for a plan that destroys something,
// which can't be approved without ticking a box.
func TestDecline_NeedsNoReasonAndNoTick(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, obj{"resources": []any{}, "destroys": []any{h.addr}})
	if _, body := getPage(t, p.ApprovalURL); !strings.Contains(body, `name="confirm_destroys" value="yes" required`) {
		t.Fatalf("fixture: approving needs no tick:\n%s", body)
	}
	if page := h.decline(t, p, " \r\n "); !strings.Contains(page, "No reason was given") {
		t.Errorf("%s", page)
	}
	if got := h.applyError(t, p.ProposalHash); !strings.HasSuffix(got, saysDeclined+"They gave no reason") {
		t.Errorf("apply: %s", got)
	}
}

// TestDecline_CannotBeApprovedAfter: not on the page, and not by `ubx ship`.
// The decline changes nothing under the stack root but the plan's own copy.
func TestDecline_CannotBeApprovedAfter(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	_, body := getPage(t, p.ApprovalURL)
	rh, token, _ := formOf(t, body)
	copied, err := os.ReadFile(planFilePath(h.root, p.ProposalHash))
	if err != nil || len(copied) == 0 {
		t.Fatal(err)
	}

	before := snapshot(t, h.root)
	const reason = "a reason to be found nowhere"
	h.decline(t, p, reason)
	status, body := postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil)
	if status != http.StatusConflict {
		t.Errorf("approving: status %d", status)
	}
	saysAll(t, "approving", body, []string{"This plan was declined before you approved it, so it was not approved and nothing was recorded in the ledger", reason})
	h.applyError(t, p.ProposalHash)
	h.why(t, obj{"subject": p.ProposalHash})

	after := snapshot(t, h.root)
	if got := changed(before, after); len(got) != 1 || !strings.Contains(got[0], p.ProposalHash) || !strings.Contains(got[0], "plans") {
		t.Errorf("declining changed %v, want only the plan's copy", got)
	}
	for path, content := range after {
		if strings.Contains(content, reason) {
			t.Errorf("the reason is in %s", path)
		}
	}
	if out, err := runUbx(t, nil, "ship", p.ProposalHash, "--yes", "--provider", fakeProviderBinary, "--ledger-dir", h.root); err == nil {
		t.Errorf("ubx ship took it:\n%s", out)
	}
	if _, err := core.Open(h.root).Read(p.ProposalHash); err == nil {
		t.Error("a declined plan is in the ledger")
	}
}

// TestDecline_ApprovedCannotBeDeclined: from a page that was open since before
// the approval. The page has no form for it any more.
func TestDecline_ApprovedCannotBeDeclined(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	to, form := declineFormOf(t, p.ApprovalURL, "too late")
	h.approve(t, p.ApprovalURL)
	status, body := postApproval(t, to, form, nil)
	if status != http.StatusConflict {
		t.Errorf("status %d", status)
	}
	saysAll(t, "the page", html.UnescapeString(body), []string{"This plan was approved before you declined it, so it was not declined", "tell the agent not to apply it", "Approved: a change to payments"})
	if _, body := getPage(t, p.ApprovalURL); declineForm.MatchString(body) {
		t.Error("the page of an approved plan has a form to decline")
	}
	if w := h.why(t, obj{"subject": p.ProposalHash}); w.Verdict != verdictApproved {
		t.Errorf("why: %+v", w)
	}
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("apply: %+v", out)
	}
}

// TestDecline_FirstAnswerStands: a second reason does not replace the first.
func TestDecline_FirstAnswerStands(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	to, form := declineFormOf(t, p.ApprovalURL, "first")
	h.decline(t, p, "first")
	if status, _ := postApproval(t, to, form, nil); status != http.StatusSeeOther {
		t.Errorf("a double click: status %d", status)
	}
	form.Set("reason", "second")
	status, body := postApproval(t, to, form, nil)
	if status != http.StatusConflict || !strings.Contains(body, "had been declined already") || !strings.Contains(body, "<blockquote>first<") {
		t.Errorf("another reason: status %d\n%s", status, body)
	}
	if got := h.applyError(t, p.ProposalHash); !strings.HasSuffix(got, "The reason they gave: first") {
		t.Errorf("%s", got)
	}
}

// TestDecline_ForgedIsRefused: a decline is held to what an approval is, and
// the token of the one is no good for the other.
func TestDecline_ForgedIsRefused(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	_, body := getPage(t, p.ApprovalURL)
	rh, approveToken, _ := formOf(t, body)
	to, good := declineFormOf(t, p.ApprovalURL, "no")
	with := func(token string) url.Values {
		return url.Values{"rendered_hash": {rh}, "token": {token}, "confirm_destroys": {"yes"}}
	}
	if approveToken == good.Get("token") {
		t.Error("both forms have one token")
	}
	for name, c := range map[string]struct {
		to      string
		form    url.Values
		headers map[string]string
	}{
		"no origin":                          {to, good, map[string]string{"Origin": ""}},
		"another origin":                     {to, good, map[string]string{"Origin": "https://evil.example"}},
		"no origin, as sandboxed pages send": {to, good, map[string]string{"Origin": "null"}},
		"a cross-site fetch":                 {to, good, map[string]string{"Sec-Fetch-Site": "cross-site"}},
		"no token":                           {to, with(""), nil},
		"the token for approving":            {to, with(approveToken), nil},
		"the token for declining, approving": {p.ApprovalURL, with(good.Get("token")), nil},
		"the token of another plan":          {strings.Replace(to, p.ProposalHash, strings.Repeat("a", 64), 1), good, nil},
	} {
		if status, body := postApproval(t, c.to, c.form, c.headers); status != http.StatusForbidden || !strings.Contains(body, "Nothing was recorded") {
			t.Errorf("%s: status %d\n%s", name, status, body)
		}
	}
	if w := h.why(t, obj{"subject": p.ProposalHash}); w.Verdict != verdictPending {
		t.Errorf("why: %+v", w)
	}
	if status, _ := postApproval(t, to, good, nil); status != http.StatusSeeOther {
		t.Errorf("the form itself: status %d", status)
	}
	// Somebody who reloads or types the address the form went to.
	if status, _ := getPage(t, to); status != http.StatusSeeOther {
		t.Errorf("GET %s: status %d", to, status)
	}
}

// TestDecline_LongReason: what a browser lets somebody type gets through, in
// any script. More is refused, and stays in the field.
func TestDecline_LongReason(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	if _, body := getPage(t, p.ApprovalURL); !strings.Contains(body, fmt.Sprintf(`maxlength="%d"`, approval.MaxReason)) {
		t.Errorf("the field has no limit:\n%s", body)
	}
	long := strings.Repeat("語", approval.MaxReason)
	to, form := declineFormOf(t, p.ApprovalURL, long+"!")
	status, body := postApproval(t, to, form, nil)
	if status != http.StatusBadRequest || !strings.Contains(body, "Nothing was declined: the reason has 1001 characters, and at most 1000 fit") || !strings.Contains(body, long+"!</textarea>") {
		t.Errorf("too long: status %d\n%.3000s", status, body)
	}
	if w := h.why(t, obj{"subject": p.ProposalHash}); w.Verdict != verdictPending {
		t.Errorf("why: %+v", w)
	}
	h.decline(t, p, long)
	if got := h.applyError(t, p.ProposalHash); !strings.HasSuffix(got, "The reason they gave: "+long) {
		t.Errorf("%s", got)
	}
}

// TestDecline_PlannedAgain: a plan's hash has the second it was made in, so the
// same change a second later is another plan. The agent is still told that a
// person declined it, and what they said last.
func TestDecline_PlannedAgain(t *testing.T) {
	const before = "The human declined this same change before, "
	nextSecond := func() { time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1010 * time.Millisecond))) }
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	h.decline(t, p, "not today")
	if other := h.plan(t, createWidget("c")); strings.Contains(p.Next+other.Next, before) {
		t.Errorf("next: %s\n%s", p.Next, other.Next)
	}

	nextSecond()
	again := h.plan(t, createWidgetB)
	if again.ProposalHash == p.ProposalHash {
		t.Fatal("fixture: the two have one hash")
	}
	saysAll(t, "next", again.Next, []string{before + `and gave this reason: "not today". If they have not asked for it since, tell them`})
	saysAll(t, "apply on the first", h.applyError(t, p.ProposalHash), []string{saysDeclined})
	getPage(t, again.ApprovalURL)
	saysAll(t, "apply on the second", h.applyError(t, again.ProposalHash), []string{"nobody has approved this change yet"})
	h.decline(t, again, "")

	// Also once the stack has moved on.
	h.apply(t, h.planApproved(t, createWidget("d")))
	nextSecond()
	third := h.plan(t, createWidgetB)
	saysAll(t, "next, the third time", third.Next, []string{before + "without giving a reason. "})
	h.approve(t, third.ApprovalURL)
	if out := h.apply(t, third.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
}

// waitsAgain declines p, and then makes the very same plan wait again, as plan
// does if it is called twice in one second.
func (h *changeHarness) waitsAgain(t *testing.T, p planJSON) {
	t.Helper()
	draft := readPlan(t, h.root, p.ProposalHash)
	h.decline(t, p, "no")
	if hash := h.pending(t, draft); hash != p.ProposalHash {
		t.Fatalf("%s, want %s", hash, p.ProposalHash)
	}
}

func TestDecline_TheVerySamePlanWaitsAgain(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	h.waitsAgain(t, p)
	if w := h.why(t, obj{"subject": p.ProposalHash}); w.Verdict != verdictPending {
		t.Errorf("why: %+v", w)
	}
	getPage(t, p.ApprovalURL)
	saysAll(t, "apply", h.applyError(t, p.ProposalHash), []string{"nobody has approved this change yet"})
	h.approve(t, p.ApprovalURL)
	if out := h.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
		t.Errorf("%+v", out)
	}
	if w := h.why(t, obj{"subject": p.ProposalHash}); w.Verdict != verdictApproved {
		t.Errorf("why: %+v", w)
	}
}

// TestDecline_WaitedAgainThenDropped: that it was declined is then not what
// became of it.
func TestDecline_WaitedAgainThenDropped(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	h.waitsAgain(t, p)
	h.planApproved(t, createWidget("c"))
	h.plan(t, createWidget("d")) // drops what the ledger has moved past
	saysAll(t, "apply", h.applyError(t, p.ProposalHash), []string{"has no plan " + p.ProposalHash})
}

// TestDecline_StalePlan: the stack has moved on since the page was opened, so
// the plan can't be approved. The person can still say no, and why.
func TestDecline_StalePlan(t *testing.T) {
	h := newChangeHarness(t)
	p := h.plan(t, createWidgetB)
	to, form := declineFormOf(t, p.ApprovalURL, "no")
	h.apply(t, h.planApproved(t, createWidget("b")))
	if status, _ := getPage(t, p.ApprovalURL); status != http.StatusConflict {
		t.Fatalf("fixture: the page still offers the plan: %d", status)
	}
	if status, body := postApproval(t, to, form, nil); status != http.StatusSeeOther {
		t.Errorf("status %d\n%s", status, body)
	}
	if got := h.applyError(t, p.ProposalHash); !strings.HasSuffix(got, "The reason they gave: no") {
		t.Errorf("%s", got)
	}
}

// TestDecline_IsForgotten: after enough others, and when the server stops.
func TestDecline_IsForgotten(t *testing.T) {
	h := newChangeHarness(t)
	var made []planJSON
	for i := range maxDeclinedPlans + 1 {
		p := h.plan(t, createWidget(fmt.Sprintf("w%d", i)))
		h.decline(t, p, fmt.Sprintf("no %d", i))
		made = append(made, p)
	}
	const forgotten = "Only plans made by this running server's plan tool are pending here"
	saysAll(t, "the oldest", h.applyError(t, made[0].ProposalHash), []string{forgotten})
	for i, p := range made[1:] {
		if got := h.applyError(t, p.ProposalHash); !strings.HasSuffix(got, fmt.Sprintf("The reason they gave: no %d", i+1)) {
			t.Errorf("%d: %s", i+1, got)
		}
	}
	to, form := declineFormOf(t, h.plan(t, createWidgetB).ApprovalURL, "")
	restarted := newChangeHarnessFor(t, h.root, h.addr)
	last := made[len(made)-1].ProposalHash
	saysAll(t, "after a restart", restarted.applyError(t, last), []string{forgotten})
	callToolError(t, restarted.session, "why", obj{"stack": "payments", "subject": last})
	// The page of the one that stopped can't decline anything here.
	if status, _ := postApproval(t, strings.Replace(to, h.page.URL(), restarted.page.URL(), 1), form, nil); status != http.StatusForbidden {
		t.Errorf("a form of the server that stopped: status %d", status)
	}
}

// TestDecline_AtTheSameTime: from two tabs. One of them wins, whatever is
// asked of the ledger and the server then says the same, and the other tab is
// told.
func TestDecline_AtTheSameTime(t *testing.T) {
	h := newChangeHarness(t)
	won := map[bool]int{}
	for i := range 24 {
		p := h.plan(t, createWidget(fmt.Sprintf("w%d", i)))
		_, body := getPage(t, p.ApprovalURL)
		rh, token, _ := formOf(t, body)
		to, form := declineFormOf(t, p.ApprovalURL, "no")

		var wg sync.WaitGroup
		var approving, declining struct {
			status int
			body   string
		}
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			approving.status, approving.body = postApproval(t, p.ApprovalURL, url.Values{"rendered_hash": {rh}, "token": {token}}, nil)
		}()
		go func() {
			defer wg.Done()
			<-start
			declining.status, declining.body = postApproval(t, to, form, nil)
		}()
		close(start)
		wg.Wait()

		_, err := core.Open(h.root).Read(p.ProposalHash)
		approved := err == nil
		won[approved]++
		w := h.why(t, obj{"subject": p.ProposalHash})
		if approved {
			if approving.status != http.StatusSeeOther || declining.status != http.StatusConflict || !strings.Contains(declining.body, "approved before you declined it") || w.Verdict != verdictApproved {
				t.Fatalf("%d, approved: approving %d, declining %d, why %s\n%s", i, approving.status, declining.status, w.Verdict, declining.body)
			}
			continue
		}
		if declining.status != http.StatusSeeOther || approving.status != http.StatusConflict || !strings.Contains(approving.body, "declined before you approved it") || w.Verdict != verdictDeclined {
			t.Fatalf("%d, declined: approving %d, declining %d, why %s\n%s", i, approving.status, declining.status, w.Verdict, approving.body)
		}
	}
	t.Logf("approved %d, declined %d", won[true], won[false])
}
