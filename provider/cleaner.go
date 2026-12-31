package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
)

// A provider process is sent the values of declared secrets, and can find one that
// it was not sent: in its state, or in a file of the machine. It can put one into
// anything it says. Launch and Dump are
// the only ways to run one, and both have to be told how to take the secrets
// out. What they return has been cleaned, so nobody further up has to remember
// to do it (UBI-378).

// Cleaner takes the values of secrets out of what a provider says.
type Cleaner interface {
	// Clean is what may be shown of err. If the values can't be read then
	// that is nothing of what err says. ctx can be over already, which may be
	// what err is about.
	Clean(ctx context.Context, err error) error
}

// NoSecrets is the Cleaner for a program that has no stack, and so none that
// a stack declares.
var NoSecrets Cleaner = noSecrets{}

type noSecrets struct{}

func (noSecrets) Clean(_ context.Context, err error) error { return err }

var errNoCleaner = errors.New("the provider was not started: the caller did not say which secrets to take out of what it says")

// cleaned is err as secrets lets it be shown.
func cleaned(ctx context.Context, secrets Cleaner, err error) error {
	if err == nil {
		return nil
	}
	return showing(err, secrets.Clean(ctx, err).Error())
}

// showing is err with msg as its text.
func showing(err error, msg string) error {
	if msg == err.Error() {
		return err
	}
	return &cleanedError{msg: msg, err: err}
}

// cleanedError is err to errors.Is, and says msg. There is no way from it to
// err's own text. To errors.As it is one of the kinds a caller asks for, also
// with msg.
type cleanedError struct {
	msg string
	err error
}

func (e *cleanedError) Error() string { return e.msg }

func (e *cleanedError) Is(target error) bool { return errors.Is(e.err, target) }

func (e *cleanedError) As(target any) bool {
	switch t := target.(type) {
	case **DiagnosticError:
		var was *DiagnosticError
		if errors.As(e.err, &was) {
			*t = &DiagnosticError{Messages: []string{e.msg}, NothingSent: was.NothingSent}
			return true
		}
	case **NotSentError:
		if errors.As(e.err, new(*NotSentError)) {
			*t = &NotSentError{Err: errors.New(e.msg)}
			return true
		}
	case **AnswerError:
		var was *AnswerError
		if errors.As(e.err, &was) {
			*t = &AnswerError{Err: errors.New(e.msg), Read: was.Read}
			return true
		}
	}
	return false
}

// cleanProvider is p with every error cleaned. It does not embed a Provider,
// so a method added to the interface does not compile until it is here.
type cleanProvider struct {
	p       Provider
	secrets Cleaner
}

func (c cleanProvider) ProtocolVersion() int { return c.p.ProtocolVersion() }

func (c cleanProvider) Schema(ctx context.Context) (*Schemas, error) {
	s, err := c.p.Schema(ctx)
	return s, cleaned(ctx, c.secrets, err)
}

func (c cleanProvider) Configure(ctx context.Context, providerSchema *Schema, config json.RawMessage) error {
	return cleaned(ctx, c.secrets, c.p.Configure(ctx, providerSchema, config))
}

func (c cleanProvider) ReadResource(ctx context.Context, resourceSchema *Schema, typeName string, currentState json.RawMessage) (json.RawMessage, error) {
	state, err := c.p.ReadResource(ctx, resourceSchema, typeName, currentState)
	return state, cleaned(ctx, c.secrets, err)
}

func (c cleanProvider) ApplyResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, plannedState, config json.RawMessage, plannedPrivate []byte) (json.RawMessage, error) {
	state, err := c.p.ApplyResourceChange(ctx, resourceSchema, typeName, priorState, plannedState, config, plannedPrivate)
	return state, cleaned(ctx, c.secrets, err)
}

func (c cleanProvider) PlanResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, proposedNewState json.RawMessage) (*Plan, error) {
	plan, err := c.p.PlanResourceChange(ctx, resourceSchema, typeName, priorState, proposedNewState)
	return plan, cleaned(ctx, c.secrets, err)
}

func (c cleanProvider) ValidateResource(ctx context.Context, typeName string) error {
	return cleaned(ctx, c.secrets, c.p.ValidateResource(ctx, typeName))
}

// Dump runs the provider binary at path once with flag, one that makes it
// print JSON and exit, and decodes that into out. Of opts it takes WithEnv,
// WithOnly and WithDir.
func Dump(ctx context.Context, path string, secrets Cleaner, flag string, out any, opts ...Option) error {
	if secrets == nil {
		return errNoCleaner
	}
	var cfg config
	for _, opt := range opts {
		opt(&cfg)
	}
	cmd := exec.CommandContext(ctx, path, flag)
	cmd.Dir = cfg.dir
	cmd.Env = cfg.environment()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return cleaned(ctx, secrets, fmt.Errorf("%w\n%s", err, stderr.String()))
	}
	if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
		return cleaned(ctx, secrets, fmt.Errorf("parse what it printed: %w", err))
	}
	return nil
}
