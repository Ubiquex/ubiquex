package cli

import (
	"reflect"
	"strings"
	"testing"
)

// noSecrets are those of a stack that declares none.
func noSecrets() *stackSecrets { return newStackSecrets(&Config{}, envSecrets{}) }

// TestApplySecrets_Read: everything that is missing is named at once,
// with its variable, and white space is no value.
func TestApplySecrets_Read(t *testing.T) {
	t.Setenv("UBX_SECRET_SET", "made-up")
	t.Setenv("UBX_SECRET_EMPTY", "")
	t.Setenv("UBX_SECRET_BLANK", " \n")
	cfg := &Config{Secrets: []string{"set", "empty", "blank", "unset"}}
	secrets := newStackSecrets(cfg, envSecrets{})
	err := secrets.read(t.Context(), []string{"set", "empty", "blank", "unset", "other"})
	if err == nil {
		t.Fatal("no error")
	}
	saysAll(t, "missing", err.Error(), []string{"the secret other, which the stack's settings do not name", "the secrets empty, blank, unset, which have no value where ubx runs: UBX_SECRET_EMPTY, UBX_SECRET_BLANK, UBX_SECRET_UNSET are not set, or are empty"})
	if strings.Contains(err.Error(), "made-up") {
		t.Error(err)
	}
	if err := secrets.read(t.Context(), []string{"set"}); err != nil {
		t.Error(err)
	}
	if got, err := secretsWithoutValue(t.Context(), cfg, envSecrets{}, []string{"blank", "empty", "set", "unset"}); err != nil || !reflect.DeepEqual(got, []string{"blank", "empty", "unset"}) {
		t.Errorf("%v", got)
	}
}
