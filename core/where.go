package core

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// A change says where it happens (UBI-402): which providers it goes through, and
// what the stack's settings are for each, such as the region or the account. Whoever
// approves it reads that at the top of the page. It is in the proposal, because the
// page is made from that alone, and nothing is applied anywhere else.

// StackProvider is one provider of a stack with its settings. Source, Version and
// Schema are as in ProviderRef.
type StackProvider struct {
	Source  string           `json:"source"`
	Version string           `json:"version"`
	Schema  string           `json:"schema,omitempty"`
	Config  ProviderSettings `json:"config,omitempty"`
}

// Ref is s without its settings, as an entry of a proposal names it.
func (s StackProvider) Ref() ProviderRef {
	return ProviderRef{Source: s.Source, Version: s.Version, Schema: s.Schema}
}

// ErrOtherProviderSettings means that a provider has other settings now than the plan
// says, which would do it somewhere else than was approved, or as somebody else.
var ErrOtherProviderSettings = errors.New("the stack has other settings for a provider than this proposal says")

// where is what p has to say about the providers that it goes through, if the stack's
// settings are those that chain has. One that the settings do not have in the version
// that p names is not there. StackProviders.Check refuses that.
func (p *Proposal) where(chain []*Proposal) []StackProvider {
	from := settingsIn(chain)
	if from == nil || from.Settings == nil || !p.Kind.NeedsApply() {
		return nil
	}
	named := map[ProviderRef]bool{}
	for addr, r := range p.providerOf() {
		if r == nil {
			r = p.ReadWith(addr) // a revert, which is applied with that
		}
		if r != nil {
			named[*r] = true
		}
	}
	var out []StackProvider
	for _, q := range from.Settings.After.Providers {
		at := StackProvider{Source: q.RecordedName(), Version: q.Version, Config: q.Config}
		if q.Kind == ProviderUbx {
			at.Schema = strings.TrimPrefix(q.Source, ubxSchemaHost+"/")
		}
		if named[at.Ref()] {
			out = append(out, at)
		}
	}
	slices.SortFunc(out, func(a, b StackProvider) int { return strings.Compare(a.Source, b.Source) })
	return out
}

// providerOf is the provider that p's entry for each address names, or nil.
func (p *Proposal) providerOf() map[Address]*ProviderRef {
	out := map[Address]*ProviderRef{}
	for _, raw := range p.Delta.Creates {
		if addr, err := createdAddress(raw); err == nil {
			out[addr] = createNodeProvider(raw)
		}
	}
	for i := range p.Delta.Modifies {
		out[p.Delta.Modifies[i].Target] = p.Delta.Modifies[i].Provider
	}
	for i := range p.Delta.Destroys {
		out[p.Delta.Destroys[i].Address] = p.Delta.Destroys[i].Provider
	}
	return out
}

// checkWhere refuses p if it doesn't say what the settings were that it was planned
// with. An entry of the ledger that says nothing is from before ubx wrote this.
func (l *Ledger) checkWhere(p *Proposal) error {
	chain, err := l.chainUpTo(p.Parent)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	want, says := p.where(chain), p.Resolution.Providers
	same, err := sameCanonical(want, says)
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	if same || len(want)+len(says) == 0 {
		return nil
	}
	if len(says) == 0 {
		id, err := Hash(p)
		if err != nil {
			return fmt.Errorf("verify plan: %w", err)
		}
		switch _, err := l.read(id); {
		case err == nil:
			return nil
		case !errors.Is(err, ErrProposalNotFound):
			return fmt.Errorf("verify plan: %w", err)
		}
	}
	return fmt.Errorf("%w: what it says about the settings of the providers that it goes through is not what the stack's settings were. "+
		"Either it was edited after it was made, or the ledger has moved on. Plan the change again", ErrDisagreesWithLedger)
}

// checkSettings refuses p, whose entry was planned with planned, if the stack has
// other settings for that provider now. A p that says none is an older one.
func (s StackProviders) checkSettings(p *Proposal, planned *ProviderRef) error {
	if s == nil || planned == nil {
		return nil
	}
	now, ok := s[planned.Source]
	i := slices.IndexFunc(p.Resolution.Providers, func(q StackProvider) bool { return q.Source == planned.Source })
	if !ok || i < 0 {
		return nil
	}
	then := p.Resolution.Providers[i].Config
	var other []string
	names := maps.Clone(then)
	if names == nil {
		names = ProviderSettings{}
	}
	maps.Copy(names, now.Config)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if same, err := sameCanonical(then[name], now.Config[name]); err != nil {
			return fmt.Errorf("verify plan: %w", err)
		} else if !same {
			other = append(other, name)
		}
	}
	if len(other) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s of provider %q %s not what it was when this was planned and approved. Plan the change again and have that approved, or set it back",
		ErrOtherProviderSettings, strings.Join(other, ", "), planned.Source, plural(len(other), "is", "are"))
}

// renderWhere is the top of the page of a change.
func renderWhere(r *renderBuf, doc map[string]interface{}, p *Proposal) {
	if len(p.Resolution.Providers) == 0 {
		return
	}
	if resolution, ok := doc["resolution"].(map[string]interface{}); ok {
		delete(resolution, "providers")
	}
	r.blank()
	r.line(fmt.Sprintf("== WHERE THIS HAPPENS (%d) ==", len(p.Resolution.Providers)))
	r.blank()
	r.line("These are the providers that it goes through, with what the stack's settings are for each. ubx does not apply it with other ones.")
	r.line("A resource can say something else for itself, such as another region. That is one of its attributes below.")
	r.blank()
	for _, q := range p.Resolution.Providers {
		head := renderHeaderValue(q.Source)
		if q.Schema != "" {
			head = renderHeaderValue(q.Schema)
			if shortName(q.Schema) != q.Source {
				head += " (called " + renderHeaderValue(q.Source) + " here)"
			}
		}
		head += " " + renderHeaderValue(q.Version)
		settings := settingsInWords(q.Config)
		switch line := head + ", " + strings.Join(settings, ", "); {
		case len(settings) == 0:
			r.line(head + ", which has no settings")
		case len(line) <= 120:
			r.line(line)
		default:
			r.line(head)
			for _, s := range settings {
				r.line("    " + s)
			}
		}
	}
}
