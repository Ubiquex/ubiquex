package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc"

	"github.com/ubiquex/ubiquex/provider/tfplugin5"
	"github.com/ubiquex/ubiquex/provider/tfplugin6"
)

// ubxTerraformVersion is what ubx reports as its "terraform_version" in
// Configure/ConfigureProvider calls. ubx is not Terraform, but providers use
// this purely for their own logging/telemetry, and some gate behavior on a
// minimum version — report a recent Terraform release rather than an empty
// or clearly-fictitious string.
const ubxTerraformVersion = "1.9.0"

// Provider is ubx's protocol-agnostic view of a launched provider binary. A
// Provider always speaks exactly one wire protocol (5 or 6); which one was
// negotiated during the handshake (see handshake.go) determines which
// concrete implementation backs it. Callers never need to branch on
// protocol version themselves.
type Provider interface {
	// ProtocolVersion reports which tfplugin wire protocol this provider
	// negotiated: 5 or 6.
	ProtocolVersion() int

	// Schema fetches the provider's full schema dump.
	Schema(ctx context.Context) (*Schemas, error)

	// Configure performs the provider's one-time initialization.
	// providerSchema is Schemas.Provider from a prior Schema call — its
	// attribute types are what config gets encoded against. config is a
	// JSON object shaped per those attributes; any attribute it omits is
	// sent as null.
	Configure(ctx context.Context, providerSchema *Schema, config json.RawMessage) error

	// ReadResource fetches the live state of one resource instance.
	// resourceSchema is Schemas.Resources[typeName] from a prior Schema
	// call. currentState is a JSON object shaped per that schema's
	// attributes (at minimum, whatever the provider needs to identify the
	// resource, e.g. "bucket" for aws_s3_bucket); omitted attributes are
	// sent as null. Returns the provider's view of the resource's current
	// state, as JSON shaped the same way.
	ReadResource(ctx context.Context, resourceSchema *Schema, typeName string, currentState json.RawMessage) (json.RawMessage, error)

	// ApplyResourceChange asks the provider to move a resource from
	// priorState to plannedState (UBI-26, ubiquex-knowledge/docs/engine/executor.md). Both are JSON
	// objects shaped per resourceSchema's attributes, the same convention
	// ReadResource's currentState uses. config is sent identically to
	// plannedState (see ubiquex-knowledge/docs/engine/executor.md — "Constructing PlannedState
	// without planning": v1 has no separate desired-config distinct from
	// the value being restored to). plannedPrivate is empty for every kind
	// this codebase shipped before UBI-30's own correction (create/modify's
	// "no separate plan phase" shortcut needs none) — a destroy is the one
	// exception: it MUST carry the real bytes a matching PlanResourceChange
	// call returned, verified empirically (UBI-30, ubiquex-knowledge/docs/engine/executor.md's own
	// correction) against a real, complex SDKv2 AWS provider: without them,
	// the provider's own internal shim doesn't recognize this as a genuine
	// destroy at all and silently no-ops, returning success without
	// deleting anything. Returns the provider's post-apply state. An error
	// satisfying errors.As(err, *DiagnosticError) means the provider itself
	// returned a real, structured ERROR diagnostic — never a transport/
	// RPC-level failure — which core/executor's caller (see
	// cli/stateadapter.go) uses to classify "terminal" (ubiquex-knowledge/docs/engine/executor.md's
	// error taxonomy) rather than blindly retrying.
	//
	// An *AnswerError means that the provider made the change, and answered with
	// a state that can't be read.
	ApplyResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, plannedState, config json.RawMessage, plannedPrivate []byte) (json.RawMessage, error)

	// PlanResourceChange asks the provider about the change from priorState to
	// proposedNewState, which are as in ApplyResourceChange. It changes nothing.
	// config is sent identically to proposedNewState.
	//
	// A modify is asked about for Plan.Replace: whether it can be made without a
	// new resource (ADR 0024). A *DiagnosticError is a refusal.
	//
	// A destroy needs Plan.Private in its ApplyResourceChange. Found with a real,
	// complex SDKv2 provider (UBI-30): without it such a provider doesn't take the
	// request for a destroy, deletes nothing and reports success. priorPrivate is
	// always empty here, because this codebase never keeps a resource's own private
	// bytes: each plan is, for the provider, the first one of this resource.
	PlanResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, proposedNewState json.RawMessage) (*Plan, error)

	// ValidateResource asks the provider what it thinks of a resource of type
	// typeName without any config. That is of use only for a type that Schema
	// doesn't have: one of ubx's own providers can say why (WhyNotOffered). It
	// is a *DiagnosticError then.
	ValidateResource(ctx context.Context, typeName string) error
}

// newProvider builds the protocol-appropriate Provider for a negotiated
// wire version over an already-dialed connection.
func newProvider(version int, conn *grpc.ClientConn) (Provider, error) {
	switch version {
	case 5:
		return &v5Provider{client: tfplugin5.NewProviderClient(conn)}, nil
	case 6:
		return &v6Provider{client: tfplugin6.NewProviderClient(conn)}, nil
	default:
		return nil, fmt.Errorf("%w: negotiated protocol version %d", ErrProtocolMismatch, version)
	}
}

// DiagnosticError wraps one or more ERROR-severity diagnostics a provider
// RPC returned -- as opposed to a transport/RPC-level failure (a dropped
// connection, a context deadline, ...), which surfaces as a plain,
// undecorated error instead. This distinction matters beyond ApplyResourceChange
// (UBI-26): it's what lets a caller (cli/stateadapter.go) classify a real,
// structured provider answer as "terminal" rather than something merely
// ambiguous or transient -- ubiquex-knowledge/docs/engine/executor.md's error taxonomy is built on
// exactly this signal.
type DiagnosticError struct {
	Messages []string

	// NothingSent is that the answer to an ApplyResourceChange had ubx's mark for
	// it in Private, {"ubx":{"sent":false}}: no request that makes or changes
	// something has left the provider. It means something only from one of ubx's own
	// providers. Another one can put there what it wants.
	NothingSent bool
}

func (e *DiagnosticError) Error() string {
	return fmt.Sprintf("provider returned %d diagnostic error(s): %s", len(e.Messages), strings.Join(e.Messages, "; "))
}

// diagnosticError renders a set of provider diagnostics as a single
// *DiagnosticError, or nil if none of them are error-severity. Warnings are
// ignored here — ubx has no channel to surface them to yet.
func diagnosticError[D any](diags []D, severity func(D) int32, errorSeverity int32, text func(D) string) error {
	var msgs []string
	for _, d := range diags {
		if severity(d) == errorSeverity {
			msgs = append(msgs, text(d))
		}
	}
	if len(msgs) == 0 {
		return nil
	}
	return &DiagnosticError{Messages: msgs}
}

// withMark is err, a *DiagnosticError or nil, with what private says about it.
func withMark(err error, private []byte) error {
	var diag *DiagnosticError
	if !errors.As(err, &diag) {
		return err
	}
	var mark struct {
		Ubx struct {
			Sent *bool `json:"sent"`
		} `json:"ubx"`
	}
	diag.NothingSent = json.Unmarshal(private, &mark) == nil && mark.Ubx.Sent != nil && !*mark.Ubx.Sent
	return err
}

// noConfig is a null on the wire.
var noConfig = []byte{0xc0}

// WhyNotOffered is the reason in said, what ValidateResource returned for a type
// that the provider doesn't offer, or "" if there is none. One of ubx's own
// providers says `unknown resource type "x": the reason`, and the first half
// alone if it knows no more than ubx. Every other provider only repeats that it
// has no such type. The text is the provider's.
func WhyNotOffered(said error, typeName string) string {
	if said == nil {
		return ""
	}
	_, reason, _ := strings.Cut(said.Error(), fmt.Sprintf("unknown resource type %q: ", typeName))
	return reason
}

// NotSentError is an ApplyResourceChange error from before the request left
// ubx, so the provider was not asked to change anything (UBI-350). Nothing
// from the RPC itself is one, however it failed: a request may have arrived
// even when its answer did not.
type NotSentError struct{ Err error }

func (e *NotSentError) Error() string { return e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

// CheckApply is everything ApplyResourceChange does before it asks the
// provider, without asking it. A caller that records that a call is about to
// be made can find out first that it can't be.
func CheckApply(ctx context.Context, resourceSchema *Schema, priorState, plannedState, config json.RawMessage) error {
	_, _, _, err := encodeApply(ctx, resourceSchema, priorState, plannedState, config)
	return err
}

// encodeApply encodes the three values of an apply request. Its error is a
// NotSentError.
func encodeApply(ctx context.Context, resourceSchema *Schema, priorState, plannedState, config json.RawMessage) (prior, planned, conf []byte, err error) {
	// priorState keeps the plain encoder: it either represents an
	// already-observed, fully concrete resource (drift_revert; every
	// attribute present) or a genuine from-scratch create, encoded as
	// literal JSON "null" by the caller (core/executor) -- ctyjson's own
	// null-token handling already produces the correct top-level
	// cty.NullVal(ty) for that case, no unknown-awareness needed here.
	// plannedState/config use the unknown-aware encoder (ctyvalue.go's
	// UBI-27 fix): a $computed marker, or a schema-Computed attribute the
	// resolved config never set at all, both need to reach the wire as a
	// real cty.UnknownVal, not Null. What priorState has and they don't is Null.
	if prior, err = encodeDynamicValue(resourceSchema.Block, priorState); err != nil {
		return nil, nil, nil, &NotSentError{fmt.Errorf("encode prior state: %w", err)}
	}
	if planned, err = encodeUnknownAwareDynamicValue(resourceSchema.Block, plannedState, priorState); err != nil {
		return nil, nil, nil, &NotSentError{fmt.Errorf("encode planned state: %w", err)}
	}
	if conf, err = encodeUnknownAwareDynamicValue(resourceSchema.Block, config, priorState); err != nil {
		return nil, nil, nil, &NotSentError{fmt.Errorf("encode config: %w", err)}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, &NotSentError{fmt.Errorf("stopped before asking the provider: %w", err)}
	}
	return prior, planned, conf, nil
}

type v6Provider struct {
	client tfplugin6.ProviderClient
}

func (p *v6Provider) ProtocolVersion() int { return 6 }

func (p *v6Provider) Schema(ctx context.Context) (*Schemas, error) {
	resp, err := p.client.GetProviderSchema(ctx, &tfplugin6.GetProviderSchema_Request{})
	if err != nil {
		return nil, err
	}
	if err := diagnosticErrorV6(resp.Diagnostics); err != nil {
		return nil, err
	}
	r := newReader()
	providerSchema, err := r.schema(resp.Provider)
	if err != nil {
		return nil, fmt.Errorf("provider schema: %w", err)
	}
	resources, err := r.schemas(resp.ResourceSchemas)
	if err != nil {
		return nil, fmt.Errorf("resource schemas: %w", err)
	}
	dataSources, err := r.schemas(resp.DataSourceSchemas)
	if err != nil {
		return nil, fmt.Errorf("data source schemas: %w", err)
	}
	return &Schemas{
		Provider:    providerSchema,
		Resources:   resources,
		DataSources: dataSources,
	}, nil
}

func (p *v6Provider) Configure(ctx context.Context, providerSchema *Schema, config json.RawMessage) error {
	payload, err := encodeDynamicValue(providerSchema.Block, config)
	if err != nil {
		return fmt.Errorf("encode provider config: %w", err)
	}
	resp, err := p.client.ConfigureProvider(ctx, &tfplugin6.ConfigureProvider_Request{
		TerraformVersion: ubxTerraformVersion,
		Config:           &tfplugin6.DynamicValue{Msgpack: payload},
	})
	if err != nil {
		return err
	}
	return diagnosticErrorV6(resp.Diagnostics)
}

func (p *v6Provider) ReadResource(ctx context.Context, resourceSchema *Schema, typeName string, currentState json.RawMessage) (json.RawMessage, error) {
	payload, err := encodeDynamicValue(resourceSchema.Block, currentState)
	if err != nil {
		return nil, fmt.Errorf("encode current state: %w", err)
	}
	resp, err := p.client.ReadResource(ctx, &tfplugin6.ReadResource_Request{
		TypeName:     typeName,
		CurrentState: &tfplugin6.DynamicValue{Msgpack: payload},
	})
	if err != nil {
		return nil, err
	}
	if err := diagnosticErrorV6(resp.Diagnostics); err != nil {
		return nil, err
	}
	return decodeDynamicValue(resourceSchema.Block, resp.NewState.GetMsgpack(), resp.NewState.GetJson())
}

func (p *v6Provider) ApplyResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, plannedState, config json.RawMessage, plannedPrivate []byte) (json.RawMessage, error) {
	priorPayload, plannedPayload, configPayload, err := encodeApply(ctx, resourceSchema, priorState, plannedState, config)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.ApplyResourceChange(ctx, &tfplugin6.ApplyResourceChange_Request{
		TypeName:       typeName,
		PriorState:     &tfplugin6.DynamicValue{Msgpack: priorPayload},
		PlannedState:   &tfplugin6.DynamicValue{Msgpack: plannedPayload},
		Config:         &tfplugin6.DynamicValue{Msgpack: configPayload},
		PlannedPrivate: plannedPrivate,
	})
	if err != nil {
		return nil, err
	}
	if err := withMark(diagnosticErrorV6(resp.Diagnostics), resp.Private); err != nil {
		return nil, err
	}
	return decodeAnswer(resourceSchema.Block, resp.NewState.GetMsgpack(), resp.NewState.GetJson())
}

func (p *v6Provider) PlanResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, proposedNewState json.RawMessage) (*Plan, error) {
	// Same encoder split as ApplyResourceChange: priorState plain,
	// proposedNewState/config unknown-aware (a destroy's own null is a
	// present, concrete null either way -- the unknown-aware encoder
	// already treats a present null as null, unchanged from the plain
	// encoder's own behavior for that case).
	priorPayload, err := encodeDynamicValue(resourceSchema.Block, priorState)
	if err != nil {
		return nil, fmt.Errorf("encode prior state: %w", err)
	}
	proposedPayload, err := encodeUnknownAwareDynamicValue(resourceSchema.Block, proposedNewState, priorState)
	if err != nil {
		return nil, fmt.Errorf("encode proposed new state: %w", err)
	}
	resp, err := p.client.PlanResourceChange(ctx, &tfplugin6.PlanResourceChange_Request{
		TypeName:         typeName,
		PriorState:       &tfplugin6.DynamicValue{Msgpack: priorPayload},
		ProposedNewState: &tfplugin6.DynamicValue{Msgpack: proposedPayload},
		Config:           &tfplugin6.DynamicValue{Msgpack: proposedPayload},
	})
	if err != nil {
		return nil, err
	}
	if err := diagnosticErrorV6(resp.Diagnostics); err != nil {
		return nil, err
	}
	var paths [][]step
	for _, path := range resp.RequiresReplace {
		paths = append(paths, pathV6(path))
	}
	return planOf(resourceSchema.Block, priorPayload, proposedPayload, resp.PlannedState.GetMsgpack(), resp.PlannedPrivate, paths)
}

func (p *v6Provider) ValidateResource(ctx context.Context, typeName string) error {
	resp, err := p.client.ValidateResourceConfig(ctx, &tfplugin6.ValidateResourceConfig_Request{
		TypeName: typeName,
		Config:   &tfplugin6.DynamicValue{Msgpack: noConfig},
	})
	if err != nil {
		return err
	}
	return diagnosticErrorV6(resp.Diagnostics)
}

func diagnosticErrorV6(diags []*tfplugin6.Diagnostic) error {
	return diagnosticError(diags,
		func(d *tfplugin6.Diagnostic) int32 { return int32(d.Severity) },
		int32(tfplugin6.Diagnostic_ERROR),
		func(d *tfplugin6.Diagnostic) string { return d.Summary + ": " + d.Detail },
	)
}

type v5Provider struct {
	client tfplugin5.ProviderClient
}

func (p *v5Provider) ProtocolVersion() int { return 5 }

func (p *v5Provider) Schema(ctx context.Context) (*Schemas, error) {
	resp, err := p.client.GetSchema(ctx, &tfplugin5.GetProviderSchema_Request{})
	if err != nil {
		return nil, err
	}
	if err := diagnosticErrorV5(resp.Diagnostics); err != nil {
		return nil, err
	}
	return &Schemas{
		Provider:    schemaFromV5(resp.Provider),
		Resources:   schemaMapFromV5(resp.ResourceSchemas),
		DataSources: schemaMapFromV5(resp.DataSourceSchemas),
	}, nil
}

func (p *v5Provider) Configure(ctx context.Context, providerSchema *Schema, config json.RawMessage) error {
	payload, err := encodeDynamicValue(providerSchema.Block, config)
	if err != nil {
		return fmt.Errorf("encode provider config: %w", err)
	}
	resp, err := p.client.Configure(ctx, &tfplugin5.Configure_Request{
		TerraformVersion: ubxTerraformVersion,
		Config:           &tfplugin5.DynamicValue{Msgpack: payload},
	})
	if err != nil {
		return err
	}
	return diagnosticErrorV5(resp.Diagnostics)
}

func (p *v5Provider) ReadResource(ctx context.Context, resourceSchema *Schema, typeName string, currentState json.RawMessage) (json.RawMessage, error) {
	payload, err := encodeDynamicValue(resourceSchema.Block, currentState)
	if err != nil {
		return nil, fmt.Errorf("encode current state: %w", err)
	}
	resp, err := p.client.ReadResource(ctx, &tfplugin5.ReadResource_Request{
		TypeName:     typeName,
		CurrentState: &tfplugin5.DynamicValue{Msgpack: payload},
	})
	if err != nil {
		return nil, err
	}
	if err := diagnosticErrorV5(resp.Diagnostics); err != nil {
		return nil, err
	}
	return decodeDynamicValue(resourceSchema.Block, resp.NewState.GetMsgpack(), resp.NewState.GetJson())
}

func (p *v5Provider) ApplyResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, plannedState, config json.RawMessage, plannedPrivate []byte) (json.RawMessage, error) {
	priorPayload, plannedPayload, configPayload, err := encodeApply(ctx, resourceSchema, priorState, plannedState, config)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.ApplyResourceChange(ctx, &tfplugin5.ApplyResourceChange_Request{
		TypeName:       typeName,
		PriorState:     &tfplugin5.DynamicValue{Msgpack: priorPayload},
		PlannedState:   &tfplugin5.DynamicValue{Msgpack: plannedPayload},
		Config:         &tfplugin5.DynamicValue{Msgpack: configPayload},
		PlannedPrivate: plannedPrivate,
	})
	if err != nil {
		return nil, err
	}
	if err := withMark(diagnosticErrorV5(resp.Diagnostics), resp.Private); err != nil {
		return nil, err
	}
	return decodeAnswer(resourceSchema.Block, resp.NewState.GetMsgpack(), resp.NewState.GetJson())
}

func (p *v5Provider) PlanResourceChange(ctx context.Context, resourceSchema *Schema, typeName string, priorState, proposedNewState json.RawMessage) (*Plan, error) {
	priorPayload, err := encodeDynamicValue(resourceSchema.Block, priorState)
	if err != nil {
		return nil, fmt.Errorf("encode prior state: %w", err)
	}
	proposedPayload, err := encodeUnknownAwareDynamicValue(resourceSchema.Block, proposedNewState, priorState)
	if err != nil {
		return nil, fmt.Errorf("encode proposed new state: %w", err)
	}
	resp, err := p.client.PlanResourceChange(ctx, &tfplugin5.PlanResourceChange_Request{
		TypeName:         typeName,
		PriorState:       &tfplugin5.DynamicValue{Msgpack: priorPayload},
		ProposedNewState: &tfplugin5.DynamicValue{Msgpack: proposedPayload},
		Config:           &tfplugin5.DynamicValue{Msgpack: proposedPayload},
	})
	if err != nil {
		return nil, err
	}
	if err := diagnosticErrorV5(resp.Diagnostics); err != nil {
		return nil, err
	}
	var paths [][]step
	for _, path := range resp.RequiresReplace {
		paths = append(paths, pathV5(path))
	}
	return planOf(resourceSchema.Block, priorPayload, proposedPayload, resp.PlannedState.GetMsgpack(), resp.PlannedPrivate, paths)
}

func (p *v5Provider) ValidateResource(ctx context.Context, typeName string) error {
	resp, err := p.client.ValidateResourceTypeConfig(ctx, &tfplugin5.ValidateResourceTypeConfig_Request{
		TypeName: typeName,
		Config:   &tfplugin5.DynamicValue{Msgpack: noConfig},
	})
	if err != nil {
		return err
	}
	return diagnosticErrorV5(resp.Diagnostics)
}

func diagnosticErrorV5(diags []*tfplugin5.Diagnostic) error {
	return diagnosticError(diags,
		func(d *tfplugin5.Diagnostic) int32 { return int32(d.Severity) },
		int32(tfplugin5.Diagnostic_ERROR),
		func(d *tfplugin5.Diagnostic) string { return d.Summary + ": " + d.Detail },
	)
}
