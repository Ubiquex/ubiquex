package cli

import (
	"errors"
	"reflect"

	"github.com/ubiquex/ubiquex/core"
)

// stackInCall is a served stack with the settings that one call goes by, from
// its beginning to its end (UBI-390). Another call can have other ones: an
// approval of settings counts from the next call on. So nothing that comes from
// the settings is in servedStack, except what says which it was made from
// (providerSchemas).
type stackInCall struct {
	*servedStack
	Cfg *Config
}

// inCall reads the settings of st for one call from ledger, which is st's own.
func (st *servedStack) inCall(ledger *core.Ledger) (*stackInCall, error) {
	cfg, err := goBy(ledger, st.Name)
	if err != nil {
		return nil, err
	}
	return &stackInCall{servedStack: st, Cfg: cfg}, nil
}

// sameProviders reports whether what one says about the providers of a stack is
// what other says, so that what was read from them holds for both.
func sameProviders(one, other *Config) bool {
	return reflect.DeepEqual(one.Providers, other.Providers) &&
		reflect.DeepEqual(one.ThirdpartyProviders, other.ThirdpartyProviders) &&
		reflect.DeepEqual(one.ProviderConfigs, other.ProviderConfigs)
}

// errSettingsChanged refuses a plan that was made while other settings were
// approved.
var errSettingsChanged = errors.New("other settings of the stack were approved while this was planned, and it was planned with the old ones. Nothing was planned. Plan it again")

// checkPlanned is what p has to satisfy once it is worked out, before anything
// keeps or shows it: its settings are the stack's (checkMadeWith), and it has no
// login that somebody wrote into a source of the change or of a resource.
func checkPlanned(cfg *Config, ledger *core.Ledger, p *core.Proposal) error {
	if err := p.CheckNoCredentials(); err != nil {
		return err
	}
	return checkMadeWith(cfg, ledger, p)
}

// checkMadeWith refuses p if it was not made with the settings that the stack had
// where p was made, in the ledger. cfg is what p was made with. If settings are approved after p has
// taken its place there, it can't be approved any more, and nothing is wrong.
// But a plan takes that place late, and with settings that were approved just
// before it could be approved.
func checkMadeWith(cfg *Config, ledger *core.Ledger, p *core.Proposal) error {
	settings, err := ledger.SettingsAt(p.Parent)
	if err != nil {
		return err
	}
	if from := settingsID(settings); from != cfg.settingsFrom {
		return errSettingsChanged
	}
	return nil
}

func settingsID(p *core.Proposal) string {
	if p == nil {
		return ""
	}
	return p.ID
}

// settingsInEffect is what a person or an agent is told about p, which has
// settings and is approved: whether the stack goes by them.
func settingsInEffect(ledger *core.Ledger, p *core.Proposal) (string, error) {
	newest, err := ledger.Settings()
	if err != nil {
		return "", err
	}
	if settingsID(newest) != p.ID {
		return "Other settings have been approved since then, and ubx goes by those.", nil
	}
	return settingsUsed, nil
}
