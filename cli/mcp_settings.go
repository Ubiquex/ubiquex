package cli

import (
	"errors"
	"fmt"
	"io"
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

// inCall reads the settings of st for one call from ledger, which is st's own
// (goBy). A config file that says something else is refused, and it is read
// again for that, so that somebody can correct it while the server runs.
func (st *servedStack) inCall(ledger *core.Ledger) (*stackInCall, error) {
	cfg, err := goByWith(ledger, st.Name, st.file, func(string) (*ResolvedConfig, error) { return st.fileNow() })
	if err != nil {
		return nil, err
	}
	return &stackInCall{servedStack: st, Cfg: cfg}, nil
}

// fileNow is the config file of st as it is now, but for where the ledger is.
// That stays as it was when the server started.
func (st *servedStack) fileNow() (*ResolvedConfig, error) {
	file, err := loadConfigResolvedFromDir(st.Root, io.Discard)
	if err != nil {
		return nil, err
	}
	file.Config.Ledger = st.file.Config.Ledger
	return file, nil
}

// sameProviders reports whether what one says about the providers of a stack is
// what other says, so that what was read from them holds for both.
func sameProviders(one, other *Config) bool {
	return one.recorded == other.recorded && one.Provider == other.Provider &&
		reflect.DeepEqual(one.Providers, other.Providers) &&
		reflect.DeepEqual(one.ThirdpartyProviders, other.ThirdpartyProviders) &&
		reflect.DeepEqual(one.ProviderConfigs, other.ProviderConfigs)
}

// errSettingsChanged refuses a plan that was made while other settings were
// approved.
var errSettingsChanged = errors.New("other settings of the stack were approved while this was planned, and it was planned with the old ones. Nothing was planned. Plan it again")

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
// settings and is approved: whether st goes by them, and which config file is in
// the way.
func (st *servedStack) settingsInEffect(ledger *core.Ledger, p *core.Proposal) (effect, inTheWay string, err error) {
	newest, err := ledger.SettingsOfLedger()
	if err != nil {
		return "", "", err
	}
	if settingsID(newest) != p.ID {
		return "Other settings have been approved since then, and ubx goes by those.", "", nil
	}
	file, err := st.fileNow()
	if err != nil {
		return settingsUsed, fmt.Sprintf("The config file can't be read, and nothing that needs the settings runs until that is corrected: %v.", err), nil
	}
	return settingsUsed, fileInTheWay(p, file), nil
}
