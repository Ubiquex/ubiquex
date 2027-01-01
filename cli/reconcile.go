package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/resolver"
)

// The kind of the plan tool that settles a difference between the ledger and
// live infrastructure (UBI-352, ADR 0014). It makes the proposals that
// `ubx scan --propose` makes, out of a read that it does itself.

type planReconcileInput struct {
	Address string `json:"address" jsonschema:"one live resource of this stack, as scan and stacks list it: <stack>.<type>.<name>"`
	Action  string `json:"action" jsonschema:"keep: the ledger records what is there now, and the resource is not touched. undo: an apply puts back what the ledger recorded, and overwrites what somebody changed"`
}

// reconcileRead is one resource as it is now.
type reconcileRead struct {
	entry core.FleetEntry
	prov  *stackProvider
	found scanServedResource
	res   *core.ScanResult // nil if it is gone
}

func (r *reconcileRead) gone() bool { return r.found.Status == scanNotFound }

// readLive reads addr, a live resource of l's stack, with the lookup and
// through the provider the ledger recorded for it. use is called while the
// provider is still there.
func readLive(ctx context.Context, l *core.Ledger, cfg *Config, secrets *stackSecrets, addr core.Address, use func(*reconcileRead) error) error {
	fleet, err := l.Fleet()
	if err != nil {
		return err
	}
	for _, e := range fleet {
		if e.Address != addr {
			continue
		}
		if err := cfg.checkHasProvider(); err != nil {
			return err
		}
		salt, err := l.Salt()
		if err != nil {
			return err
		}
		readers, err := newStackReaders(cfg, salt, secrets, nil)
		if err != nil {
			return err
		}
		defer readers.Close()
		r := &reconcileRead{entry: e, found: scanServedResource{Address: addr.String()}}
		r.res, r.prov, err = readTarget(ctx, l, readers, scanTarget{addr: addr, live: true, recorded: true, lookup: e.Lookup, provider: e.Provider}, &r.found)
		if err != nil {
			return fmt.Errorf("%s could not be read: %w", addr, err)
		}
		return use(r)
	}
	return fmt.Errorf("%w at %s", errNotLive, addr)
}

var errNotLive = errors.New("the ledger holds no live resource")

func planReconcile(ctx context.Context, l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, in *planReconcileInput, summary string, opts ...resolver.ResolveOption) (p *core.Proposal, note string, err error) {
	addr, ok := core.ParseAddress(in.Address)
	if !ok {
		return nil, "", fmt.Errorf("reconcile.address %q is not of the form <stack>.<type>.<name>", in.Address)
	}
	if addr.Stack != st.Name {
		return nil, "", fmt.Errorf("reconcile.address %s belongs to stack %q, and the call is for stack %q", in.Address, addr.Stack, st.Name)
	}
	err = readLive(ctx, l, st.Cfg, st.secrets(), addr, func(r *reconcileRead) (err error) {
		note = versionNote(r)
		if r.res != nil && len(r.res.Another) > 0 {
			note += core.AnotherThing(addr, r.res.Another) + ". Tell the human that. "
		}
		p, err = settle(ctx, l, st, providers, in.Action, summary, r, opts...)
		return err
	})
	if errors.Is(err, errNotLive) {
		return nil, "", fmt.Errorf("%w, so there is nothing to reconcile there. scan lists the ones it does hold. A resource that the ledger does not know is adopted by a person, with `ubx scan --lookup` and `ubx accept`", err)
	}
	return p, note, err
}

// settle makes the plan that does action about what r found.
func settle(ctx context.Context, l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, action, summary string, r *reconcileRead, opts ...resolver.ResolveOption) (*core.Proposal, error) {
	addr := r.entry.Address
	switch {
	case r.gone() && action == core.ReconcileUndo:
		return nil, cannotUndoGone(l, addr)
	case r.gone():
		return recordGone(l, st, providers, addr, summary, r, opts...)
	case r.found.Status != scanDrifted:
		return nil, nothingDiffers(r)
	}

	var p *core.Proposal
	var err error
	if action == core.ReconcileKeep {
		p, err = core.GenerateProposal(l, st.Name, r.res)
	} else {
		p, err = core.GenerateRevertProposal(l, st.Name, r.res)
	}
	const keepInstead = "Call plan with reconcile and action keep to have the ledger record what is there now"
	switch {
	case errors.Is(err, core.ErrNormalizationNoiseOnly):
		return nil, nothingDiffers(r)
	case errors.Is(err, core.ErrNoSecretToUndo), errors.Is(err, core.ErrOnlyProviderSets), errors.Is(err, core.ErrStateMissing):
		return nil, fmt.Errorf("%s cannot be undone: %w. %s", addr, err, keepInstead)
	case err != nil:
		return nil, err
	}
	if action == core.ReconcileUndo {
		if err := checkSecretsDeclared(st.Cfg, p); err != nil {
			return nil, fmt.Errorf("%s cannot be undone: %w. %s", addr, err, keepInstead)
		}
		if err := undoAhead(ctx, r.prov.Reader, r.prov.Source, r.res.Observed, p); err != nil {
			return nil, fmt.Errorf("%s cannot be undone: %w. %s", addr, err, keepInstead)
		}
	} else if r.res.StateMissing == "" {
		// Who it was is best effort, and does not hold up the plan.
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_, sources := whoDrifted(ctx, l, addr, r.res.Observed, r.prov, st.Cfg)
		p.Intent.Sources = append(p.Intent.Sources, sources...)
	}
	p.Intent.Summary = summary
	p.AsReconcile(addr, action, r.prov.Source, r.res.NotKnown)
	return p, nil
}

// recordGone is the plan that records addr as gone. It is the destroy that
// plan makes for a change, and an apply of it finds nothing to destroy.
func recordGone(l *core.Ledger, st *stackInCall, providers []resolver.DeclaredProvider, addr core.Address, summary string, r *reconcileRead, opts ...resolver.ResolveOption) (*core.Proposal, error) {
	intent := &resolver.IntentFile{Kind: "ubx:intent/v1", SchemaVersion: 1, Stack: st.Name, Intent: core.Intent{Summary: summary}, Destroys: []string{addr.String()}}
	dependents, err := knownDependentsFor(st.Cfg, nil)
	if err != nil {
		return nil, err
	}
	p, err := resolver.Resolve(l, providers, intent, dependents, opts...)
	if errors.Is(err, resolver.ErrDestroyOrphaned) {
		return nil, fmt.Errorf("%s is gone, and cannot be recorded as gone on its own: %w. "+
			"Call plan with a change that has %s in destroys, and that destroys or modifies what refers to it too. Its apply destroys nothing that is gone already, and records it", addr, err, addr)
	}
	if err != nil {
		return nil, err
	}
	p.AsReconcile(addr, core.ReconcileGone, r.prov.Source, nil)
	return p, nil
}

func cannotUndoGone(l *core.Ledger, addr core.Address) error {
	head, err := l.Head()
	if err != nil {
		return err
	}
	return fmt.Errorf("%s is gone: the provider returned nothing for the lookup that the ledger recorded. "+
		"To undo that, it has to be created again, and one plan can't do it, because the ledger still holds the resource as live. Do it in two. "+
		"First call plan with reconcile and action keep, which records it as gone, and have that approved and applied. "+
		"Then call plan with restore to %s, which is what the ledger has now, or with a change that creates it", addr, head)
}

// errNothingToPlan means that what was asked for is so already.
type errNothingToPlan struct{ next string }

func (e *errNothingToPlan) Error() string { return "nothing to plan" }

func nothingDiffers(r *reconcileRead) error {
	next := "No plan was made: a read of " + r.found.Address + " has nothing that differs from the ledger, so there is nothing to keep or to undo. That covers what the provider returned. "
	if known := r.found.NotKnown; len(known) > 0 {
		next += "It returned no value for these sensitive attributes, and nothing says whether one of them changed: " + strings.Join(known, ", ") + ". "
	}
	if set := r.found.ServerSet; len(set) > 0 {
		next += "These have another value now, which only the provider can set, and a later plan isn't refused for them: " + strings.Join(set, ", ") + ". "
	}
	return &errNothingToPlan{next + "An ordinary attribute that the provider does not return can come back just as ubx sent it, and a change to it is not seen. Tell the human both, if they expected a difference."}
}

// recheckReconcile reads the resource of p, a reconcile, again just before it
// is accepted, and refuses if it is not what p was made from. p is any other
// proposal: it does nothing.
func recheckReconcile(ctx context.Context, l *core.Ledger, cfg *Config, secrets *stackSecrets, p *core.Proposal) error {
	addr, action, ok := p.Reconciles()
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := readLive(ctx, l, cfg, secrets, addr, func(r *reconcileRead) error {
		switch {
		case action == core.ReconcileGone && r.gone():
			return nil
		case action == core.ReconcileGone:
			return fmt.Errorf("%w: %s is there again, and this plan is to record it as gone. Plan it again", core.ErrStaleObservation, addr)
		case r.gone():
			return fmt.Errorf("%w: %s is gone since this was planned. Plan it again", core.ErrStaleObservation, addr)
		}
		return p.SameAsPlanned(l, r.res)
	})
	if err != nil && !errors.Is(err, core.ErrStaleObservation) {
		return fmt.Errorf("a plan that keeps or undoes a change is approved only after the resource was read again, and that failed: %w", err)
	}
	return err
}

// acceptRechecked is core.Accept, after recheckReconcile. Neither happens
// while an apply of the stack runs, for a proposal that waits for those. A nil
// cfg says that the resource was read again already.
func acceptRechecked(ctx context.Context, l *core.Ledger, cfg *Config, p *core.Proposal) (*core.Proposal, error) {
	locked, release, err := l.LockForAcceptance(p)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := recheckReconcile(ctx, locked, cfg, newStackSecrets(cfg, envSecrets{}), p); err != nil {
		return nil, err
	}
	return core.Accept(locked, p)
}

// reconcileNext is what the plan tool says about a reconcile, for the agent to
// tell the human.
func reconcileNext(p *core.Proposal) string {
	addr, action, ok := p.Reconciles()
	if !ok {
		return ""
	}
	next := ""
	switch action {
	case core.ReconcileKeep:
		next = "This plan keeps what is there now: approving it makes the ledger record that, and the resource is not touched. "
		if keepsSensitive(p) {
			next += "Tell the human that a sensitive value changed too. The ledger will have only a fingerprint of the new one and no secret for it, so a later change to this resource may have to set it from a declared secret. "
		}
	case core.ReconcileUndo:
		next = "This plan puts back what the ledger recorded. Tell the human that it overwrites what somebody changed outside ubx, and that nothing has happened until apply succeeds. "
		if left := p.NotUndone(addr); len(left) > 0 {
			next += "These differ too and are not put back, because only the provider can set them: " + shortList(left, ", ", "the approval page has") + ". "
		}
	case core.ReconcileGone:
		next = "The provider has nothing at the lookup that the ledger recorded for " + addr.String() + ", so this plan records it as gone. Nothing is destroyed, but this one does need apply after the approval: that looks again, and records it. "
	}
	if unknown := p.NotKnownThen(addr); len(unknown) > 0 {
		next += "Tell the human that the provider returned no value for these sensitive attributes, so nobody knows whether they changed too, and this plan does not cover them: " + shortList(unknown, ", ", "the approval page has") + ". "
	}
	return next
}

// versionNote says so if r was read through another version of its provider
// than the ledger recorded.
func versionNote(r *reconcileRead) string {
	if r.found.ReadVersion == "" {
		return ""
	}
	return fmt.Sprintf("The ledger recorded the resource with version %s of the provider, and it was read with %s, which the stack pins now. A difference can come from that, with nobody having changed anything. ", r.found.RecordedVersion, r.found.ReadVersion)
}

func keepsSensitive(p *core.Proposal) bool {
	for _, m := range p.Delta.Modifies {
		if len(core.RedactedPathsIn(m.After)) > 0 {
			return true
		}
	}
	return false
}
