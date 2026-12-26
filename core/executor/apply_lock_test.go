package executor

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"gocloud.dev/blob/memblob"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// anotherCreate is another approved create of the same address.
func (c *oneChange) anotherCreate() *core.Proposal {
	return c.accept(c.resolve(resolver.IntentFile{Resources: []resolver.ResourceIntent{
		{Type: "fake_widget", Name: c.addr.Name, Op: "create", Config: json.RawMessage(`{"value":"another"}`)}}}))
}

// TestShip_OneApplyAtATime: a second apply of the stack, of the same change
// or another, is refused while the first waits for its provider. It asks the
// provider for nothing and records nothing (UBI-353). Reads go on.
func TestShip_OneApplyAtATime(t *testing.T) {
	c := newOneChange(t, "create")
	other := c.anotherCreate()
	creating, finish := make(chan struct{}), make(chan struct{})
	c.h.onApply = func(string) { close(creating); <-finish }
	first := make(chan error, 1)
	go func() {
		_, err := Ship(context.Background(), c.l, c.pool, "", c.p)
		first <- err
	}()
	<-creating

	// A second process has a ledger and a provider of its own.
	second := newFakeApplier()
	for name, p := range map[string]*core.Proposal{"the same change": c.p, "another": other} {
		if _, err := Ship(context.Background(), core.Open(c.l.Dir()), SingleApplierPool(second, nil), "", p); !errors.Is(err, core.ErrApplyRunning) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(second.resources) != 0 {
		t.Errorf("made %v", second.resources)
	}
	if attempts, err := core.Open(c.l.Dir()).ApplyAttempts(c.p.ID); err != nil || len(attempts) != 1 {
		t.Errorf("%d attempts, %v", len(attempts), err)
	}
	if _, found, err := core.Open(c.l.Dir()).FoldState(c.addr); err != nil || found {
		t.Errorf("found %v, %v", found, err)
	}

	close(finish)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if _, err := Ship(context.Background(), c.l, SingleApplierPool(second, nil), "", c.p); !errors.Is(err, ErrAlreadyApplied) {
		t.Errorf("the same change, afterwards: %v", err)
	}
	if _, err := Ship(context.Background(), c.l, SingleApplierPool(second, nil), "", other); !errors.Is(err, core.ErrDisagreesWithLedger) {
		t.Errorf("another, afterwards: %v", err)
	}
}

// TestShip_ChecksWithTheLockHeld: a ledger that was read before another apply
// ended is read again.
func TestShip_ChecksWithTheLockHeld(t *testing.T) {
	c := newOneChange(t, "create")
	other := c.anotherCreate()
	view := c.l.Operation()
	if err := view.VerifyPlan(other, nil); err != nil {
		t.Fatal(err)
	}
	c.ship()
	if _, err := Ship(context.Background(), view, c.pool, "", other); !errors.Is(err, core.ErrDisagreesWithLedger) {
		t.Errorf("got %v", err)
	}
}

// TestShip_RemoteStoreHasNoApplyLock pins down what is not guaranteed: a
// remote store has nothing to hold that lasts as long as an apply and no
// longer, so ubx does not say that it keeps a second one out.
func TestShip_RemoteStoreHasNoApplyLock(t *testing.T) {
	bucket := memblob.OpenBucket(nil)
	t.Cleanup(func() { bucket.Close() })
	store := ledgerstore.New(bucket)
	if _, ok := core.LedgerStore(store).(core.ApplyLocker); ok {
		t.Fatal("the remote store has an apply lock now: the apply tool's description, ubx ship's help and this test say it has none")
	}
	for range 2 {
		if _, _, err := core.OpenStore(store).LockApply(); err != nil {
			t.Error(err)
		}
	}
}
