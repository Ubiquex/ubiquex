package approval

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ubiquex/ubiquex/core"
)

// Loopback is the approval page `ubx mcp` serves on the loopback interface
// of its own machine (UBI-295).
//
// What it attests is presence: someone at this machine, with a browser,
// clicked approve. It records nothing about who, and the acceptance it
// writes says so (approver "loopback:presence").
//
// The page shows the stored render of the proposal and nothing the agent
// wrote outside it. Opening it stages the render (Ledger.StageRender:
// render, store, read back), and the page shows the bytes that were read
// back, so what the human sees is by construction what the ledger keeps.
// Approving submits the hash of those bytes, and core.AcceptFromLoopback
// refuses unless they are stored and are a render of this exact proposal.
//
// The human can also decline, with a reason or without (UBI-364). That is a
// form of its own, posted to /decline/, so nothing the approval form requires
// stands in its way. Nothing about it goes into the ledger. Of an approval and
// a decline of the same plan, the first one counts, and the other is told so.
//
// What it defends against, and what it does not:
//
//   - Another web page in the human's browser. A decision is a POST that must
//     carry an Origin naming this server, a same-origin Sec-Fetch-Site when
//     the browser sends one, and a token only the page itself carries: an
//     HMAC under a key generated per server process, never handed to the
//     agent. Cross-site form posts and fetches fail all three. A token is for
//     approving or for declining, and never for both.
//   - DNS rebinding. Every request must name this listener in its Host
//     header, as an IP or as localhost.
//   - Framing. The page forbids being framed, so it cannot be clickjacked.
//   - An agent with a shell on this machine is not stopped by any of this:
//     it can fetch the page and post the form like a browser does. The
//     claim is scoped accordingly. A change made through ubx carries a
//     record of what the approver saw; whether an agent can reach around
//     ubx is a question about what else it was given.
type Loopback struct {
	srv      *http.Server
	host     string // the listener, as host:port
	port     string
	base     string // "http://" + host
	secret   []byte
	lookup   Lookup
	accepted Accepted
	decline  Decline

	// deciding has a *sync.Mutex for each stack, held from looking at a plan
	// to having recorded what was decided about it.
	deciding sync.Map
}

// NewLoopback starts the page on listen, which must name a loopback IP
// ("127.0.0.1:0" picks a free port). It serves until Close.
func NewLoopback(listen string, lookup Lookup, accepted Accepted, decline Decline) (*Loopback, error) {
	h, _, err := net.SplitHostPort(listen)
	if err != nil {
		return nil, fmt.Errorf("approval listen address %q: %w", listen, err)
	}
	ip := net.ParseIP(h)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("approval listen address %q is not a loopback IP: the approval page is only ever served on this machine's loopback interface", listen)
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("approval page: listen on %s: %w", listen, err)
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		ln.Close()
		return nil, fmt.Errorf("approval page: generate key: %w", err)
	}
	host := ln.Addr().String()
	_, port, _ := net.SplitHostPort(host)
	l := &Loopback{
		host:     host,
		port:     port,
		base:     "http://" + host,
		secret:   secret,
		lookup:   lookup,
		accepted: accepted,
		decline:  decline,
	}
	l.srv = &http.Server{Handler: l, ReadHeaderTimeout: 10 * time.Second}
	go l.srv.Serve(ln)
	return l, nil
}

// URL is where the page is served.
func (l *Loopback) URL() string { return l.base }

// Close stops serving.
func (l *Loopback) Close() error { return l.srv.Close() }

// Request returns the handle for one pending proposal. It checks nothing
// about whether the proposal exists: the page does that when a human
// opens it, against whatever is true then.
func (l *Loopback) Request(stack, proposalHash string) (Handle, error) {
	if stack == "" {
		return Handle{}, errors.New("approval: stack is required")
	}
	if !core.IsHash(proposalHash) {
		return Handle{}, fmt.Errorf("approval: %q is not a 64-character hex proposal hash", proposalHash)
	}
	return Handle{
		Stack:        stack,
		ProposalHash: proposalHash,
		URL:          l.base + decisionPath(toApprove, stack, proposalHash),
		Method:       core.MethodLoopback,
	}, nil
}

func (l *Loopback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	// same-origin, not no-referrer: under no-referrer a browser sends
	// "Origin: null" on the page's own form POST, and approve requires an
	// Origin naming this server. Found by approving in a real browser; a
	// test that sets Origin by hand cannot see it. Nothing leaves this
	// origin either way.
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")

	if r.Host != l.host && r.Host != "localhost:"+l.port {
		l.fail(w, http.StatusMisdirectedRequest, "Wrong address", "This page is only served at "+l.base+".")
		return
	}
	what, stack, hash, ok := parseDecisionPath(r.URL.Path)
	if !ok {
		l.fail(w, http.StatusNotFound, "Not found", "There is nothing at this address. An approval link looks like "+l.base+"/approve/<stack>/<proposal hash>.")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if what == toDecline {
			// The page is at one address. This is where its second form goes.
			l.toPage(w, r, stack, hash)
			return
		}
		l.show(w, r, http.StatusOK, stack, hash, "", "")
	case http.MethodPost:
		if !l.fromPage(w, r, what, stack, hash) {
			return
		}
		if what == toDecline {
			l.declinePlan(w, r, stack, hash)
			return
		}
		l.approve(w, r, stack, hash)
	default:
		h.Set("Allow", "GET, POST")
		l.fail(w, http.StatusMethodNotAllowed, "Not allowed", "This page accepts GET and POST only.")
	}
}

// What a human can decide on the page: the first part of the path that a form
// is posted to, and what its token is for.
const (
	toApprove = "approve"
	toDecline = "decline"
)

func decisionPath(what, stack, hash string) string {
	return "/" + what + "/" + url.PathEscape(stack) + "/" + hash
}

func parseDecisionPath(p string) (what, stack, hash string, ok bool) {
	what, rest, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	if what != toApprove && what != toDecline {
		return "", "", "", false
	}
	escStack, hash, found := strings.Cut(rest, "/")
	if !found || !core.IsHash(hash) {
		return "", "", "", false
	}
	stack, err := url.PathUnescape(escStack)
	if err != nil || stack == "" {
		return "", "", "", false
	}
	return what, stack, hash, true
}

func (l *Loopback) toPage(w http.ResponseWriter, r *http.Request, stack, hash string) {
	http.Redirect(w, r, decisionPath(toApprove, stack, hash), http.StatusSeeOther)
}

func (l *Loopback) token(what, stack, hash, renderedHash string) string {
	m := hmac.New(sha256.New, l.secret)
	fmt.Fprintf(m, "%s\n%s\n%s\n%s", what, stack, hash, renderedHash)
	return hex.EncodeToString(m.Sum(nil))
}

// decide waits until nobody else is deciding about a plan of the stack.
// Only a request with a token gets here, so stack is one that is served.
func (l *Loopback) decide(stack string) (done func()) {
	mu, _ := l.deciding.LoadOrStore(stack, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// show renders the page for one proposal: the two forms while it is pending,
// the record once it is approved, and the answer once it is declined. reason
// is what is in the field for it already.
func (l *Loopback) show(w http.ResponseWriter, r *http.Request, status int, stack, hash, notice, reason string) {
	pend, err := l.lookup(r.Context(), stack, hash)
	if errors.Is(err, ErrNotPending) {
		l.noSuchPlan(w, stack, hash)
		return
	}
	if err != nil {
		l.fail(w, http.StatusConflict, "This plan cannot be approved", err.Error())
		return
	}
	defer pend.Close()

	if a := pend.Accepted; a != nil {
		data := pageData{Stack: stack, Hash: hash, Notice: notice, Approved: true, Awaited: pend.Awaited, Records: !a.Kind.NeedsApply(), Settings: a.Kind == core.KindSettings, Effect: pend.Effect, InTheWay: pend.InTheWay}
		if acc := a.Acceptance; acc != nil {
			data.Method = acc.Method
			data.Approvers = strings.Join(acc.Approvers, ", ")
			data.AcceptedAt = acc.AcceptedAt
			if acc.RenderedHash != "" {
				data.RenderedHash = acc.RenderedHash
				if b, hidden, rerr := pend.Ledger.ShownRender(a); rerr == nil {
					data.Render = string(b)
					data.Hidden = hidden
				} else {
					data.RenderError = rerr.Error()
				}
			}
		}
		l.page(w, status, data)
		return
	}

	if d := pend.Declined; d != nil {
		l.page(w, status, pageData{Stack: stack, Hash: hash, Notice: notice, Declined: true, Awaited: pend.Awaited, Reason: d.Reason})
		return
	}

	renderedHash, stored, err := pend.Ledger.StageRender(pend.Draft)
	if err != nil {
		l.fail(w, http.StatusInternalServerError, "This plan could not be rendered", err.Error())
		return
	}
	l.page(w, status, pageData{
		Stack:        stack,
		Hash:         hash,
		Notice:       notice,
		Render:       string(stored),
		RenderedHash: renderedHash,
		Token:        l.token(toApprove, stack, hash, renderedHash),
		DeclinePath:  decisionPath(toDecline, stack, hash),
		DeclineToken: l.token(toDecline, stack, hash, renderedHash),
		Reason:       reason,
		MaxReason:    MaxReason,
		Destroys:     len(pend.Draft.Delta.Destroys),
		Gone:         recordsGone(pend.Draft),
		Records:      !pend.Draft.Kind.NeedsApply(),
		Settings:     pend.Draft.Kind == core.KindSettings,
		Awaited:      pend.Awaited,
	})
	if pend.Shown != nil && r.Method != http.MethodHead {
		pend.Shown()
	}
}

func recordsGone(p *core.Proposal) bool {
	_, action, ok := p.Reconciles()
	return ok && action == core.ReconcileGone
}

// fromPage reads the form that r submits, and reports whether it is one that
// this server rendered for doing what, submitted from the page itself. If it
// is not, it has answered r.
func (l *Loopback) fromPage(w http.ResponseWriter, r *http.Request, what, stack, hash string) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	if r.Header.Get("Origin") != "http://"+r.Host || (site != "" && site != "same-origin") {
		l.fail(w, http.StatusForbidden, "Refused", "To "+what+" a plan, use the button on this page itself, in a browser. Nothing was recorded.")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		l.fail(w, http.StatusBadRequest, "Refused", "The form could not be read, or is too long. Nothing was recorded.")
		return false
	}
	renderedHash := r.PostForm.Get("rendered_hash")
	if !core.IsHash(renderedHash) || !hmac.Equal([]byte(r.PostForm.Get("token")), []byte(l.token(what, stack, hash, renderedHash))) {
		l.fail(w, http.StatusForbidden, "Refused", "This did not come from the form to "+what+" a plan on a page that this server rendered. Nothing was recorded. Reload the page and "+what+" again.")
		return false
	}
	return true
}

// declinePlan is what the page's second button does.
func (l *Loopback) declinePlan(w http.ResponseWriter, r *http.Request, stack, hash string) {
	// A browser submits a line break as CRLF, however it was typed.
	reason := strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(r.PostForm.Get("reason"), "\uFFFD"), "\r\n", "\n"))
	if n := utf8.RuneCountInString(reason); n > MaxReason {
		l.show(w, r, http.StatusBadRequest, stack, hash, fmt.Sprintf("Nothing was declined: the reason has %d characters, and at most %d fit. Shorten it and decline again.", n, MaxReason), reason)
		return
	}
	defer l.decide(stack)()
	switch err := l.decline(r.Context(), stack, hash, Declined{Reason: reason}); {
	case err == nil:
		l.toPage(w, r, stack, hash)
	case errors.Is(err, ErrAlreadyApproved):
		l.show(w, r, http.StatusConflict, stack, hash, "This plan was approved before you declined it, so it was not declined. An approved plan can't be declined. If you don't want it and it has not been applied yet, tell the agent not to apply it.", "")
	case errors.Is(err, ErrAlreadyDeclined):
		l.show(w, r, http.StatusConflict, stack, hash, "This plan had been declined already. That answer stands, and the reason you sent now was not kept.", "")
	case errors.Is(err, ErrNotPending):
		l.noSuchPlan(w, stack, hash)
	default:
		l.fail(w, http.StatusInternalServerError, "Nothing was declined", err.Error())
	}
}

func (l *Loopback) approve(w http.ResponseWriter, r *http.Request, stack, hash string) {
	renderedHash := r.PostForm.Get("rendered_hash")
	defer l.decide(stack)()
	pend, err := l.lookup(r.Context(), stack, hash)
	if errors.Is(err, ErrNotPending) {
		l.noSuchPlan(w, stack, hash)
		return
	}
	if err != nil {
		l.fail(w, http.StatusConflict, "This plan cannot be approved", err.Error())
		return
	}
	defer pend.Close()
	if pend.Accepted != nil {
		l.toPage(w, r, stack, hash)
		return
	}
	if pend.Declined != nil {
		l.show(w, r, http.StatusConflict, stack, hash, "This plan was declined before you approved it, so it was not approved and nothing was recorded in the ledger.", "")
		return
	}
	if n := len(pend.Draft.Delta.Destroys); n > 0 && !recordsGone(pend.Draft) && r.PostForm.Get("confirm_destroys") != "yes" {
		l.show(w, r, http.StatusOK, stack, hash, fmt.Sprintf("This change destroys %d resource(s). Tick the box confirming that before approving.", n), "")
		return
	}

	if err := pend.Accept(r.Context(), renderedHash); err != nil {
		switch {
		case errors.Is(err, core.ErrApplyRunning):
			l.fail(w, http.StatusConflict, "An apply is running", "Nothing was recorded. Another apply of stack "+stack+" is running, and it may change what this plan is about. Go back and approve again when it has ended.")
		case errors.Is(err, core.ErrStaleObservation):
			l.fail(w, http.StatusConflict, "This plan is out of date", "Nothing was recorded: "+err.Error()+". The agent does that, so tell it.")
		case errors.Is(err, core.ErrRenderMismatch):
			l.show(w, r, http.StatusOK, stack, hash, "This plan no longer renders to the page you approved, so nothing was recorded. Read the version below and approve again if it is right.", "")
		case errors.Is(err, core.ErrParentMismatch):
			l.fail(w, http.StatusConflict, "This plan is out of date",
				"Stack "+stack+" changed after this plan was made, so it can no longer be approved and nothing was recorded. Ask the agent to plan the change again.")
		default:
			l.fail(w, http.StatusInternalServerError, "Nothing was recorded", err.Error())
		}
		return
	}
	if l.accepted != nil {
		l.accepted(stack, hash)
	}
	l.toPage(w, r, stack, hash)
}

type pageData struct {
	Stack        string
	Hash         string
	Notice       string
	Render       string
	RenderError  string
	RenderedHash string
	Token        string
	Destroys     int
	Gone         bool // the one destroy only records that the resource is gone
	Records      bool // approving it is all there is to it
	Settings     bool // it records the stack's settings
	Effect       string
	InTheWay     string
	Awaited      bool // see Pending

	Approved   bool
	Hidden     bool // Render has a fingerprint where the approved page had a value
	Method     string
	Approvers  string
	AcceptedAt string

	DeclinePath  string
	DeclineToken string
	MaxReason    int
	Declined     bool
	Reason       string

	Title   string
	Message string
}

func (l *Loopback) page(w http.ResponseWriter, status int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = pageTemplate.Execute(w, d)
}

// noSuchPlan is the one answer for a hash that is not waiting here, whatever
// the reason.
func (l *Loopback) noSuchPlan(w http.ResponseWriter, stack, hash string) {
	l.fail(w, http.StatusNotFound, "No such plan",
		"Stack "+stack+" has no plan "+hash+" waiting for approval on this page. The page offers only plans that this running server made. "+
			"A waiting plan is lost when the server stops, so a restart causes this too, and so does a change to the stack since the plan was made, or enough newer plans for it. Ask the agent to plan the change again.")
}

func (l *Loopback) fail(w http.ResponseWriter, status int, title, message string) {
	l.page(w, status, pageData{Title: title, Message: message})
}

var pageTemplate = template.Must(template.New("approve").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{if .Title}}{{.Title}}{{else if .Approved}}Approved: {{.Stack}}{{else if .Declined}}Declined: {{.Stack}}{{else}}Approve a change to {{.Stack}}{{end}} · ubx</title>
<style>
  :root { color-scheme: light dark; --fg: #1a1a1a; --bg: #fafafa; --muted: #5a5a5a; --line: #d6d6d6; --warn: #8a3b00; --ok: #1d5c2a; }
  @media (prefers-color-scheme: dark) { :root { --fg: #e8e8e8; --bg: #161616; --muted: #a0a0a0; --line: #3a3a3a; --warn: #f0a060; --ok: #7fd18f; } }
  body { margin: 0; background: var(--bg); color: var(--fg); font: 16px/1.5 system-ui, sans-serif; }
  main { max-width: 60rem; margin: 0 auto; padding: 1.5rem 1rem 3rem; }
  h1 { font-size: 1.4rem; margin: 0 0 .5rem; }
  p { margin: .5rem 0; }
  .muted { color: var(--muted); }
  .notice { border-left: 4px solid var(--warn); padding: .5rem .75rem; margin: 1rem 0; }
  .ok { border-left: 4px solid var(--ok); padding: .5rem .75rem; margin: 1rem 0; }
  pre { border: 1px solid var(--line); padding: 1rem; font: 13px/1.45 ui-monospace, Menlo, monospace; white-space: pre-wrap; overflow-wrap: anywhere; }
  code { font: 13px ui-monospace, Menlo, monospace; word-break: break-all; }
  form { margin: 1.25rem 0; }
  label { display: block; margin: .75rem 0; }
  button { font: inherit; padding: .5rem 1.25rem; cursor: pointer; }
  .decline { border-top: 1px solid var(--line); padding-top: .5rem; }
  textarea { display: block; box-sizing: border-box; width: 100%; margin-top: .25rem; font: inherit; }
  blockquote { margin: .5rem 0; padding: .5rem .75rem; border: 1px solid var(--line); white-space: pre-wrap; overflow-wrap: anywhere; }
</style>
</head>
<body><main>
{{if .Title}}
  <h1>{{.Title}}</h1>
  <p>{{.Message}}</p>
{{else if .Approved}}
  <h1>Approved: a change to {{.Stack}}</h1>
  {{if .Notice}}<div class="notice"><p>{{.Notice}}</p></div>{{end}}
  <div class="ok"><p>This proposal is in the ledger as approved. {{if .Settings}}That was all there is to do: the ledger now has these settings. No resource was touched, and nothing has to be applied. {{.Effect}}{{else if .Records}}That was all there is to do: the ledger now records what is there. No resource was touched, and nothing has to be applied.{{else if .Awaited}}The agent was waiting for this and went on to apply it by itself, so you don't have to tell it. It knows how that went.{{else}}The agent can now apply it: tell it to call <code>apply</code> with this proposal hash.{{end}}</p></div>
  {{if .InTheWay}}<div class="notice"><p>{{.InTheWay}}</p></div>{{end}}
  <p class="muted">Proposal <code>{{.Hash}}</code><br>
  Approved via {{.Method}} by {{.Approvers}} at {{.AcceptedAt}}</p>
  {{if .Hidden}}<div class="notice"><p>The page that was approved had the value of a sensitive attribute on it. A fingerprint is shown here in its place. The value is still in the ledger's files, so it has to be rotated.</p></div>
  {{else if .RenderedHash}}<p class="muted">What was approved, exactly as shown at the time (rendered hash <code>{{.RenderedHash}}</code>):</p>{{end}}
  {{if .RenderError}}<div class="notice"><p>The stored page could not be read: {{.RenderError}}</p></div>{{end}}
  {{if .Render}}<pre>{{.Render}}</pre>{{end}}
{{else if .Declined}}
  <h1>Declined: a change to {{.Stack}}</h1>
  {{if .Notice}}<div class="notice"><p>{{.Notice}}</p></div>{{end}}
  <p>This plan was declined on this page. Nothing was changed, the ledger has no record of it, and it can no longer be approved.</p>
  {{if .Reason}}<p>The reason, which the agent gets as it is here:</p>
  <blockquote>{{.Reason}}</blockquote>{{else}}<p>No reason was given.</p>{{end}}
  <p>{{if .Awaited}}The agent was waiting for your answer and has it, so you don't have to tell it.{{else}}The agent hears about it when it next asks about this plan, so tell it that you declined.{{end}} If you want the change after all, ask the agent to plan it again.</p>
  <p class="muted">This is remembered only while the server that made the plan is running.</p>
  <p class="muted">Proposal <code>{{.Hash}}</code></p>
{{else}}
  <h1>Approve a change to {{.Stack}}</h1>
  <p>An agent proposed the change below. Nothing has been changed yet. If you approve, the ledger records that someone at this machine approved it, and what this page showed. It does not record who.{{if .Settings}} That approval is all there is to it: the ledger then has these settings, no resource is touched, and nothing has to be applied.{{else if .Records}} That approval is all there is to it: the ledger then records what is there, no resource is touched, and nothing has to be applied.{{else if .Awaited}} The agent is waiting and will apply this as soon as you approve.{{end}} If you decline, the ledger records nothing.</p>
  <p class="muted">Everything under "THE AUTHOR'S ACCOUNT, NOT CHECKED" was written by the agent. The sections above it are the change itself.</p>
  {{if .Notice}}<div class="notice"><p>{{.Notice}}</p></div>{{end}}
  <pre>{{.Render}}</pre>
  <form method="post">
    <input type="hidden" name="rendered_hash" value="{{.RenderedHash}}">
    <input type="hidden" name="token" value="{{.Token}}">
    {{if and .Destroys (not .Gone)}}<label><input type="checkbox" name="confirm_destroys" value="yes" required> This change destroys {{.Destroys}} resource(s), and I mean that.</label>{{end}}
    <button type="submit">Approve this change</button>
  </form>
  <form class="decline" method="post" action="{{.DeclinePath}}">
    <input type="hidden" name="rendered_hash" value="{{.RenderedHash}}">
    <input type="hidden" name="token" value="{{.DeclineToken}}">
    <label>If you don't want this change, you can say why. The agent gets this text, and it is not kept in the ledger. (Optional)
      <textarea name="reason" rows="3" maxlength="{{.MaxReason}}">
{{.Reason}}</textarea></label>
    <button type="submit">Decline</button>
  </form>
  <p class="muted">This plan waits here only while the server that made it is running. If that stops before you decide, ask the agent to plan the change again.</p>
  <p class="muted">Proposal <code>{{.Hash}}</code><br>Rendered hash <code>{{.RenderedHash}}</code></p>
{{end}}
</main></body>
</html>
`))
