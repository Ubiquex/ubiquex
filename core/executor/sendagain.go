package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// OutcomeCannotSendAgain is what a modify's own read ended in if the provider
// gave no value for a sensitive attribute that the modify leaves as it is, and
// ubx could not send that value again (UBI-355).
const OutcomeCannotSendAgain = "cannot_send_again"

// computedAttributes is what a resource's schema says about who can decide an
// attribute's value. The provider package's Schema satisfies it.
type computedAttributes interface {
	IsComputedAt(path string) bool
}

// cannotSend is why a modify was not sent: an unchanged secret that ubx can't
// send again. If later is set, nothing but the value was missing.
type cannotSend struct {
	reasons []string
	later   bool
}

func (e *cannotSend) Error() string {
	return "not modified: " + strings.Join(e.reasons, ". ") +
		". A provider that writes the whole resource would clear what it is not sent"
}

// sendAgain is prior, the state to send as it was before m, with a reference
// to its declared secret for every sensitive attribute that m leaves as it is
// and read has no value for. What m plans is made from prior, so it has them
// too, and the provider sees no change there. checkAgain then says whether
// the values are still the ones that were sent before.
//
// Everything else that read does not know stops the modify, except what the
// provider made itself. Nobody has that to send, so stopping would block the
// resource for good.
func (r *recorder) sendAgain(p *core.Proposal, m core.Modification, read *core.Observation, prior json.RawMessage) (json.RawMessage, []core.Unchanged, error) {
	unknown, err := r.l.UnchangedNotKnown(read, m)
	if err != nil {
		return nil, nil, err
	}
	refused := &cannotSend{later: true}
	refuse := func(later bool, u core.Unchanged, why string) {
		refused.reasons = append(refused.reasons, fmt.Sprintf("the provider returns no value for %s, which this change leaves as it is, and %s", u.Path, why))
		refused.later = refused.later && later
	}
	for _, u := range unknown {
		if u.Secret == nil {
			if schema, ok := read.ResourceSchema.(computedAttributes); ok && !u.SetByChange && schema.IsComputedAt(u.Path) {
				continue
			}
			refuse(false, u, fmt.Sprintf("the ledger has no declared secret to send it again from. %s, from a declared secret", setItToo(p, u.Path)))
			continue
		}
		names, _ := core.SecretNames(u.Secret.Reference)
		if !u.Approved {
			refuse(false, u, fmt.Sprintf("whoever approved this was not told that %s may be sent again. Plan the change again", nameSecrets(names)))
			continue
		}
		err := errors.New("nothing here can read a secret")
		if r.readSecrets != nil {
			err = r.readSecrets(names)
		}
		if err != nil {
			refuse(true, u, fmt.Sprintf("ubx can't send it again: %v. Give ubx that value and apply this again, or plan another change. %s", err, setItToo(p, u.Path)))
			continue
		}
		if prior, err = u.SetReference(prior); err != nil {
			return nil, nil, err
		}
	}
	if len(refused.reasons) > 0 {
		return nil, nil, refused
	}
	return prior, unknown, nil
}

// checkAgain takes what sendAgain added out of uses, all that the request sets
// from declared secrets. It refuses the request if a value is not the one that
// was sent before, and otherwise records in ra what is sent again and what
// stays not known. changed is what m itself sets.
func (r *recorder) checkAgain(ra *core.ResourceApply, p *core.Proposal, again []core.Unchanged, uses map[string]core.SecretUse) (changed map[string]core.SecretUse, err error) {
	sent := map[string]core.SecretUse{}
	var notKnown []string
	refused := &cannotSend{}
	for _, u := range again {
		if u.Secret == nil {
			notKnown = append(notKnown, u.Path)
			continue
		}
		use, ok := uses[u.Path]
		if !ok || use.SHA256 != u.Secret.SHA256 {
			names, _ := core.SecretNames(u.Secret.Reference)
			refused.reasons = append(refused.reasons, fmt.Sprintf("the provider returns no value for %s, which this change leaves as it is, and %s has another value now than the one that was sent. %s, and if the value was rotated, from a secret under another name",
				u.Path, nameSecrets(names), setItToo(p, u.Path)))
			continue
		}
		sent[u.Path] = use
	}
	if len(refused.reasons) > 0 {
		return nil, refused
	}
	for path, use := range uses {
		if _, ok := sent[path]; ok {
			continue
		}
		if changed == nil {
			changed = map[string]core.SecretUse{}
		}
		changed[path] = use
	}
	r.mutate(ra, func(ra *core.ResourceApply) {
		if ra.NotKnown = notKnown; len(sent) > 0 {
			ra.SentAgainUnchanged = sent
		}
	})
	return changed, nil
}

// cannotSendAgain records that a modify stopped at sendAgain or checkAgain.
func (r *recorder) cannotSendAgain(ctx context.Context, ra *core.ResourceApply, hist resourceHistory, why error) error {
	class := core.ErrorTerminal
	var refused *cannotSend
	if errors.As(why, &refused) {
		if refused.later {
			class = core.ErrorRetryable
		}
		r.mutate(ra, func(ra *core.ResourceApply) {
			ra.Reconciliation = append(ra.Reconciliation, core.ReconciliationAttempt{At: nowRFC3339(), Outcome: OutcomeCannotSendAgain})
		})
	}
	return r.stopped(ctx, ra, hist, why.Error(), class)
}

func setItToo(p *core.Proposal, path string) string {
	if p.Kind == core.KindDriftRevert {
		return "A revert can't set it, so plan a change that puts back what this one does and sets " + path + " as well"
	}
	return "The change has to set " + path + " as well"
}

func nameSecrets(names []string) string {
	if len(names) == 1 {
		return "the secret " + names[0]
	}
	return "one of the secrets " + strings.Join(names, ", ")
}
