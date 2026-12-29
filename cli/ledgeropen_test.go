package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// commandWith is a command with the flag --ledger, given as v unless that is "-".
func commandWith(t *testing.T, v string) (*cobra.Command, string) {
	t.Helper()
	cmd, flag := &cobra.Command{}, ""
	addLedgerFlag(cmd, &flag)
	if v != "-" {
		if err := cmd.Flags().Set("ledger", v); err != nil {
			t.Fatal(err)
		}
	}
	return cmd, flag
}

// TestLedgerFor: the flag, then the variable, then the working directory if it
// has a ledger.
func TestLedgerFor(t *testing.T) {
	has, hasNone := t.TempDir(), t.TempDir()
	acceptLocalProposal(t, has, "one", "")
	const store = "s3://made:up@acme-ledger/prod/payments/?region=eu-west-1&token=x"
	for name, c := range map[string]struct {
		flag, variable, cwd, want string
	}{
		"the flag":                       {has, "", hasNone, has},
		"the flag before the variable":   {has, store, hasNone, has},
		"the flag before the directory":  {store, "", has, "s3://acme-ledger/prod/payments/?region=eu-west-1"},
		"a flag that names an empty one": {hasNone, store, has, hasNone},
		"the variable":                   {"-", store, has, "s3://acme-ledger/prod/payments/?region=eu-west-1"},
		"a directory in the variable":    {"-", has, hasNone, has},
		"the working directory":          {"-", "", has, "."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(ledgerVariable, c.variable)
			t.Chdir(c.cwd)
			cmd, v := commandWith(t, c.flag)
			at, err := ledgerFor(cmd, "ledger", v)
			if err != nil || at.String() != c.want {
				t.Errorf("%q, %v, want %q", at, err, c.want)
			}
		})
	}
}

// TestLedgerFor_WithoutOne says how to name one, and how a stack begins. What
// was given is not repeated where it can have a login.
func TestLedgerFor_WithoutOne(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	const begins = "ubx mcp --serve <directory>"
	for name, c := range map[string]struct {
		flag, variable string
		says           []string
	}{
		"nothing":              {"-", "", []string{"--ledger <directory or address>", ledgerVariable, begins, "ubx init"}},
		"an empty flag":        {"", "s3://acme/x/", []string{"--ledger is empty"}},
		"not a URI":            {"s3://made:%zzup@acme/x/", "", []string{"--ledger", "not a valid store URI"}},
		"without a scheme":     {"made:up@acme/x", "", []string{"--ledger", "neither a directory nor a valid store URI"}},
		"without slashes":      {"-", "s3:made:up@acme/x", []string{ledgerVariable, "neither a directory nor a valid store URI"}},
		"somebody else's home": {"~somebody/x", "", []string{"absolute path"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(ledgerVariable, c.variable)
			cmd, v := commandWith(t, c.flag)
			at, err := ledgerFor(cmd, "ledger", v)
			if err == nil {
				t.Fatalf("it is %q", at)
			}
			saysAll(t, "the refusal", err.Error(), c.says)
			if strings.Contains(err.Error(), "up@") {
				t.Errorf("the login is in %v", err)
			}
		})
	}
}

// TestOpenLedger_RefusesAPlaceWithoutOne: a command that only reads would say of
// one that nothing is wrong in it.
func TestOpenLedger_RefusesAPlaceWithoutOne(t *testing.T) {
	address, _ := remoteStoreFixture(t)
	empty := t.TempDir()
	for _, v := range []string{empty, filepath.Join(empty, "not-there"), address} {
		for _, args := range [][]string{{"verify"}, {"stats"}, {"revert-plan", nobodysID}, {"promote", nobodysID, "--to", empty}} {
			flag := "--ledger"
			if args[0] == "promote" {
				flag = "--from"
			}
			out, err := runUbx(t, nil, append(args, flag, v)...)
			if exitCode(err) != 2 {
				t.Fatalf("%v on %s: %v\n%s", args, v, err, out)
			}
			saysAll(t, args[0], errText(err), []string{"there is no ledger at " + v, "ubx mcp --serve"})
		}
	}
}

// TestShellWord: what ubx prints to run is run as it stands.
func TestShellWord(t *testing.T) {
	for given, want := range map[string]string{
		"/srv/payments":            "/srv/payments",
		"s3://acme-ledger/prod/x/": "s3://acme-ledger/prod/x/",
		"s3://acme/x/?region=eu-west-1&use_path_style=true": "'s3://acme/x/?region=eu-west-1&use_path_style=true'",
		"/srv/pay ments": "'/srv/pay ments'",
		"/srv/it's":      `'/srv/it'\''s'`,
		"~/x":            "'~/x'",
		"":               "''",
	} {
		if got := shellWord(given); got != want {
			t.Errorf("%q is %s, want %s", given, got, want)
		}
	}
	at := ledgerPlace{address: remoteWithLogin}
	const quoted = "'mem://acme-ledger/payments/?region=eu-west-1'"
	saysAll(t, "the refusal", (&noSettingsError{at, "payments"}).Error(), []string{"ubx init --ledger " + quoted + " --name payments", "ubx mcp --serve " + quoted})
}
