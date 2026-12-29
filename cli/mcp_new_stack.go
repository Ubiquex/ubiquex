package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ubiquex/ubiquex/approval"
	"github.com/ubiquex/ubiquex/core"
)

// How a stack begins (UBI-383). A stack is new as long as its ledger has nothing
// in it and no config file names a provider. Then plan takes only settings for
// it, and every other tool says that they come first. Nothing is written to its
// directory, or its store, before a human has approved them.
//
// One served stack can be new and have no name. It gets the one that the first
// plan says, and for good once that is approved. The ledger says so then, so it
// does not matter who approved it, or where.

// unnamedRoot is where a served stack is that has no name yet.
type unnamedRoot struct {
	at   ledgerPlace
	file *ResolvedConfig

	// called is the stack under the name that the newest plan gives it, or nil.
	// Only that plan's name can still be approved: another one takes its place.
	called *servedStack
}

// newStackName is what a new stack can be called. The name is a part of every
// address, so it can't have a dot in it.
var newStackName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

func checkNewStackName(name string) error {
	if !newStackName.MatchString(name) {
		return fmt.Errorf("%q can't be the name of a stack: it has to be of the letters a to z and A to Z, digits, - and _, begin with a letter or a digit, and have at most 63 characters", name)
	}
	return nil
}

// find is the served stack called name, or nil. It is also a new one that a plan
// has called so.
func (s *servedStacks) find(ctx context.Context, name string) (*servedStack, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.settle(ctx)
	if st := s.byName[name]; st != nil {
		return st, nil
	}
	if s.unnamed != nil && s.unnamed.called != nil && s.unnamed.called.Name == name {
		return s.unnamed.called, nil
	}
	return nil, err
}

// settle gives the root without a name the one that its ledger has, as soon as
// that has one. s.mu is held.
func (s *servedStacks) settle(ctx context.Context) error {
	if s.unnamed == nil {
		return nil
	}
	at, st := s.unnamed.at, s.unnamed.called
	name, err := nameFromLedger(ctx, at, s.unnamed.file.Config, s.parts)
	if err != nil {
		return fmt.Errorf("the ledger at %s could not be asked for the name of its stack: %w", at, err)
	}
	if name == "" {
		return nil
	}
	if other := s.byName[name]; other != nil {
		return fmt.Errorf("the ledger at %s is of a stack %q, and this server serves another one by that name, at %s. Tell the person who runs this server", at, name, other.at)
	}
	if st == nil || st.Name != name {
		if st != nil {
			if _, err := st.dropPlans(ctx); err != nil {
				return err
			}
		}
		st = &servedStack{Name: name, at: at, file: s.unnamed.file, set: s}
	}
	s.byName[name], s.unnamed = st, nil
	return nil
}

// adopt makes st, which a plan has just given its name, the stack of the root
// without one. If another call was first with the same name it returns that
// one's, so that there is one. dropped are the plans that gave it another name.
func (s *servedStacks) adopt(ctx context.Context, st *servedStack) (_ *servedStack, dropped []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.settle(ctx); err != nil {
		return nil, nil, err
	}
	if s.unnamed == nil {
		if have := s.byName[st.Name]; have != nil {
			return have, nil, nil
		}
		return nil, nil, fmt.Errorf("the settings of the stack at %s were approved while this was planned, with another name than %q. Nothing was planned. Call stacks to see it", st.at, st.Name)
	}
	called := s.unnamed.called
	if called != nil && called.Name == st.Name {
		return called, nil, nil
	}
	if called != nil {
		if dropped, err = called.dropPlans(ctx); err != nil {
			return nil, nil, err
		}
	}
	s.unnamed.called = st
	return st, dropped, nil
}

// keepAs is st.keepPlan, for a plan that can be the one that gives st its name.
// st is the stack that the plan is kept for from then on. renamed are the plans
// that gave it another name.
func (s *servedStacks) keepAs(ctx context.Context, st *stackInCall, ledger *core.Ledger, hash string, p *core.Proposal, data []byte) (before *approval.Declined, dropped, renamed []string, err error) {
	if st.gotName {
		s.naming.Lock()
		defer s.naming.Unlock()
		if st.servedStack, renamed, err = s.adopt(ctx, st.servedStack); err != nil {
			return nil, nil, nil, err
		}
	}
	before, dropped, err = st.keepPlan(ctx, ledger, hash, p, data)
	return before, dropped, renamed, err
}

// dropPlans drops every plan of st that waits.
func (st *servedStack) dropPlans(ctx context.Context) ([]string, error) {
	waiting, err := st.set.parts.Plans.Waiting(ctx, st.Name)
	if err != nil {
		return nil, fmt.Errorf("the waiting plans could not be read: %w", err)
	}
	waiting = slices.Clone(waiting)
	for _, hash := range waiting {
		if err := st.set.parts.Plans.Remove(ctx, st.Name, hash); err != nil {
			return nil, fmt.Errorf("plan %s, which can't be approved any more, could not be dropped: %w", hash, err)
		}
		st.waits.end(hash, nil)
	}
	return waiting, nil
}

// isNew reports whether st has nothing in its ledger and nowhere else what it
// is. A ledger that can't be read is not new: whatever opens it next says why.
func (st *servedStack) isNew(ctx context.Context) bool {
	if st.begun.Load() {
		return false
	}
	ledger, closeLedger, err := st.openLedger(ctx)
	if err != nil {
		return false
	}
	defer closeLedger()
	head, err := ledger.Head()
	if err != nil {
		return false
	}
	begun := head != "" || !st.bare && namesProvider(st.file.Config)
	if begun {
		st.begun.Store(true)
	}
	return !begun
}

func namesProvider(cfg *Config) bool {
	return cfg.Provider.Path != "" || cfg.Provider.Source != "" || len(resolveProviderPrecedence(cfg)) > 0
}

// newStackSays is what every tool says of a new stack, and stacks too. name is
// what it is called, or "" if nobody has said. called is the stack that has a
// plan, or nil.
func newStackSays(ctx context.Context, name string, at ledgerPlace, called *servedStack) (string, error) {
	says := fmt.Sprintf("The stack at %s is new: its ledger has nothing in it, and its settings come first. Until a human has approved those, no other tool works on it, and plan takes nothing else. ", at)
	if name != "" {
		says = fmt.Sprintf("Stack %s, at %s, is new: its ledger has nothing in it, and its settings come first. Until a human has approved those, no other tool works on it, and plan takes nothing else. ", name, at)
	}
	if called != nil {
		waiting, err := called.set.parts.Plans.Waiting(ctx, called.Name)
		if err != nil {
			return "", fmt.Errorf("the waiting plans could not be read: %w", err)
		}
		if len(waiting) > 0 {
			says += fmt.Sprintf("A plan for them waits for approval, with the name %s: %s. To hear the answer, call apply with that stack and this proposal_hash. ", called.Name, waiting[len(waiting)-1])
		}
	}
	shown := name
	if name == "" {
		says += "It has no name yet: the one that you give in that call becomes its name for good once it is approved, so ask the human if you don't know it. "
		shown = "<the name of the stack>"
	}
	return says + fmt.Sprintf(`The call is plan with {"stack": "%s", "summary": "<why>", "settings": %s}`, shown, settingsInputShape), nil
}

// newRoot is where the stack without a name is, with the one that a plan calls it,
// or nil if there is none.
func (s *servedStacks) newRoot(ctx context.Context) (at *ledgerPlace, called *servedStack, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.settle(ctx); err != nil {
		return nil, nil, err
	}
	if s.unnamed == nil {
		return nil, nil, nil
	}
	return &s.unnamed.at, s.unnamed.called, nil
}

// saysNew is newStackSays as the error of a call on st, or nil if st isn't new.
func (st *servedStack) saysNew(ctx context.Context) error {
	if !st.isNew(ctx) {
		return nil
	}
	name := st.Name
	if st.gotName {
		name = ""
	}
	says, err := newStackSays(ctx, name, st.at, st)
	if err != nil {
		return err
	}
	return errors.New(says)
}

// get returns the served stack called name, or an error written for the
// model that has to recover from it. A new stack is refused.
func (s *servedStacks) get(ctx context.Context, name string) (*servedStack, error) {
	st, err := s.find(ctx, name)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, s.notServed(ctx, name)
	}
	return st, st.saysNew(ctx)
}

// getForPlan is get for plan. Only settings can be planned for a new stack. If
// it has no name, it is returned with this one, which counts once the plan is
// kept (keepAs).
func (s *servedStacks) getForPlan(ctx context.Context, name string, settings bool) (*servedStack, error) {
	if !settings {
		return s.get(ctx, name)
	}
	st, err := s.find(ctx, name)
	if st != nil || err != nil {
		return st, err
	}
	s.mu.Lock()
	unnamed := s.unnamed
	s.mu.Unlock()
	if unnamed == nil || name == "" {
		return nil, s.notServed(ctx, name)
	}
	if err := checkNewStackName(name); err != nil {
		return nil, err
	}
	return &servedStack{Name: name, at: unnamed.at, file: unnamed.file, set: s, gotName: true, bare: true}, nil
}

// getForApply is get for apply, which waits for the answer to the plan of a new
// stack's settings, too.
func (s *servedStacks) getForApply(ctx context.Context, name, hash string) (*servedStack, error) {
	st, err := s.find(ctx, name)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, s.notServed(ctx, name)
	}
	says := st.saysNew(ctx)
	if says == nil {
		return st, nil
	}
	hashes, err := st.planHashes(ctx)
	if err != nil {
		return nil, notApplied(err)
	}
	if slices.Contains(hashes, hash) {
		return st, nil
	}
	return nil, says
}

// notServed is the refusal of a stack that is not there.
func (s *servedStacks) notServed(ctx context.Context, name string) error {
	at, called, err := s.newRoot(ctx)
	if err != nil {
		return err
	}
	names, says := s.names(), ""
	if at != nil {
		if says, err = newStackSays(ctx, "", *at, called); err != nil {
			return err
		}
	}
	switch {
	case len(names) == 0 && at == nil:
		return errNothingServed
	case len(names) == 0:
		return errors.New(says)
	case name == "":
		says = strings.TrimSpace(". " + says)
		return fmt.Errorf("stack is required. Served stacks: %s%s", strings.Join(names, ", "), strings.TrimSuffix(says, "."))
	case at != nil:
		return fmt.Errorf("stack %q is not served here. Served stacks: %s. %s", name, strings.Join(names, ", "), says)
	}
	return fmt.Errorf("stack %q is not served here. Served stacks: %s. Call the stacks tool to see them", name, strings.Join(names, ", "))
}

// serveArg is a value of --serve: where a ledger is, or <name>=<where it is>. A
// directory can have a = in its name, so one that is there is taken as it is, and
// an address can have one after its path.
func serveArg(v string) (name, where string) {
	before, after, found := strings.Cut(v, "=")
	if !found || strings.ContainsAny(before, `/\~:`) {
		return "", v
	}
	if info, err := os.Stat(v); err == nil && info.IsDir() {
		return "", v
	}
	return before, after
}

// checkNewRoot refuses a directory if there are entries of a ledger in it and
// nothing says which is the newest. That is not a new stack. In a remote store it
// can be one: it is what a first approval leaves that was cut off.
func checkNewRoot(at ledgerPlace) error {
	if at.remote() {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(at.dir, "ledger", "proposals"))
	if errors.Is(err, os.ErrNotExist) || err == nil && len(entries) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%s has the entries of a ledger in ledger/proposals, and no .ubx/ledger.lock, which says which one is the newest. Both belong to the stack, so restore the file from where the stack's directory is kept", at)
}
