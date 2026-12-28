package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/core/resolver"
	"github.com/ubiquex/ubiquex/provider"
)

// SecretSource is where the value of one declared secret comes from
// (ADR 0013), an entry of .ubx/config's [secrets] table:
//
//	[secrets]
//	db_password = { env = "PAYMENTS_DB_PASSWORD" }
//
// A change refers to the secret by its name. The value is read when the
// change is applied, from the environment of the process that applies it.
type SecretSource struct {
	Env string `toml:"env" json:"env"`
}

var (
	secretNameRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

const secretSourceForm = `{ env = "NAME_OF_AN_ENVIRONMENT_VARIABLE" }`

// checkSecretsTable refuses a [secrets] table that is not names with one
// known source each. Someone may have put the secret itself there, so no
// error repeats anything but the name.
func checkSecretsTable(tree genericTree) error {
	v, present := tree["secrets"]
	if !present {
		return nil
	}
	table, ok := v.(genericTree)
	if !ok {
		return errors.New("secrets is not a table of names, each with a source such as " + secretSourceForm)
	}
	for _, name := range sortedKeys(table) {
		if !secretNameRe.MatchString(name) {
			return fmt.Errorf("secrets: %q can't be the name of a secret, which has only letters, digits, _, - and .", name)
		}
		source, ok := table[name].(genericTree)
		if !ok {
			return fmt.Errorf("secrets.%s says no source. It has to be %s: ubx never takes the value itself from a config file. If one was written there, it is on disk now, and maybe in version control, so replace it at the provider", name, secretSourceForm)
		}
		if len(source) != 1 {
			return fmt.Errorf("secrets.%s has to have exactly one source: %s", name, secretSourceForm)
		}
		env, ok := source["env"]
		if !ok {
			return fmt.Errorf("secrets.%s has a source that ubx does not know. The only one there is: %s", name, secretSourceForm)
		}
		if s, ok := env.(string); !ok || !envNameRe.MatchString(s) {
			return fmt.Errorf("secrets.%s: env is not the name of an environment variable (letters, digits and _). It takes the name, never the value", name)
		}
	}
	return nil
}

// parseErrorLine finds the line at the start of what a parser says, where no
// contents of the file are yet: "toml: line 3 ...", ": yaml: line 3: ..." or
// ":3,5-9: ...".
var parseErrorLine = regexp.MustCompile(`^\W*(?:toml: |yaml: )?(?:line )?([0-9]+)\b`)

// withoutFileContents is err, from parsing the config file at path, without
// what the parser quotes of it, if the file may have a secrets table.
func withoutFileContents(path string, err error) error {
	data, readErr := os.ReadFile(path)
	if readErr != nil || !strings.Contains(string(data), "secrets") {
		return err
	}
	where := ""
	if m := parseErrorLine.FindStringSubmatch(strings.ReplaceAll(err.Error(), path, "")); m != nil {
		where = " at line " + m[1]
	}
	return fmt.Errorf("it can't be read%s. The file has secrets, so what is wrong there is not repeated here", where)
}

// SecretValues has the values of declared secrets. All of ubx takes them from
// its environment (envSecrets). A program that runs the MCP server can have them
// come from somewhere else (ADR 0015).
type SecretValues interface {
	// Value is the value now of the secret that stack's .ubx/config declares
	// as name, with source. ok is false if it has none. An error says that
	// this is not known. Its text is shown to nobody, because it could hold
	// the value, so log what has to be known.
	Value(ctx context.Context, stack, name string, source SecretSource) (value string, ok bool, err error)
}

type envSecrets struct{}

func (envSecrets) Value(_ context.Context, _, _ string, source SecretSource) (string, bool, error) {
	v, ok := os.LookupEnv(source.Env)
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
func valueOf(ctx context.Context, values SecretValues, stack, name string, source SecretSource) (string, bool, error) {
	v, ok, err := values.Value(ctx, stack, name, source)
	if err != nil {
		return "", false, &unreadSecret{name, err}
	}
	return v, ok && strings.TrimSpace(v) != "", nil
}

// secretNames are the names that cfg declares, sorted.
func secretNames(cfg *Config) []string {
	names := make([]string, 0, len(cfg.Secrets))
	for name := range cfg.Secrets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// resolveSecrets lets Resolve take references to the secrets cfg declares.
func resolveSecrets(cfg *Config) resolver.ResolveOption {
	return resolver.WithSecrets(secretNames(cfg))
}

// secretsWithoutValue returns which of names have no value now: they are
// not declared, or their variable is not set, or empty. It is what `plan`
// says about them, and it keeps nothing.
func secretsWithoutValue(ctx context.Context, cfg *Config, values SecretValues, names []string) ([]string, error) {
	var out []string
	for _, name := range names {
		source, ok := cfg.Secrets[name]
		if ok {
			var err error
			if _, ok, err = valueOf(ctx, values, cfg.Stack, name, source); err != nil {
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
	return "there is no value here now for " + nameSecrets(notSet) + ". " + maybeNeeded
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
		if _, ok := cfg.Secrets[n]; !ok {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return fmt.Errorf("the change refers to %s, which the stack's .ubx/config does not declare. %s", nameSecrets(unknown), resolver.DeclaredSecrets(secretNames(cfg)))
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
		return fmt.Errorf("the change needs %s, %s", nameSecrets(unset), notSetHere)
	}
	return nil
}

const notSetHere = "whose environment variable is not set, or is empty, where ubx runs. The stack's .ubx/config says which variable it is"

func nameSecrets(names []string) string {
	if len(names) == 1 {
		return "the secret " + names[0]
	}
	return "the secrets " + strings.Join(names, ", ")
}

// applySecrets are the declared secrets of one apply. read, which
// executor.Ship calls before it applies anything, and again for a secret that
// a modify turns out to need, is the one place that takes a value from its
// source. The adapters of the apply share known, put
// the values into what they send, and take them out of what comes back.
type applySecrets struct {
	stack   string
	sources map[string]SecretSource
	values  SecretValues
	known   *provider.Secrets
}

func newApplySecrets(cfg *Config, values SecretValues) *applySecrets {
	return &applySecrets{stack: cfg.Stack, sources: cfg.Secrets, values: values, known: &provider.Secrets{}}
}

func (s *applySecrets) option(ctx context.Context) executor.ShipOption {
	return executor.ReadSecrets(func(names []string) error { return s.read(ctx, names) })
}

func (s *applySecrets) read(ctx context.Context, names []string) error {
	values := make(map[string]string, len(names))
	var undeclared, unset []string
	for _, name := range names {
		source, ok := s.sources[name]
		if !ok {
			undeclared = append(undeclared, name)
			continue
		}
		value, ok, err := valueOf(ctx, s.values, s.stack, name, source)
		if err != nil {
			return err
		}
		if !ok {
			unset = append(unset, name)
			continue
		}
		values[name] = value
	}
	var says []string
	if len(undeclared) > 0 {
		says = append(says, nameSecrets(undeclared)+", which the stack's .ubx/config does not declare")
	}
	if len(unset) > 0 {
		says = append(says, nameSecrets(unset)+", "+notSetHere)
	}
	if len(says) > 0 {
		return errors.New("it needs " + strings.Join(says, "; and "))
	}
	for name, value := range values {
		s.known.Declare(name, value)
	}
	return nil
}

// clean is an error from starting a provider, without the secrets. A
// provider inherits ubx's environment, and what it printed before it gave up
// is in the error. This one comes before read, or instead of it. If the values
// can't be read, nothing of what the provider printed is repeated.
func (s *applySecrets) clean(ctx context.Context, err error) error {
	if s == nil || err == nil {
		return err
	}
	// ctx can be over already, which may be what err says.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanTimeout)
	defer cancel()
	var all provider.Secrets
	for name, source := range s.sources {
		v, ok, unread := valueOf(ctx, s.values, s.stack, name, source)
		if unread != nil {
			return &notCleaned{unread, err}
		}
		if ok {
			all.Declare(name, v)
		}
	}
	return all.Clean(err)
}

// cleanTimeout is how long clean may take to read the values.
const cleanTimeout = 10 * time.Second

// notCleaned is err, which can hold the values of secrets, when unread kept
// them from being taken out. err is for errors.Is, and never printed.
type notCleaned struct{ unread, err error }

func (e *notCleaned) Error() string {
	return "a provider could not be started or asked for its schema. What it said is not repeated here, because it could hold the value of a secret, and those could not be taken out: " + e.unread.Error()
}
func (e *notCleaned) Unwrap() error { return e.err }
