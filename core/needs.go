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
