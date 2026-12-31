package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ProviderNeeds is what one of ubx's own providers declares in the manifest of its
// snapshot (ubiquex-knowledge/decisions/0025-what-a-provider-declares.md). A stack's
// settings record it as it was approved, and a snapshot that declares something else
// is not started. There is one way to write it: each list is sorted and names
// nothing twice, and one that declares nothing is nil.
type ProviderNeeds struct {
	// Environment has the names of the variables that it reads. It gets those, and
	// what every program needs.
	Environment []string `json:"environment,omitempty"`
	// TalksTo has the hosts that it sends requests to. One can begin with *. for
	// every name under it.
	TalksTo []string `json:"talks_to,omitempty"`
	// Stays has the settings that can't change while the stack has resources of
	// this provider.
	Stays []string `json:"stays,omitempty"`
}

// SecretVariablePrefix begins the name of each variable that has the value of a
// secret (SecretVariable). No provider gets one, whatever it declares.
const SecretVariablePrefix = "UBX_SECRET_"

const (
	maxNeeds    = 200 // in one list
	maxNeedName = 253 // characters, as in the name of a host
)

var (
	variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	settingName  = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	hostLabel    = `[a-z0-9]([a-z0-9-]*[a-z0-9])?`
	// hostName is a host in lower case, or *. and a name of two parts at least, so
	// that nothing stands for every host there is.
	hostName = regexp.MustCompile(`^(\*\.` + hostLabel + `\.)?` + hostLabel + `(\.` + hostLabel + `)*$`)
)

// ParseProviderNeeds reads the object needs of a snapshot's manifest, which somebody
// else wrote. It is refused if ubx doesn't know all of it, because then nobody
// could be shown what they approve.
func ParseProviderNeeds(raw []byte) (*ProviderNeeds, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var n ProviderNeeds
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&n); err != nil {
		return nil, fmt.Errorf("needs is not what this ubx knows (%w). A newer one may know it", withoutQuoted(err))
	}
	for _, list := range []*[]string{&n.Environment, &n.TalksTo, &n.Stays} {
		slices.Sort(*list)
		if *list = slices.Compact(*list); len(*list) == 0 {
			*list = nil
		}
	}
	if n.empty() {
		return nil, nil
	}
	return &n, n.check()
}

// withoutQuoted is err, which can quote what somebody else wrote, with nothing in it
// that can't be printed.
func withoutQuoted(err error) error { return errors.New(escapeNonPrintable(err.Error())) }

func (n *ProviderNeeds) empty() bool {
	return n == nil || len(n.Environment)+len(n.TalksTo)+len(n.Stays) == 0
}

func (n *ProviderNeeds) check() error {
	if n == nil {
		return nil
	}
	if n.empty() {
		return errors.New("needs has nothing in it, and then it has to be left out")
	}
	for _, list := range []struct {
		what  string
		names []string
		form  *regexp.Regexp
		is    string
	}{
		{"needs.environment", n.Environment, variableName, "the name of a variable"},
		{"needs.talks_to", n.TalksTo, hostName, "a host in lower case, such as api.example.com or *.example.com"},
		{"needs.stays", n.Stays, settingName, "the name of a setting"},
	} {
		if len(list.names) > maxNeeds {
			return fmt.Errorf("%s has %d entries, and more than %d can't be shown to anybody", list.what, len(list.names), maxNeeds)
		}
		for _, name := range list.names {
			if len(name) > maxNeedName || !list.form.MatchString(name) {
				return fmt.Errorf("%s has %+q, which is not %s", list.what, name[:min(len(name), maxNeedName)], list.is)
			}
			if list.what == "needs.environment" && strings.HasPrefix(strings.ToUpper(name), SecretVariablePrefix) {
				return fmt.Errorf("%s has %s. A secret of a stack goes to a provider only through its settings or a change", list.what, name)
			}
		}
		if err := checkSortedSet(list.what, list.names); err != nil {
			return err
		}
	}
	return nil
}

// checkSettingsThatStay refuses to change or take out a setting that a provider
// declares as one that stays (ProviderNeeds.Stays), such as an account, while the
// stack has resources of it. With another one the provider would look for them where
// they are not. What the provider declared before counts and what it declares now, so
// that a new version can't let go of a setting in the change that comes with it.
func (l *Ledger) checkSettingsThatStay(p *Proposal) error {
	if p.Settings.Before == nil {
		return nil
	}
	type change struct{ provider, setting, how string }
	var changes []change
	for _, was := range p.Settings.Before.Providers {
		for _, now := range p.Settings.After.Providers {
			if was.Kind != ProviderUbx || now.Kind != ProviderUbx || was.Name != now.Name {
				continue
			}
			for _, setting := range was.Needs.staysWith(now.Needs) {
				a, b := was.Config[setting], now.Config[setting]
				if a == nil {
					continue // it wasn't said, so it can be
				}
				if same, err := sameCanonical(a, b); err != nil {
					return fmt.Errorf("verify plan: %w", err)
				} else if same {
					continue
				}
				how := "changed"
				if b == nil {
					how = "taken out"
				}
				changes = append(changes, change{now.Name, setting, how})
			}
		}
	}
	if len(changes) == 0 {
		return nil
	}
	fleet, err := l.Fleet()
	if err != nil {
		return fmt.Errorf("verify plan: %w", err)
	}
	of, unknown := map[string][]string{}, []string{}
	for _, r := range fleet {
		if r.Provider == nil {
			unknown = append(unknown, r.Address.String())
		} else {
			of[r.Provider.Source] = append(of[r.Provider.Source], r.Address.String())
		}
	}
	var wrong []string
	for _, c := range changes {
		has := ""
		if addrs := of[c.provider]; len(addrs) > 0 {
			has = fmt.Sprintf("has %d %s of it: %s", len(addrs), plural(len(addrs), "resource", "resources"), someOf(addrs))
		} else if len(unknown) > 0 {
			has = fmt.Sprintf("has %d %s that can be of it, because the ledger does not say which provider an adopted one has: %s", len(unknown), plural(len(unknown), "resource", "resources"), someOf(unknown))
		} else {
			continue
		}
		wrong = append(wrong, fmt.Sprintf("the setting %s of the provider %s can't be %s while the stack %s", c.setting, c.provider, c.how, has))
	}
	if len(wrong) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s. Leave the setting as it is, or destroy what the stack has of the provider first. For another value beside this one, start another stack",
		ErrDisagreesWithLedger, strings.Join(wrong, "; "))
}

// staysWith is what n or o has as a setting that stays, sorted.
func (n *ProviderNeeds) staysWith(o *ProviderNeeds) []string {
	var all []string
	for _, side := range []*ProviderNeeds{n, o} {
		if side != nil {
			all = append(all, side.Stays...)
		}
	}
	slices.Sort(all)
	return slices.Compact(all)
}

func sameCanonical(a, b any) (bool, error) {
	x, err := CanonicalJSON(a)
	if err != nil {
		return false, err
	}
	y, err := CanonicalJSON(b)
	return bytes.Equal(x, y), err
}

func plural(n int, one, more string) string {
	if n == 1 {
		return one
	}
	return more
}
