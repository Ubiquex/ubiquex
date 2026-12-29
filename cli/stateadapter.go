package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
	"github.com/ubiquex/ubiquex/provider"
)

// stateReaderAdapter adapts a provider.Provider to core.StateReader. core
// deliberately doesn't import package provider (see core/scan.go); this is
// the small translation layer that lives at the one place that needs both.
//
// salt (UBI-23, ubiquex-knowledge/records/retired/architecture.md -- Secrets) is this ledger
// directory's redaction salt (core.Ledger.Salt) -- ReadResource redacts
// every Sensitive-flagged attribute before core ever sees the observed
// state, since this adapter is the one place that still holds the
// concrete *provider.Schema (hence its Sensitive flags) before it's
// type-erased to core.StateReader's opaque `any`. source (UBI-24,
// ubiquex-knowledge/records/retired/architecture.md -- Sensitive overrides) is the provider's
// Terraform-source identity (e.g. "hashicorp/helm") -- the same string
// already threaded through as ScanRequest.ProviderSource (UBI-21) -- so
// provider.Redact can also consult the (source, type) -keyed override
// table alongside the schema's own Sensitive flags.
type stateReaderAdapter struct {
	p      provider.Provider
	salt   []byte
	source string

	// secrets is every sensitive value this provider was sent or gave back,
	// for taking them out of its errors (provider.Secrets). Every error it
	// returns passes through here on its way into an apply record or a
	// tool's answer.
	//
	// It also has the declared secrets that an apply sends (ADR 0013). It is
	// stack's known.
	secrets *provider.Secrets

	// stack is the secrets that the stack declares. The provider's errors have
	// been through it by the time they get here (provider.Launch). What it
	// returns has not.
	stack *stackSecrets

	program *core.ProviderProgram // see Program

	// identity is resource type -> the attribute names that identify one
	// instance, when the provider was able to say. Populated from the
	// snapshot's own identity.json for a dynamic provider; nil for a
	// Terraform registry provider, which has no such file and for which
	// the "id" convention the fallback assumes is genuinely correct.
	// See ApplyResourceChange for what it is used for.
	identity map[string][]string
}

func (a stateReaderAdapter) Schema(ctx context.Context) (any, map[string]any, error) {
	schemas, err := a.p.Schema(ctx)
	if err != nil {
		return nil, nil, a.secrets.Clean(err)
	}
	resources := make(map[string]any, len(schemas.Resources))
	for name, s := range schemas.Resources {
		resources[name] = s
	}
	return schemas.Provider, resources, nil
}

func (a stateReaderAdapter) Configure(ctx context.Context, providerSchema any, config json.RawMessage) error {
	ps, ok := providerSchema.(*provider.Schema)
	if !ok {
		return fmt.Errorf("stateReaderAdapter: unexpected provider schema type %T", providerSchema)
	}
	if a.stack != nil && a.stack.recorded {
		var err error
		if config, err = a.withSecrets(ctx, ps.Block, config); err != nil {
			return a.secrets.Clean(err)
		}
	}
	a.secrets.Learn(a.source, "", ps.Block, a.salt, config)
	return a.secrets.Clean(a.p.Configure(ctx, ps, config))
}

// withSecrets is config, the settings that the ledger has for a provider, with
// the value of each secret that they refer to. This is the only place that has
// both, and what it returns goes to the provider and nowhere else. The values are
// known from here on, so they are taken out of what the provider says.
func (a stateReaderAdapter) withSecrets(ctx context.Context, block provider.Block, config json.RawMessage) (json.RawMessage, error) {
	if err := refuseWrittenOut(a.source, block, config); err != nil {
		return nil, err
	}
	names, err := secretsInSettings(config)
	if err != nil || len(names) == 0 {
		return config, err
	}
	if err := a.stack.read(ctx, names); err != nil {
		return nil, fmt.Errorf("the provider %s was not set up: %w", a.source, err)
	}
	return a.secrets.FillSettings(config)
}

// refuseWrittenOut refuses settings of a provider, from the ledger, that have
// the value of a secret in them. Only the schema knows it for a setting whose
// name doesn't say so (core.StackSettings), so it is asked when the provider is
// first used, and before it is configured.
func refuseWrittenOut(source string, block provider.Block, config any) error {
	raw, err := json.Marshal(config)
	if err != nil {
		return err
	}
	paths, err := provider.WrittenOut(source, block, raw)
	if err != nil || len(paths) == 0 {
		return err
	}
	return fmt.Errorf("the settings of the provider %s in the ledger have a value written out for %s, and its schema says that this is sensitive. The provider was not configured. "+
		"Replace the value at the provider, because the ledger keeps this one for good. Then propose settings that refer to a secret there, as {\"$secret\": {\"name\": \"...\"}}, with the plan tool of ubx mcp, and have them approved",
		source, strings.Join(paths, ", "))
}

func (a stateReaderAdapter) ReadResource(ctx context.Context, resourceSchema any, typeName string, currentState json.RawMessage) (json.RawMessage, error) {
	rs, ok := resourceSchema.(*provider.Schema)
	if !ok {
		return nil, fmt.Errorf("stateReaderAdapter: unexpected resource schema type %T", resourceSchema)
	}
	a.learn(typeName, rs, currentState)
	observed, err := a.p.ReadResource(ctx, rs, typeName, currentState)
	if err != nil {
		return nil, a.secrets.Clean(err)
	}
	if len(observed) == 0 {
		return observed, nil
	}
	a.learn(typeName, rs, observed)
	a.secrets.Read(typeName, a.salt, observed)
	redacted, err := provider.Redact(a.source, typeName, rs.Block, a.salt, observed)
	if err != nil {
		return nil, a.secrets.Clean(err)
	}
	return a.stack.hide(ctx, a.salt, redacted, nil)
}

// ApplyResourceChange satisfies executor.Applier (UBI-26, ubiquex-knowledge/docs/engine/executor.md)
// on top of the same stateReaderAdapter ReadResource already uses --
// stateReaderAdapter now implements both core.StateReader and
// executor.Applier, so newStateReader/newApplier are two views of the same
// concrete adapter, not two implementations. Redaction applies here in
// exactly the same way as ReadResource (ubiquex-knowledge/docs/engine/schema.md's apply-record
// amendment: "provider_result... MUST go through provider.Redact... before
// ever being written into an apply record" -- a live secret is exactly as
// reachable through an apply's returned attributes as through a read's).
//
// A provider.DiagnosticError -- a real, structured ERROR-severity
// diagnostic, never a transport/RPC-level failure -- is wrapped as
// executor.TerminalError, the signal core/executor's own state machine
// uses to classify "terminal" (never retried within one ship invocation)
// rather than "retryable" (ubiquex-knowledge/docs/engine/executor.md's error taxonomy). Any other
// error (a dropped connection, a context deadline, ...) is returned as-is,
// since core/executor already treats "anything that isn't a TerminalError"
// as retryable.
func (a stateReaderAdapter) ApplyResourceChange(ctx context.Context, resourceSchema any, typeName string, priorState, plannedState json.RawMessage, plannedPrivate []byte) (json.RawMessage, json.RawMessage, error) {
	rs, ok := resourceSchema.(*provider.Schema)
	if !ok {
		return nil, nil, &executor.NotSentError{Err: fmt.Errorf("stateReaderAdapter: unexpected resource schema type %T", resourceSchema)}
	}
	// ubiquex-knowledge/docs/engine/executor.md -- "Constructing PlannedState without planning":
	// config is set identically to plannedState, since a revert has no
	// separate "desired config" distinct from the value being restored to.
	// plannedPrivate is threaded through unmodified -- required for a
	// destroy (UBI-30), always nil for every other kind.
	prior, planned, _, err := a.toSend(typeName, rs, priorState, plannedState)
	if err != nil {
		return nil, nil, &executor.NotSentError{Err: err}
	}
	result, err := a.p.ApplyResourceChange(ctx, rs, typeName, prior, planned, planned, plannedPrivate)
	if err != nil {
		err = a.secrets.Clean(err)
		return nil, nil, applyError(err)
	}
	if len(result) == 0 {
		return result, nil, nil
	}
	a.learn(typeName, rs, result)
	redacted, err := provider.Redact(a.source, typeName, rs.Block, a.salt, result)
	if err != nil {
		return nil, nil, a.secrets.Clean(err)
	}
	if redacted, err = a.secrets.Hide(a.salt, redacted, plannedState); err != nil {
		return nil, nil, a.secrets.Clean(err)
	}
	// The change may use none of the stack's secrets, and the provider can
	// return one all the same.
	if redacted, err = a.stack.hide(ctx, a.salt, redacted, plannedState); err != nil {
		return nil, nil, a.secrets.Clean(err)
	}
	// UBI-63 session 2: this is the one place a concrete schema is
	// actually in scope for a fresh create's own ApplyResourceChange
	// call (executor.Applier's own resourceSchema parameter stays
	// opaque, core/executor's provider-import-free boundary) -- so the
	// lookup key is computed here, using the real schema's own Required
	// attribute names, rather than left to core.DeriveLookupFromResult's
	// own id-only default (core/apply.go's own doc comment: "id" alone
	// doesn't round-trip back into a working re-read for every real
	// resource type, aws_iam_role_policy_attachment confirmed live).
	// The provider's own answer wins when it has one.
	//
	// The derivation below asks the schema, and the schema cannot say:
	// tfplugin6 gives an attribute Required/Optional/Computed/Sensitive
	// and nothing that means "this is how you find the resource again".
	// So it guesses the Terraform way, "id" or else the Required
	// attributes, which is right for a registry provider and wrong for a
	// CloudFormation one, whose identifier is readOnly and therefore
	// Computed and therefore deliberately excluded here. Measured against
	// the real AWS snapshot, that left 10% of resource types with no
	// lookup key at all and 53% with one that could not re-find the
	// resource, which meant they could not be destroyed and were never
	// drift-checked.
	//
	// A dynamic provider's snapshot now publishes the answer directly
	// (provider.ReadSnapshotIdentity), so when it is present it is used
	// verbatim rather than re-derived. Absent falls through unchanged,
	// which is every registry provider and every snapshot published
	// before identity.json existed.
	if ident := a.identity[typeName]; len(ident) > 0 {
		if lookup := core.DeriveLookupFromResult(redacted, ident); len(lookup) > 0 {
			return redacted, lookup, nil
		}
		// Declared identity that produced nothing means the observed
		// result did not carry the attributes the provider named. Falling
		// through is right: a partial key is worse than the old guess,
		// and the guess at least has a chance of finding an "id".
	}

	var requiredAttrs []string
	for _, attr := range rs.Block.Attributes {
		if attr.Required {
			requiredAttrs = append(requiredAttrs, attr.Name)
		}
	}
	lookup := core.DeriveLookupFromResult(redacted, requiredAttrs)
	return redacted, lookup, nil
}

// CheckApply satisfies executor.Applier (UBI-350): what ApplyResourceChange
// above does before it asks the provider, with the same errors.
func (a stateReaderAdapter) CheckApply(ctx context.Context, resourceSchema any, typeName string, priorState, plannedState json.RawMessage) (map[string]core.SecretUse, error) {
	rs, ok := resourceSchema.(*provider.Schema)
	if !ok {
		return nil, &executor.NotSentError{Err: fmt.Errorf("stateReaderAdapter: unexpected resource schema type %T", resourceSchema)}
	}
	prior, planned, used, err := a.toSend(typeName, rs, priorState, plannedState)
	if err != nil {
		return nil, &executor.NotSentError{Err: err}
	}
	if err := provider.CheckApply(ctx, rs, prior, planned, planned); err != nil {
		return nil, applyError(a.secrets.Clean(err))
	}
	var uses map[string]core.SecretUse
	for path, u := range used {
		if uses == nil {
			uses = make(map[string]core.SecretUse, len(used))
		}
		uses[path] = core.SecretUse{Reference: u.Reference, SHA256: u.SHA256}
	}
	return uses, nil
}

// SensitivePlaces satisfies core.SensitivePlacer.
func (a stateReaderAdapter) SensitivePlaces(resourceSchema any, typeName string) ([]string, bool) {
	rs, ok := resourceSchema.(*provider.Schema)
	if !ok || rs == nil {
		return nil, false
	}
	return provider.SensitivityOf(a.source, typeName, rs.Block).Places(), true
}

// FitState satisfies core.StateFitter.
func (a stateReaderAdapter) FitState(resourceSchema any, state json.RawMessage) json.RawMessage {
	rs, ok := resourceSchema.(*provider.Schema)
	if !ok || rs == nil {
		return nil
	}
	return provider.FitState(rs.Block, state)
}

func (a stateReaderAdapter) learn(typeName string, rs *provider.Schema, state json.RawMessage) {
	a.secrets.Learn(a.source, typeName, rs.Block, a.salt, state)
}

// toSend is a request's two states as they go to the provider. In both, each
// reference to a declared secret becomes its value (uses says where the
// planned one has one; the prior one has only those that are sent again as
// they were), and the fingerprint of a value this provider was sent or
// gave back becomes that value: core holds only the redacted form of what it
// has just read, and the prior state has to be the real one.
func (a stateReaderAdapter) toSend(typeName string, rs *provider.Schema, prior, planned json.RawMessage) (outPrior, outPlanned json.RawMessage, uses map[string]provider.SecretUse, err error) {
	outPlanned, uses, err = a.secrets.Fill(a.source, typeName, rs.Block, a.salt, planned)
	if err == nil {
		prior, _, err = a.secrets.Fill(a.source, typeName, rs.Block, a.salt, prior)
	}
	if err != nil {
		return nil, nil, nil, a.secrets.Clean(err)
	}
	a.learn(typeName, rs, prior)
	a.learn(typeName, rs, outPlanned)
	outPrior = a.secrets.Restore(a.source, typeName, rs.Block, a.salt, prior)
	outPlanned = a.secrets.Restore(a.source, typeName, rs.Block, a.salt, outPlanned)
	return outPrior, outPlanned, uses, nil
}

// applyError says of an apply error what core/executor needs to know: that
// the provider answered with a diagnostic, or that it was never asked.
func applyError(err error) error {
	var diag *provider.DiagnosticError
	var notSent *provider.NotSentError
	switch {
	case errors.As(err, &notSent):
		return &executor.NotSentError{Err: err}
	case errors.As(err, &diag):
		return &executor.TerminalError{Err: err}
	}
	return err
}

// PlanResourceChange satisfies executor.Applier (UBI-30, ubiquex-knowledge/docs/engine/executor.md's
// own correction) -- a real plan call is unconditionally required before a
// destroy's own ApplyResourceChange (see that method's own doc comment for
// why). Diagnostic classification mirrors ApplyResourceChange's own
// exactly: a real, structured ERROR-severity diagnostic becomes an
// executor.TerminalError; anything else (a dropped connection, a context
// deadline) is returned as-is and treated as retryable.
func (a stateReaderAdapter) PlanResourceChange(ctx context.Context, resourceSchema any, typeName string, priorState, proposedNewState json.RawMessage) (json.RawMessage, []byte, error) {
	rs, ok := resourceSchema.(*provider.Schema)
	if !ok {
		return nil, nil, fmt.Errorf("stateReaderAdapter: unexpected resource schema type %T", resourceSchema)
	}
	prior, proposed, _, err := a.toSend(typeName, rs, priorState, proposedNewState)
	if err != nil {
		return nil, nil, err
	}
	plannedState, plannedPrivate, err := a.p.PlanResourceChange(ctx, rs, typeName, prior, proposed)
	if err != nil {
		err = a.secrets.Clean(err)
		var diag *provider.DiagnosticError
		if errors.As(err, &diag) {
			return nil, nil, &executor.TerminalError{Err: err}
		}
		return nil, nil, err
	}
	return plannedState, plannedPrivate, nil
}

// newStateReader wraps a provider.Provider as a core.StateReader. salt is
// the ledger directory's redaction salt (core.Ledger.Salt); source is the
// provider's registry source (e.g. "hashicorp/aws"), empty for a raw
// --provider path -- see stateReaderAdapter's own doc comment. secrets are the
// ones that the stack declares.
func newStateReader(p provider.Provider, salt []byte, source string, secrets *stackSecrets) core.StateReader {
	return newAdapter(p, salt, source, secrets)
}

// newApplier wraps a provider.Provider as an executor.Applier (UBI-26) --
// the same stateReaderAdapter newStateReader builds, since it now
// implements ApplyResourceChange too. Returned as executor.Applier so
// ship.go's own call site never needs to know the concrete adapter type.
func newApplier(p provider.Provider, salt []byte, source string, secrets *stackSecrets) executor.Applier {
	return newAdapter(p, salt, source, secrets)
}

func newAdapter(p provider.Provider, salt []byte, source string, secrets *stackSecrets) stateReaderAdapter {
	return stateReaderAdapter{p: p, salt: salt, source: source, secrets: secrets.known, stack: secrets}
}

// newApplierWithIdentity is newApplier for a provider that publishes its
// own identity map. Only the dynamic launch path has one; see
// stateReaderAdapter.identity and ApplyResourceChange.
func newApplierWithIdentity(p provider.Provider, salt []byte, source string, secrets *stackSecrets, identity map[string][]string, program *core.ProviderProgram) executor.Applier {
	a := newAdapter(p, salt, source, secrets)
	a.identity, a.program = identity, program
	return a
}

// Program is what an apply record says ran as this provider, or nil if the
// version in the proposal says it already.
func (a stateReaderAdapter) Program() *core.ProviderProgram { return a.program }

// IdentityAttributes implements core.ResourceIdentityPublisher (UBI-270).
//
// The map was already here, already correct, and already consulted on the
// way OUT: ApplyResourceChange uses it to derive the lookup key to record
// after a create succeeds. It was unreachable on the way IN, so a scan
// that needed the same answer from a human got "check the provider schema
// for its required lookup fields" while this adapter could have named the
// attributes exactly. This is the whole fix: one method, no new data, no
// new acquisition, no new parsing.
//
// The nil/absent case is real and must stay real. identity is nil for a
// Terraform-registry provider (no snapshot exists to publish one) and for
// any snapshot cut before identity.json existed, and a missing entry for
// one type means the same thing. All three report "cannot say" rather than
// "this type has no identity", which is what lets core fall through to
// lookuphints and then to an honest generic answer instead of asserting
// something false.
func (a stateReaderAdapter) IdentityAttributes(resourceType string) ([]string, bool) {
	attrs, ok := a.identity[resourceType]
	if !ok || len(attrs) == 0 {
		return nil, false
	}
	return attrs, true
}
