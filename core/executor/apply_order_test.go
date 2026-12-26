package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gocloud.dev/blob/memblob"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/ledgerstore"
)

// Changes to one address, approved in one order and applied in another
// (UBI-353). The ledger is read in the order proposals were accepted, so
// after every apply either the ledger and the provider say the same, or the
// change was refused and neither moved.

var widgetB = core.Address{Stack: "payments", Type: "fake_widget", Name: "b"}

// oneAddress is a ledger and a provider that hold at most widget b.
type oneAddress struct {
	*sharedAddress
	changes []*core.Proposal
}

func newOneAddress(t *testing.T) *oneAddress {
	fastReadBacks(t)
	return &oneAddress{sharedAddress: &sharedAddress{t, core.Open(t.TempDir()), newFakeApplier()}}
}

// approve plans op on the ledger as it is now, and accepts it.
func (w *oneAddress) approve(op, value string) *core.Proposal {
	w.Helper()
	in := resolver.IntentFile{Destroys: []string{widgetB.String()}}
	if op != "destroy" {
		in = resolver.IntentFile{Resources: []resolver.ResourceIntent{{Type: "fake_widget", Name: "b", Op: op, Config: json.RawMessage(`{"value":"` + value + `"}`)}}}
	}
	p := w.accept(w.resolve(in))
	w.changes = append(w.changes, p)
	return p
}

// apply reports whether p was applied. A refusal has to come before the
// provider is asked for anything. A resource made after the last one is gone
// gets the same identity again, as one named by its config does.
func (w *oneAddress) apply(p *core.Proposal) (applied bool, refusal error) {
	w.Helper()
	if len(w.fake.resources) == 0 {
		w.fake.createCounter = 0
	}
	before := w.both()
	rec, err := Ship(context.Background(), w.l, SingleApplierPool(w.fake, nil), "", p)
	if errors.Is(err, core.ErrDisagreesWithLedger) {
		if after := w.both(); after != before {
			w.Errorf("a refused change moved something: %s, was %s", after, before)
		}
		return false, err
	}
	if err != nil {
		w.Fatal(err)
	}
	return rec.Summary.Outcome == "applied", nil
}

func (w *oneAddress) idAndValue(state json.RawMessage) (id, value string) {
	w.Helper()
	var s struct{ ID, Value string }
	if err := json.Unmarshal(state, &s); err != nil {
		w.Fatal(err)
	}
	return s.ID, s.Value
}

// held is what the ledger holds.
func (w *oneAddress) held() (id, value string, live bool) {
	w.Helper()
	state, found, err := w.l.FoldState(widgetB)
	if err != nil {
		w.Fatal(err)
	}
	if found {
		id, value = w.idAndValue(state)
	}
	return id, value, found
}

// both is what the ledger holds and what the provider holds.
func (w *oneAddress) both() string {
	w.Helper()
	ledger, provider := "nothing", []string{}
	if id, value, live := w.held(); live {
		ledger = id + "=" + value
	}
	for _, raw := range w.fake.resources {
		id, value := w.idAndValue(raw)
		provider = append(provider, id+"="+value)
	}
	if len(provider) == 0 {
		provider = []string{"nothing"}
	}
	slices.Sort(provider)
	return fmt.Sprintf("the ledger holds %s, the provider %s", ledger, strings.Join(provider, " and "))
}

func (w *oneAddress) agree() bool {
	ledger, provider, _ := strings.Cut(strings.TrimPrefix(w.both(), "the ledger holds "), ", the provider ")
	return ledger == provider
}

// becomes brings widget b to where op can be planned.
func (w *oneAddress) becomes(live bool) {
	w.Helper()
	if _, _, found := w.held(); found != live {
		p := w.approve(map[bool]string{true: "create", false: "destroy"}[live], "start")
		if applied, err := w.apply(p); !applied {
			w.Fatalf("fixture: %v", err)
		}
	}
}

// TestShip_ApprovedInOneOrderAppliedInAnother: for every pair of a create, a
// modify and a destroy of one address, whichever is applied first, the
// other is refused after it. "made again" is the pair with the resource
// destroyed and created again between the two, with the same identity and
// the same values, which nothing but the ledger can tell from the first.
func TestShip_ApprovedInOneOrderAppliedInAnother(t *testing.T) {
	ops := []string{"create", "modify", "destroy"}
	for _, older := range ops {
		for _, newer := range ops {
			for _, again := range []bool{false, true} {
				if again && older == "create" {
					continue // a create that is still to come has nothing to make again
				}
				for _, newerFirst := range []bool{false, true} {
					name := fmt.Sprintf("%s then %s, newer first: %v, made again: %v", older, newer, newerFirst, again)
					t.Run(name, func(t *testing.T) {
						w := newOneAddress(t)
						w.becomes(older != "create")
						p := w.approve(older, "older")
						if again {
							w.becomes(false)
							w.becomes(true)
						}
						w.becomes(newer != "create")
						q := w.approve(newer, "newer")

						// The older one is planned on what a change made since
						// then has replaced.
						replaced := again || (older == "create") != (newer == "create")
						if newerFirst {
							w.wants(q, true)
							w.wants(p, false)
						} else {
							w.wants(p, !replaced)
							w.wants(q, replaced)
						}
					})
				}
			}
		}
	}
}

func (w *oneAddress) wants(p *core.Proposal, applied bool) {
	w.Helper()
	got, refusal := w.apply(p)
	if got != applied {
		w.Errorf("applied: %v, want %v: %v", got, applied, refusal)
	}
	if !w.agree() {
		w.Error(w.both())
	}
}

// TestShip_EveryOrderOfAFewChanges goes through every way to approve and
// apply a few changes to widget b, in any order, and compares the ledger
// with the provider after every step. A change gives it a value of its own
// or puts back the first one, so it often looks as it did when an old
// change was planned. Every change that is approved is applied by the end: one
// that is not makes no difference to the others.
func TestShip_EveryOrderOfAFewChanges(t *testing.T) {
	const steps = 6
	type step struct{ op, value string }
	runs, refusals := 0, 0
	todo := [][]int{nil}
	for len(todo) > 0 && !t.Failed() {
		path := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		runs++
		bucket := memblob.OpenBucket(nil)
		w := newOneAddress(t)
		w.l = core.OpenStore(ledgerstore.New(bucket))
		w.becomes(true)
		w.changes = nil
		applied, did := map[int]bool{}, []string{}
		for n := range steps {
			var waiting []int
			for i := range w.changes {
				if !applied[i] {
					waiting = append(waiting, i)
				}
			}
			var plans []step
			switch _, value, live := w.held(); {
			case len(waiting)+1 >= steps-n: // no time left to apply another
			case !live:
				plans = []step{{"create", "start"}}
			default:
				plans = []step{{"destroy", ""}, {"modify", fmt.Sprint("value ", n)}}
				if value != "start" {
					plans = append(plans, step{"modify", "start"})
				}
			}
			if len(plans)+len(waiting) == 0 {
				break
			}
			if n == len(path) {
				for i := 1; i < len(plans)+len(waiting); i++ {
					todo = append(todo, append(slices.Clone(path), i))
				}
				path = append(path, 0)
			}
			if choice := path[n]; choice < len(plans) {
				w.approve(plans[choice].op, plans[choice].value)
				did = append(did, fmt.Sprintf("approve %d: %s %s", len(w.changes)-1, plans[choice].op, plans[choice].value))
			} else {
				i := waiting[choice-len(plans)]
				applied[i] = true
				ok, _ := w.apply(w.changes[i])
				if !ok {
					refusals++
				}
				did = append(did, fmt.Sprintf("apply %d: %v", i, ok))
			}
			if !w.agree() {
				t.Errorf("%s, after\n%s", w.both(), strings.Join(did, "\n"))
				break
			}
		}
		bucket.Close()
	}
	if refusals == 0 {
		t.Error("nothing was refused")
	}
	t.Logf("%d orders, %d refusals", runs, refusals)
}
