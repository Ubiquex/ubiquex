package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/provider"
)

// SecretValues has the values of declared secrets. All of ubx takes them from
// its environment (envSecrets). A program that runs the MCP server can have them
// come from somewhere else (ADR 0015).
type SecretValues interface {
	// Value is the value now of the secret that the settings of stack name. ok
	// is false if it has none. An error says that
	// this is not known. Its text is shown to nobody, because it could hold
	// the value, so log what has to be known.
	Value(ctx context.Context, stack, name string) (value string, ok bool, err error)
}

type envSecrets struct{}

func (envSecrets) Value(_ context.Context, _, name string) (string, bool, error) {
	v, ok := os.LookupEnv(core.SecretVariable(name))
	return v, ok, nil
}

// unreadSecret is that SecretValues failed for the secret name. err is for
// errors.Is, and never printed.
type unreadSecret struct {
	name string
	err  error
}

func (e *unreadSecret) Error() string {
	return "the value of the secret " + e.name + " could not be read. The reason is not repeated here, because it could hold the value"
}
func (e *unreadSecret) Unwrap() error { return e.err }

// valueOf is the value that the declared secret name has now. White space alone
// counts as none, as no value at all does: it could not be found in an error
// either.
func valueOf(ctx context.Context, values SecretValues, stack, name string) (string, bool, error) {
	v, ok, err := values.Value(ctx, stack, name)
	if err != nil {
		return "", false, &unreadSecret{name, err}
	}
	return v, ok && strings.TrimSpace(v) != "", nil
}

// resolveSecrets lets Resolve take references to the secrets cfg declares.
func resolveSecrets(cfg *Config) resolver.ResolveOption {
	return resolver.WithSecrets(cfg.Secrets)
}

// secretsWithoutValue returns which of names have no value now: they are
// not declared, or their variable is not set, or empty. It is what `plan`
// says about them, and it keeps nothing.
func secretsWithoutValue(ctx context.Context, cfg *Config, values SecretValues, names []string) ([]string, error) {
	var out []string
	for _, name := range names {
		ok := slices.Contains(cfg.Secrets, name)
		if ok {
			var err error
			if _, ok, err = valueOf(ctx, values, cfg.Stack, name); err != nil {
				return nil, err
			}
		}
		if !ok {
			out = append(out, name)
		}
	}
	return out, nil
}

// secretsIn are the names of the declared secrets that applying p needs.
func secretsIn(p *core.Proposal) ([]string, error) {
	of, err := core.SecretsOf(p, nil)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var names []string
	for _, more := range of {
		for _, n := range more {
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

// secretsMaybeIn are the names of the declared secrets that applying p may
// need as well: those behind attributes that it leaves as they are, which are
// sent again if the provider does not return them (UBI-355).
func secretsMaybeIn(p *core.Proposal, certain []string) []string {
	var names []string
	for _, m := range p.Delta.Modifies {
		for _, ref := range m.UnchangedSecrets {
			of, _ := core.SecretNames(ref)
			for _, n := range of {
				if !slices.Contains(certain, n) {
					names = append(names, n)
				}
			}
		}
	}
	sort.Strings(names)
	return slices.Compact(names)
}

// maybeSecretsNote is a line of `ubx plan` about the secrets that p may need
// and that have no value here, or "".
func maybeSecretsNote(ctx context.Context, cfg *Config, p *core.Proposal) string {
	certain, err := secretsIn(p)
	if err != nil {
		return ""
	}
	notSet, err := secretsWithoutValue(ctx, cfg, envSecrets{}, secretsMaybeIn(p, certain))
	if err != nil {
		return err.Error()
	}
	if len(notSet) == 0 {
		return ""
	}
	return "there is no value here now for " + nameSecrets(notSet) + " (" + variablesOf(notSet) + "). " + maybeNeeded
}

// maybeNeeded is said of a secret without a value that a plan may need.
const maybeNeeded = "It is needed only if the provider does not return an attribute that this leaves as it is, and then the resource that has it is not modified"

// checkSecretsDeclared refuses a proposal, which may come from a file, that
// refers to a secret cfg does not declare, or has a $secret that is no
// reference. Resolve refuses to make one.
func checkSecretsDeclared(cfg *Config, p *core.Proposal) error {
	names, err := secretsIn(p)
	if err != nil {
		return err
	}
	var unknown []string
	for _, n := range names {
		if !slices.Contains(cfg.Secrets, n) {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return fmt.Errorf("the change refers to %s. %s", notDeclared(unknown), resolver.DeclaredSecrets(cfg.Secrets))
}

// checkSecretsReady is checkSecretsDeclared that also refuses a change whose
// secrets have no value here.
func checkSecretsReady(ctx context.Context, cfg *Config, p *core.Proposal) error {
	if err := checkSecretsDeclared(cfg, p); err != nil {
		return err
	}
	names, err := secretsIn(p)
	if err != nil {
		return err
	}
	unset, err := secretsWithoutValue(ctx, cfg, envSecrets{}, names)
	if err != nil {
		return err
	}
	if len(unset) > 0 {
		return fmt.Errorf("the change needs %s", withoutValue(unset))
	}
	return newStackSecrets(cfg, envSecrets{}).readyFor(cfg.ProviderConfigs)
}

// withoutValue is names, for a text that says that they have no value here.
func withoutValue(names []string) string {
	if len(names) == 1 {
		return nameSecrets(names) + ", which has no value where ubx runs: " + variablesOf(names) + " is not set, or is empty"
	}
	return nameSecrets(names) + ", which have no value where ubx runs: " + variablesOf(names) + " are not set, or are empty"
}

func variablesOf(names []string) string {
	variables := make([]string, len(names))
	for i, name := range names {
		variables[i] = core.SecretVariable(name)
	}
	return strings.Join(variables, ", ")
}

// notDeclared is names, for a text that says that the stack has no such secret.
func notDeclared(names []string) string {
	return nameSecrets(names) + ", which the stack's settings do not name"
}

func nameSecrets(names []string) string {
	if len(names) == 1 {
		return "the secret " + names[0]
	}
	return "the secrets " + strings.Join(names, ", ")
}

// stackSecrets are the secrets that a stack declares, for one run of its
// providers: an apply, a scan, or a look at their schemas. It is what takes
// them out of what those providers say (provider.Cleaner) and of the state they
// return. Every adapter of the run has the same one, so that nothing from one
// provider can hold a value that another was sent.
//
// read, which executor.Ship calls before it applies anything, and again for a
// secret that a modify turns out to need, takes from the source what the apply
// sends. The rest is only looked for. If all was before the first read, then
// that takes the values from it, so that the source is asked once.
type stackSecrets struct {
	stack  string
	names  []string
	values SecretValues
	known  *provider.Secrets // what was sent, or came back as sensitive

	once     sync.Once
	declared provider.Secrets // every declared value, see all
	unread   error

	mu    sync.Mutex
	early map[string]secretValue // what all has read, for the first read
}

type secretValue struct {
	value string
	ok    bool
}

func newStackSecrets(cfg *Config, values SecretValues) *stackSecrets {
	return &stackSecrets{stack: cfg.Stack, names: cfg.Secrets, values: values, known: &provider.Secrets{}}
}

// readyFor refuses configs, the settings of the stack's providers, if one of
// them refers to a secret that has no value here. It is asked before the first
// provider is started that will be configured, and about all of them.
func (s *stackSecrets) readyFor(configs map[string]map[string]any) error {
	ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
	defer cancel()
	for _, source := range slices.Sorted(maps.Keys(configs)) {
		names, err := secretsInSettings(configs[source])
		if err != nil {
			return fmt.Errorf("the settings of the provider %s: %w", source, err)
		}
		var unset []string
		for _, name := range names {
			_, ok, err := valueOf(ctx, s.values, s.stack, name)
			if err != nil {
				return err
			}
			if !ok {
				unset = append(unset, name)
			}
		}
		if len(unset) > 0 {
			return fmt.Errorf("the settings of the provider %s need %s", source, withoutValue(unset))
		}
	}
	return nil
}

// secretsOfProviders are the names of the secrets that the settings of cfg's
// providers refer to. An apply needs all of them (readyFor).
func secretsOfProviders(cfg *Config) ([]string, error) {
	var all []string
	for _, source := range slices.Sorted(maps.Keys(cfg.ProviderConfigs)) {
		names, err := secretsInSettings(cfg.ProviderConfigs[source])
		if err != nil {
			return nil, fmt.Errorf("the settings of the provider %s: %w", source, err)
		}
		all = append(all, names...)
	}
	return all, nil
}

// secretsInSettings are the names of the secrets that settings, a provider's,
// refer to.
func secretsInSettings(settings any) ([]string, error) {
	raw, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	names, ok := core.SecretNames(raw)
	if !ok {
		return nil, errors.New("something in them has the key $secret and is no reference to a secret")
	}
	return names, nil
}

func (s *stackSecrets) option(ctx context.Context) executor.ShipOption {
	return executor.ReadSecrets(func(names []string) error { return s.read(ctx, names) })
}

func (s *stackSecrets) read(ctx context.Context, names []string) error {
	s.mu.Lock()
	early := s.early
	s.early = nil
	s.mu.Unlock()
	values := make(map[string]string, len(names))
	var undeclared, unset []string
	for _, name := range names {
		if !slices.Contains(s.names, name) {
			undeclared = append(undeclared, name)
			continue
		}
		v, has := early[name]
		if !has {
			var err error
			if v.value, v.ok, err = valueOf(ctx, s.values, s.stack, name); err != nil {
				return err
			}
		}
		if !v.ok {
			unset = append(unset, name)
			continue
		}
		values[name] = v.value
	}
	var says []string
	if len(undeclared) > 0 {
		says = append(says, notDeclared(undeclared))
	}
	if len(unset) > 0 {
		says = append(says, withoutValue(unset))
	}
	if len(says) > 0 {
		return errors.New("it needs " + strings.Join(says, "; and "))
	}
	for name, value := range values {
		s.known.Declare(name, value)
	}
	return nil
}

// all has the value of every secret that the stack declares. A provider can say
// any of them, and not only those that it is sent: it gets none from ubx's
// environment, but it can have been sent one before, or find it on the machine. They are read once, when a provider has said something.
func (s *stackSecrets) all(ctx context.Context) (*provider.Secrets, error) {
	s.once.Do(func() {
		// ctx can be over already, which may be what an error is about.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
		defer cancel()
		early := make(map[string]secretValue, len(s.names))
		for _, name := range s.names {
			v, ok, err := valueOf(ctx, s.values, s.stack, name)
			if err != nil {
				s.unread = err
				return
			}
			early[name] = secretValue{v, ok}
			if ok {
				s.declared.Declare(name, v)
			}
		}
		s.mu.Lock()
		s.early = early
		s.mu.Unlock()
	})
	return &s.declared, s.unread
}

// readTimeout is how long all may take.
const readTimeout = 10 * time.Second

// Clean satisfies provider.Cleaner. If the values can't be read, nothing of
// what the provider said is repeated.
func (s *stackSecrets) Clean(ctx context.Context, err error) error {
	all, unread := s.all(ctx)
	if unread != nil {
		return fmt.Errorf("a provider could not be started, or it answered with an error. What it said is not repeated here, because it could hold the value of a secret, and those could not be taken out: %w", unread)
	}
	return all.Clean(err)
}

// hide is state, which a provider returned and Redact has been through, with a
// fingerprint for each string that holds the value of a declared secret
// (provider.Secrets.Hide). sent is what the provider was sent.
func (s *stackSecrets) hide(ctx context.Context, salt []byte, state, sent json.RawMessage) (json.RawMessage, error) {
	all, unread := s.all(ctx)
	if unread != nil {
		return nil, fmt.Errorf("what the provider returned is not used, because it could hold the value of a secret, and those could not be looked for: %w", unread)
	}
	return all.Hide(salt, state, sent)
}
