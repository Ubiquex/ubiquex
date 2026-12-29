package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// answerWait is how long one call of apply waits: for a human to approve or
// decline a plan that nobody has answered yet (UBI-366), and for an earlier
// apply of the same proposal to end (UBI-368). Many clients give up on a tool
// call after 60 seconds.
const answerWait = 45 * time.Second

func startTimer(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// awaitAnswer waits until the plan with that hash has been answered or dropped,
// for answerWait at most. It returns at once if no such plan waits, or if
// the ledger has it already. An error means that apply has to stop. Without
// one the caller reads the ledger, whatever ended the wait: this says nothing
// about whether the plan was approved, and approves nothing.
//
// Nothing is held while it waits. Accepting a reconcile needs the apply lock,
// so a wait that had it would keep out the approval it waits for. The ledger is
// opened before only to see that there is something to wait for, and closed.
//
// Only this server's page wakes it. A plan that is accepted in another process,
// with `ubx accept` or `ubx ship`, is found when the wait is over, because the
// ledger is read then in any case. So is one that was declined in another
// process, if both have the same approval.Plans: that is asked after the ledger
// (notApprovedError). That can be up to answerWait later. It is
// not worth reading the ledger again and again for, which can be a remote one.
//
// If nobody has opened the page, it has the client ask the human to, or ends so
// that the agent gives them the link (mcp_open.go).
func awaitAnswer(ctx context.Context, st *servedStack, hash string, wait *callWait, by asker) error {
	over, done := st.waits.join(hash)
	p, ok, err := st.waitingPlan(ctx, hash)
	if err != nil {
		done()
		// An approved plan is applied from the ledger, and needs nothing else.
		if inLedger, _ := st.holds(ctx, hash); inLedger {
			return nil
		}
		return notApplied(err)
	}
	if !ok {
		done()
		return nil
	}
	if inLedger, err := st.approvable(ctx, hash); inLedger || err != nil {
		done()
		return err
	}
	step, asked := st.waits.toOpen(hash, by.canOpen())
	var answer <-chan openAnswer
	switch step {
	case openTell:
		done()
		return firstCallError(st, by.channel, hash)
	case openAsk:
		defer asked(false)
		handle, err := by.channel.Request(st.Name, hash)
		if err != nil {
			done()
			return err
		}
		asking, withdraw := context.WithCancel(ctx)
		defer withdraw()
		answer = by.ask(asking, st.Name, p.Intent.Summary, handle.URL)
	}
	notOpened := openAgreed
	for waiting := true; waiting; {
		select {
		case <-over:
			waiting = false
		case <-wait.over():
			wait.expired, waiting = true, false
		case <-ctx.Done():
			waiting = false
		case <-st.set.stopping:
			waiting = false
		case a := <-answer: // one at most
			if a != openAgreed && asked(true) {
				notOpened, waiting = a, false
			}
		}
	}
	declined := done()
	// Nobody is there to hear what an apply did, so none starts, even if the
	// approval came at the same moment. It stays in the ledger.
	if ctx.Err() != nil {
		return fmt.Errorf("not applied: this call was cancelled while it waited for the human's answer, and changed nothing: %w", ctx.Err())
	}
	select {
	case <-st.set.stopping:
		return errServerStopping
	default:
	}
	if declined != nil {
		return errors.New("not applied: " + declinedAnswer(declined))
	}
	if notOpened == openAgreed {
		return nil
	}
	select {
	case <-over: // answered on the page at the same moment, which counts
		return nil
	default:
	}
	if inLedger, err := st.holds(ctx, hash); inLedger || err != nil {
		return err
	}
	if notOpened == openFailed {
		return firstCallError(st, by.channel, hash)
	}
	return turnedDownError(st, by.channel, hash)
}

// holds reports whether the stack's ledger has a proposal with that hash.
func (st *servedStack) holds(ctx context.Context, hash string) (bool, error) {
	ledger, closeLedger, err := st.openLedger(ctx)
	if err != nil {
		return false, err
	}
	defer closeLedger()
	_, err = readStackProposal(ledger, st.Name, hash)
	return !errors.Is(err, core.ErrProposalNotFound), nil
}

// approvable is holds for a plan that a person is about to be asked about. It
// refuses if the page could not take their answer, because a config file says
// something else than the stack's settings.
func (st *servedStack) approvable(ctx context.Context, hash string) (inLedger bool, err error) {
	ledger, closeLedger, err := st.openLedger(ctx)
	if err != nil {
		return false, err
	}
	defer closeLedger()
	if _, err := readStackProposal(ledger, st.Name, hash); !errors.Is(err, core.ErrProposalNotFound) {
		return true, nil
	}
	if _, err := st.inCall(ledger); err != nil {
		return false, fmt.Errorf("not applied, and nobody was asked to approve it: %w", err)
	}
	return false, nil
}

// serveMCP serves the client at the other end of t until it goes away.
//
// The library lets the calls that are running end first, and does not tell them
// that the client has gone or that ctx is over. An apply has to know: one that
// waits for a human ends, and one that has begun finishes the resources it has
// asked the provider to change and starts no other (UBI-367).
func serveMCP(ctx context.Context, served *servedStacks, page approval.Channel, t mcp.Transport) error {
	served.stopping = make(chan struct{})
	watched := &watchedTransport{Transport: t, gone: sync.OnceFunc(func() { close(served.stopping) })}
	err := newMCPServer(served, page).Run(ctx, watched)
	if watched.left.Load() {
		// The library returns an error if a call was running then, whose answer
		// it could not write. A client may leave whenever it wants to.
		return nil
	}
	return err
}

// errStopping is why an apply ends when the client goes away or the server is
// told to stop.
var errStopping = errors.New("the client went away, or ubx mcp was told to stop")

// untilStopping is ctx, cancelled as well when the server stops. Call done when
// the call ends.
func (s *servedStacks) untilStopping(ctx context.Context) (until context.Context, done func()) {
	until, cancel := context.WithCancelCause(ctx)
	select {
	case <-s.stopping:
		cancel(errStopping)
	default:
		go func() {
			select {
			case <-s.stopping:
				cancel(errStopping)
			case <-until.Done():
			}
		}()
	}
	return until, func() { cancel(nil) }
}

// watchedTransport calls gone when nothing more can come from the client. As
// with the library's own LoggingTransport, the library can't tell the
// connection which protocol version was agreed on, so a batch is answered also
// where a newer version has none.
type watchedTransport struct {
	mcp.Transport
	gone func()
	left atomic.Bool // the client ended the connection itself
}

func (t *watchedTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	// The library stops its connection by waiting for the running calls, and
	// closes this one after that. So ctx has to be watched too.
	context.AfterFunc(ctx, t.gone)
	return &watchedConnection{Connection: conn, transport: t}, nil
}

type watchedConnection struct {
	mcp.Connection
	transport *watchedTransport
}

func (c *watchedConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err != nil {
		if errors.Is(err, io.EOF) {
			c.transport.left.Store(true)
		}
		c.transport.gone()
	}
	return msg, err
}
