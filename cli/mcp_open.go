package cli

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
)

// While apply waits, many clients show the human only that something is
// running, and not the approval link that the agent was given (UBI-370). So
// apply has the client ask them to open the page, if the client can: MCP calls
// that an elicitation in URL mode. Otherwise the first apply for a plan ends at
// once and has the agent write the link.
//
// What they answer to the client's question is not about the plan. Only the
// page decides that (ADR 0002).

// opener asks a human, through their client, to open an approval page.
type opener struct {
	// completed tells the client that what it was asked to open has served its
	// purpose. A client can leave its question on the screen until then.
	completed func(ctx context.Context, session *mcp.ServerSession, id string) error
}

// newOpener returns the opener for the sessions of server.
//
// The library knows the notice of completion, but this version has no function
// that sends one. A middleware is handed the library's own sender, which sends
// it. From v1.8.0 on there is ServerSession.NotifyElicitationComplete.
func newOpener(server *mcp.Server) *opener {
	var send mcp.MethodHandler
	server.AddSendingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		send = next
		return next
	})
	return &opener{completed: func(ctx context.Context, session *mcp.ServerSession, id string) error {
		_, err := send(ctx, "notifications/elicitation/complete", &mcp.ServerRequest[*mcp.ElicitationCompleteParams]{
			Session: session,
			Params:  &mcp.ElicitationCompleteParams{ElicitationID: id},
		})
		return err
	}}
}

// asker is an opener for one call of apply: for the client that made it, and
// with the pages of channel.
type asker struct {
	*opener
	session *mcp.ServerSession
	channel approval.Channel
}

// canOpen reports whether the client says that it can ask its human to open a
// link.
func (a asker) canOpen() bool {
	client := a.session.InitializeParams()
	return client != nil && client.Capabilities != nil && client.Capabilities.Elicitation != nil && client.Capabilities.Elicitation.URL != nil
}

// openAnswer is what became of asking the human to open the page.
type openAnswer int

const (
	openAgreed openAnswer = iota
	// openTurnedDown: they said no or closed the question, or the client did
	// for them, because it has nobody to ask.
	openTurnedDown
	// openFailed: the client said that it could ask, and could not.
	openFailed
)

// completeTimeout is how long the notice of completion may take.
const completeTimeout = 5 * time.Second

// ask has the client ask, and returns at once. A client may never answer, and
// then answer never has anything. The question ends when ctx does: it is
// withdrawn if nobody has answered it, and reported as completed if they agreed.
// Nothing waits for that, because a client may not even read it.
func (a asker) ask(ctx context.Context, stack, summary, url string) (answer <-chan openAnswer) {
	out := make(chan openAnswer, 1)
	go func() {
		id := rand.Text()
		res, err := a.session.Elicit(ctx, &mcp.ElicitParams{Mode: "url", Message: openMessage(stack, summary), URL: url, ElicitationID: id})
		switch {
		case ctx.Err() != nil:
			// Withdrawn, which can cross with an answer on its way.
		case err != nil:
			out <- openFailed
			return
		case res.Action != "accept":
			out <- openTurnedDown
			return
		default:
			out <- openAgreed
			<-ctx.Done()
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), completeTimeout)
		defer cancel()
		_ = a.completed(ctx, a.session, id)
	}()
	return out
}

// maxOpenSummary is how much of a plan's summary the question has, in
// characters. The page has all of it.
const maxOpenSummary = 200

// openMessage is the question. Clients cut long lines off, so each is short and
// has what matters first. The agent wrote summary, so it stays on its own line,
// which says whose words they are.
func openMessage(stack, summary string) string {
	return fmt.Sprintf("Stack %s has a change for you to approve or decline.\nThe agent says: %s\nOpening the page approves nothing.", oneLine(stack, maxOpenSummary), oneLine(summary, maxOpenSummary))
}

// oneLine is s as plain text on one line, with max characters at most.
func oneLine(s string, max int) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }), " ")
	if r := []rune(s); len(r) > max {
		return strings.TrimSpace(string(r[:max-1])) + "…"
	}
	return s
}

// whereToOpen follows a link to the approval page. The page is on the loopback
// interface, so what is somewhere else needs a tunnel.
const whereToOpen = "in a browser on the machine running ubx, or on another machine that has a tunnel to it"

// applyOpens is what plan says about that part of apply.
const applyOpens = "If nobody has opened the approval page by then, that call has your client ask them to open it, or it ends at once and has you write the link."

// notOpenedError ends a call of apply that did not wait, or stopped, because
// nobody has the page open and the client doesn't open it. why says which.
func notOpenedError(st *servedStack, channel approval.Channel, hash, why, then string) error {
	handle, err := channel.Request(st.Name, hash)
	if err != nil {
		return err
	}
	return fmt.Errorf("not applied: %s. Nothing was approved, declined or changed, and the plan is still waiting. "+
		"Write this link in your message to the human now, and say what the change does: %s. They open it %s, read the change, and approve or decline it there. You cannot approve it yourself. %s",
		why, handle.URL, whereToOpen, then)
}

// firstCallError is for a client that can't open a link.
func firstCallError(st *servedStack, channel approval.Channel, hash string) error {
	return notOpenedError(st, channel, hash,
		"nobody has opened the approval page yet, and this client can't open it for the human, so this call does not wait",
		"Then call apply again with the same proposal_hash, without waiting for them to say anything: that call waits for their answer")
}

// turnedDownError is for a human who did not want to open the page.
func turnedDownError(st *servedStack, channel approval.Channel, hash string) error {
	return notOpenedError(st, channel, hash,
		"the client was asked to open the approval page for the human, and they said no or closed the question, or the client has nobody to ask, so this call stopped waiting",
		"Ask them whether they want to look at it, and end your message there. Once they say so, call apply again with the same proposal_hash: that call waits for their answer, and does not ask to open the page again")
}
