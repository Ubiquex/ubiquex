package cli

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// answerWait is how long apply waits for a human to approve or decline a plan
// that nobody has answered yet (UBI-366). Many clients give up on a tool call
// after 60 seconds.
const answerWait = 45 * time.Second

func startTimer(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// awaitAnswer waits until the plan with that hash has been answered or dropped,
// for answerWait at most. It returns at once if no such plan waits here, or if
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
// ledger is read then in any case. That can be up to answerWait later. It is
// not worth reading the ledger again and again for, which can be a remote one.
func awaitAnswer(ctx context.Context, st *servedStack, hash string) error {
	over, done, ok := st.plans.await(hash)
	if !ok {
		return nil
	}
	if inLedger, err := st.holds(ctx, hash); inLedger || err != nil {
		done()
		return err
	}
	expired, stop := st.set.startTimer(answerWait)
	defer stop()
	select {
	case <-over:
	case <-expired:
	case <-ctx.Done():
	case <-st.set.stopping:
	}
	declined := done()
	// Nobody is there to hear what an apply did, so none starts, even if the
	// approval came at the same moment. It stays in the ledger.
	if ctx.Err() != nil {
		return fmt.Errorf("not applied: this call was cancelled while it waited for the human's answer, and changed nothing: %w", ctx.Err())
	}
	select {
	case <-st.set.stopping:
		return errors.New("not applied: this server is stopping, and this call changed nothing")
	default:
	}
	if declined != nil {
		return errors.New("not applied: " + declinedAnswer(declined))
	}
	return nil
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

// serveMCP serves the client at the other end of t until it goes away.
//
// The library lets the calls that are running end first, and does not tell them
// that the client has gone. That is right for an apply that has begun. One that
// waits for a human has to stop instead: it would keep the server running, and
// would apply the change for nobody if the approval still came.
func serveMCP(ctx context.Context, served *servedStacks, page approval.Channel, t mcp.Transport) error {
	served.stopping = make(chan struct{})
	return newMCPServer(served, page).Run(ctx, &watchedTransport{Transport: t, gone: sync.OnceFunc(func() { close(served.stopping) })})
}

// watchedTransport calls gone when nothing more can come from the client. As
// with the library's own LoggingTransport, the library can't tell the
// connection which protocol version was agreed on, so a batch is answered also
// where a newer version has none.
type watchedTransport struct {
	mcp.Transport
	gone func()
}

func (t *watchedTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	// The library stops its connection by waiting for the running calls, and
	// closes this one after that. So ctx has to be watched too.
	context.AfterFunc(ctx, t.gone)
	return &watchedConnection{Connection: conn, gone: t.gone}, nil
}

type watchedConnection struct {
	mcp.Connection
	gone func()
}

func (c *watchedConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err != nil {
		c.gone()
	}
	return msg, err
}
