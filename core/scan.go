package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ubiquex/ubiquex/core/lookuphints"

	"github.com/ubiquex/ubiquex/internal/attrpath"
	"github.com/ubiquex/ubiquex/internal/attrplace"
	"github.com/ubiquex/ubiquex/internal/elements"
)

var (
	// ErrResourceUnreadable means ReadResource succeeded at the RPC level
	// but returned no state (nil or JSON null) — the provider couldn't find
	// the resource, as opposed to a transport/protocol error.
	ErrResourceUnreadable = errors.New("resource unreadable: provider returned no state")

	// ErrNothingThere is the ErrResourceUnreadable of a lookup that has all of what
	// the provider says identifies a resource of that type. So nothing is there, and
	// no other lookup helps.
	ErrNothingThere = fmt.Errorf("%w, and the lookup has everything that identifies the resource", ErrResourceUnreadable)

	// ErrUnknownLookupKey is what a provider that publishes what identifies a type
	// (ResourceIdentityPublisher) says of a lookup with a key that the type doesn't have.
	ErrUnknownLookupKey = errors.New("the lookup has a key that the type does not have")

	// ErrUnknownResourceType means the requested resource type isn't in the
	// provider's schema at all.
	ErrUnknownResourceType = errors.New("unknown resource type")

	// ErrStaleObservation means a proposal's recorded observed_hash for a
	// live-state resource no longer matches reality — something changed
	// between when the proposal was generated (scan) and now (accept).
	// Accepting it would record a "before"/"after" that's no longer true.
	ErrStaleObservation = errors.New("stale observation: reality changed since this proposal was generated")

	// ErrStateMissing is for what needs the state of a resource that the ledger
	// has none of.
	ErrStateMissing = errors.New("the ledger doesn't have the state of this resource")

	// ErrNormalizationNoiseOnly means a ScanDrifted result's diff, once
	// FilterNormalizationNoise strips null<->zero-value/materialization
	// noise, has nothing real left to propose (UBI-63 session 4) --
	// should not normally happen (RunScan's own verdict already applies
	// the identical filter before ever calling this ScanDrifted), but
	// guards GenerateProposal/GenerateRevertProposal against emitting a
	// nonsensical empty-delta modification if a caller ever hands in a
	// ScanResult computed some other way.
	ErrNormalizationNoiseOnly = errors.New("generate proposal: drift is fully explained by normalization noise, nothing real to propose")

	// ErrRevertLookup means a revert was asked for with a lookup the ledger
	// does not have for the resource. Reverting writes the recorded state
	// to whatever the lookup finds, so that has to be the recorded resource
	// (Ledger.VerifyPlan).
	ErrRevertLookup = errors.New("a revert finds the resource with the lookup the ledger recorded for it, and this scan used another. " +
		"Scan without --lookup to revert. If the resource is now found by the new lookup, scan with --propose adopt and accept that first, which records it")
)

// StateReader is core's own, minimal view of "something that can fetch a
// provider's schema, configure it, and read one resource's live state" —
// exactly what RunScan/VerifyFreshness need, and nothing about how a
// provider binary is launched or which wire protocol it speaks.
//
// core deliberately does not import package provider (UBI-7 follow-up:
// this used to be provider.Provider directly, which meant core depended on
// infrastructure-client internals it never actually needed to know the
// concrete shape of — it only ever passes provider/resource schema handles
// straight through to Configure/ReadResource without inspecting them, which
// is exactly what `any` captures here). provider.Client can satisfy this
// interface via a small adapter at the call site (see cli's
// providerStateReader) without provider needing to import core either.
type StateReader interface {
	// Schema returns an opaque handle for the provider's own config schema,
	// and one opaque handle per resource type it supports, keyed by type
	// name. Callers pass these straight into Configure/ReadResource; core
	// never looks inside them.
	Schema(ctx context.Context) (providerSchema any, resourceSchemas map[string]any, err error)

	// Configure performs the provider's one-time initialization.
	Configure(ctx context.Context, providerSchema any, config json.RawMessage) error

	// ReadResource fetches the live state of one resource instance.
	ReadResource(ctx context.Context, resourceSchema any, typeName string, currentState json.RawMessage) (json.RawMessage, error)
}

// NotOfferedExplainer is an optional StateReader capability: it asks the provider
// why it doesn't offer a type. The answer is a sentence, or "" if the provider
// says nothing more than that.
type NotOfferedExplainer interface {
	WhyNotOffered(ctx context.Context, typeName string) string
}

// ResourceIdentityPublisher is an OPTIONAL StateReader capability: a
// provider that can say which attributes identify one instance of a
// resource type, rather than leaving a caller to guess.
//
// Optional because only some providers can answer. A dynamic provider's
// schema snapshot publishes the map directly (ubx-schema-<provider>'s own
// identity.json); a Terraform-registry provider has no equivalent, and a
// snapshot published before the file existed legitimately says nothing.
// A StateReader that cannot answer simply does not implement this, and
// every caller must have a real absent case.
//
// UBI-270: the map this exposes was already being read, already correct,
// and already in memory in the same process that refuses a scan for
// having the wrong lookup. It was reachable from exactly one place, the
// apply path, where it derives the lookup key to RECORD after a create
// succeeds. So ubx would work out an `aws_sqs_queue` is identified by
// "queue_url", write that down, and still answer "check the provider
// schema for its required lookup fields" to someone who had to supply it
// by hand. The gap was never the data. It was that the one moment a
// human needs the answer is the one moment nothing consulted it.
type ResourceIdentityPublisher interface {
	// IdentityAttributes returns the attribute names that identify one
	// instance of resourceType, and whether this provider can say at all.
	// One can be a path, such as metadata.name.
	// A false ok means "cannot say", never "this type has no identity".
	IdentityAttributes(resourceType string) ([]string, bool)
}

// OptionalIdentity is an optional StateReader capability beside
// ResourceIdentityPublisher: whether a resource can be without the attribute at path, so
// that one is found without it too. A right at Google has a condition or it has none.
type OptionalIdentity interface {
	CanLack(resourceSchema any, path string) bool
}

// identity is what finds a resource of a type: needs is what each of them has, and
// can what only some have.
type identity struct{ needs, can []string }

func (id identity) String() string {
	if len(id.can) == 0 {
		return quotedList(id.needs)
	}
	them := "it has them"
	if len(id.can) == 1 {
		them = "it has one"
	}
	return quotedList(id.needs) + ", and by " + quotedList(id.can) + " if " + them
}

// ScanOutcome classifies what a scan found for one resource address.
type ScanOutcome int

const (
	// ScanUnchanged means the resource's live state matches the ledger's
	// last-recorded observed_hash, or differs only in what nobody but the
	// provider can set. Nothing to propose.
	ScanUnchanged ScanOutcome = iota
	// ScanNew means the ledger has never recorded this address.
	ScanNew
	// ScanDrifted means the ledger has recorded this address before, but
	// the live observed_hash no longer matches.
	ScanDrifted
)

// ScanResult is what one Scan/RunScan call found.
type ScanResult struct {
	Address      Address
	Outcome      ScanOutcome
	Observed     json.RawMessage
	ObservedHash string
	PreviousHash string          // "" if Outcome == ScanNew
	Lookup       json.RawMessage // the lookup key used to read Address — persisted into the generated proposal, see GenerateProposal

	// PreviousState is the ledger's own reconstructed truth (the same
	// FoldState result PreviousHash was computed from) -- nil if Outcome
	// == ScanNew. Additive (2026-07-31, UBI-61): lets a caller render an
	// actual attribute-level diff for a ScanDrifted result (core.
	// DiffAttributes(res.PreviousState, res.Observed), already exported)
	// instead of only ever reporting THAT something drifted. Costs
	// nothing extra to populate -- RunScan already calls FoldState for
	// PreviousHash's own sake; this just keeps the result around too
	// instead of discarding it after hashing.
	PreviousState json.RawMessage

	// ResourceSchema is the same opaque per-type schema handle
	// readAndFingerprint already fetched and passed to ReadResource --
	// carried onto the result (UBI-63 session 4) so a caller rendering or
	// recording a diff from PreviousState/Observed (cli's live `status
	// --drift`, GenerateProposal/GenerateRevertProposal) can pass it to
	// FilterNormalizationNoise and get the SAME Computed-aware filtering
	// RunScan's own verdict already applies, instead of recomputing a raw,
	// unfiltered DiffAttributes that re-surfaces noise RunScan already
	// determined wasn't real drift. core never inspects it beyond that one
	// type assertion (attrplace.Placer) -- still opaque, still no import
	// of package provider.
	ResourceSchema any

	// NotKnown is Observation.NotKnown: what Outcome says nothing about.
	NotKnown []string

	// Through is ScanRequest.Through.
	Through *ProviderRef

	// StateMissing is why the ledger has no state to compare Observed with, "" if
	// it has one (Ledger.StateMissing). Then Outcome is ScanDrifted, and nobody
	// has to have changed anything.
	StateMissing string

	// ServerSet are the attributes that have another value than the ledger has,
	// and that only the provider can set, such as an etag or a status. They say
	// nothing about anybody, so they are in no diff, and Outcome is ScanUnchanged if
	// nothing else differs.
	ServerSet []string

	// Another are the attributes that say that this is another thing than the one in
	// the ledger, made under the same name: its own ID, or when it was made. Then
	// Outcome is ScanDrifted, and the diff leaves nothing out.
	Another []string
}

// Diff is what differs between recorded, which is PreviousState, and Observed,
// without ServerSet.
// Where the state is missing that is everything, null too, because the proposal
// that is made from it has to record all of it.
func (r *ScanResult) Diff(recorded json.RawMessage) (before, after map[string]json.RawMessage, err error) {
	if before, after, err = DiffAttributes(recorded, r.Observed); err != nil || r.StateMissing != "" {
		return before, after, err
	}
	d := DriftBetween(r.Address.Type, before, after, r.ResourceSchema)
	return d.Before, d.After, nil
}

// ScanRequest describes one resource to scan.
type ScanRequest struct {
	Address        Address
	ProviderConfig json.RawMessage // passed to Provider.Configure
	CurrentState   json.RawMessage // passed to Provider.ReadResource — the lookup key(s) (e.g. {"id":"...","bucket":"..."})

	// ProviderSource is the provider's Terraform-source identity (e.g.
	// "hashicorp/google"), used only to look up a teaching-error hint for
	// ErrResourceUnreadable (UBI-21, ubiquex-knowledge/records/retired/architecture.md — GCP support:
	// core/lookuphints is keyed by (source, type), not type alone).
	// The CLI takes it from the stack's settings. An empty ProviderSource never fails a scan -- it just
	// means ErrResourceUnreadable falls back to its honest generic
	// message instead of a type-specific hint, the same graceful
	// degradation an unrecognized type already gets.
	ProviderSource string

	// Through is the provider that does the reading, if the stack has a name
	// for it. A drift proposal made from the result records it.
	Through *ProviderRef
}

// RunScan performs the full scan sequence against an already-launched,
// handshaken provider: fetch its schema, configure it, read the target
// resource, and classify the result against the ledger's last-recorded
// observed state for that address. Each step is wrapped with which step
// failed ("provider errors mid-scan" should be diagnosable, not just a bare
// error).
//
// An operation has read the ledger before the resource, and an apply can have
// finished in between. So what isn't unchanged is compared again if the ledger has
// something new about the resource (UBI-418).
func RunScan(ctx context.Context, prov StateReader, l *Ledger, req ScanRequest) (*ScanResult, error) {
	res, err := runScan(ctx, prov, l, req)
	if err != nil || res.Outcome == ScanUnchanged {
		return res, err
	}
	if since, err := l.recordedSince(req.Address); err != nil {
		return nil, fmt.Errorf("scan %s: %w", req.Address, err)
	} else if !since {
		return res, nil
	}
	return runScan(ctx, prov, l, req)
}

func runScan(ctx context.Context, prov StateReader, l *Ledger, req ScanRequest) (*ScanResult, error) {
	read, err := ReadAndFingerprint(ctx, prov, l, req.Address, req.ProviderSource, req.ProviderConfig, req.CurrentState)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", req.Address, err)
	}
	observed, hash, resourceSchema := read.State, read.Hash, read.ResourceSchema

	// Drift is classified against the ledger's own reconstructed truth
	// (FoldState), not merely the last thing a scan happened to observe
	// (Ledger.LastObservedHash) -- see ubiquex-knowledge/records/retired/architecture.md's "Revert path"
	// section ("A necessary correction") for why these two, which coincide
	// for every proposal kind that predates drift_revert, can genuinely
	// diverge once an accepted-but-not-yet-applied drift_revert exists.
	chain, err := l.Chain()
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", req.Address, err)
	}
	fold, err := l.foldStateOverChain(chain, req.Address)
	if err != nil {
		return nil, fmt.Errorf("scan %s: %w", req.Address, err)
	}
	foldedState, found := fold.State, fold.Found
	var prevHash string
	if found {
		prevHash, err = ObservedHash(foldedState)
		if err != nil {
			return nil, fmt.Errorf("scan %s: %w", req.Address, err)
		}
	}

	res := &ScanResult{
		Address:        req.Address,
		Observed:       observed,
		ObservedHash:   hash,
		PreviousHash:   prevHash,
		PreviousState:  foldedState,
		Lookup:         req.CurrentState,
		ResourceSchema: resourceSchema,
		NotKnown:       read.NotKnown,
		Through:        req.Through,
		StateMissing:   fold.StateMissing,
	}
	switch {
	case !found:
		res.Outcome = ScanNew
	case fold.StateMissing != "":
		res.Outcome = ScanDrifted
	case prevHash != hash:
		res.Outcome = ScanDrifted
		// UBI-63 session 3/4: a candidate drift may be fully explained by
		// null<->zero-value/materialization noise rather than a real
		// change -- see FilterNormalizationNoise's own doc comment -- or by
		// what only the provider sets (UBI-426). Only
		// consulted on this rare path (the fast hash-equality check
		// above already handled the common "genuinely unchanged" case),
		// and only ever downgrades a verdict, never upgrades one.
		if before, after, derr := DiffAttributes(foldedState, observed); derr == nil {
			d := DriftBetween(req.Address.Type, before, after, resourceSchema)
			res.ServerSet, res.Another = d.ServerSet, d.Another
			if d.None() {
				res.Outcome = ScanUnchanged
			}
		}
	default:
		res.Outcome = ScanUnchanged
	}
	return res, nil
}

// FilterNormalizationNoise strips every before/after entry (before/after,
// dot-notation keyed -- DiffAttributes' own output shape) that's fully
// accounted for by one of the schema-driven equivalences named in the
// founder's own UBI-63 diagnosis ("bug 4"): real SDKv2-vintage providers
// don't round-trip a "no value" attribute byte-for-byte, freely
// alternating between JSON null and the type's own zero value
// (false/""/0/[]/{}) across separate reads of the exact same semantic
// state; and a Computed attribute's null baseline (recorded before the
// provider had actually resolved it) legitimately resolves to ANY
// concrete value on a later read without that being a real divergence
// from what ubx told the world to be. A third equivalence (UBI-88, found
// live in core/resolver's modify diff -- a full ledger-state "before"
// against a partial drafted-config "after"): an explicit JSON null on one
// side and the key missing outright on the other are the same "no value"
// state under two different representations. None of these equivalences
// apply once both sides hold a non-null, genuinely-present value that
// differs -- a real change to an already-resolved value always survives
// the filter.
//
// Exported and reused everywhere a diff is shown or recorded (UBI-63
// session 4: found live -- a resource with exactly one genuinely-real
// change alongside several individually-explainable ones had its ENTIRE
// unfiltered diff rendered/embedded, because the original design only
// ever downgraded RunScan's own overall verdict, never filtered what a
// caller went on to display or persist): RunScan's own verdict above,
// GenerateProposal/GenerateRevertProposal's embedded Delta.Modifies (so
// `scan --propose`/`--revert` never records noise as if it were adopted
// or reverted drift), what `ubx scan` and the scan tool show, and
// (UBI-88) core/resolver's own OpModify diff, so an ordinary `ubx plan`/
// `ubx ship` modify receipt never shows a "null -> (absent)" line either.
//
// resourceSchema is the same opaque handle ScanResult.ResourceSchema
// carries; a StateReader whose handle doesn't implement
// attrplace.Placer simply never satisfies the Computed-wildcard half,
// leaving the zero-value equivalence as the only normalization applied.
func FilterNormalizationNoise(before, after map[string]json.RawMessage, resourceSchema any) (filteredBefore, filteredAfter map[string]json.RawMessage) {
	schema, _ := resourceSchema.(attrplace.Placer)
	keys := make(map[string]struct{}, len(before)+len(after))
	for k := range before {
		keys[k] = struct{}{}
	}
	for k := range after {
		keys[k] = struct{}{}
	}
	filteredBefore = make(map[string]json.RawMessage, len(before))
	filteredAfter = make(map[string]json.RawMessage, len(after))
	for key := range keys {
		if isNormalizationExplained(key, before, after, schema) {
			continue
		}
		if v, ok := before[key]; ok {
			filteredBefore[key] = v
		}
		if v, ok := after[key]; ok {
			filteredAfter[key] = v
		}
	}
	return filteredBefore, filteredAfter
}

// isNormalizationExplained reports whether the difference at key says nothing:
//
//   - one side has no value, and the other has a zero value. A key that is missing
//     is the same as an explicit null (UBI-88).
//   - one side has no value, and the other has what only the provider can set. That
//     is asked of the attribute that key leads to, and of all that is in the value,
//     so it holds inside an object too. An attribute that is computed and optional
//     is another matter: somebody could have set it, and it is drift (UBI-268).
//
// A list is one value, so what differs in it is looked at element by element.
func isNormalizationExplained(key string, before, after map[string]json.RawMessage, schema attrplace.Placer) bool {
	return differsOnlyIn(schema, key, decodeSide(before, key), decodeSide(after, key), func(path string, a, b any) bool {
		if a != nil && b != nil {
			return false
		}
		present := a
		if a == nil {
			present = b
		}
		return elements.IsZero(present) || schema != nil && ownedOnly(schema, path, present)
	})
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// ReadAndFingerprint reads addr's live state: it fetches the provider's
// schema, configures it, reads, and fingerprints the answer. RunScan,
// VerifyFreshness and core/executor (UBI-26) all read a resource this way. If
// l holds addr as live, the provider is sent what l recorded (readstate.go).
// lookup's values win where both have one.
//
// l is nil for a read that compares nothing with the ledger: of a data source,
// or to see whether a resource is there at all, which what was sent must not
// answer.
//
// providerSource is used only for ErrResourceUnreadable's teaching-error
// hint (see lookupHintText); it never affects the read itself and may be
// empty.
//
// An attribute that l holds as a fingerprint comes back as one, also where
// the schema does not call it sensitive (UBI-351).
func ReadAndFingerprint(ctx context.Context, prov StateReader, l *Ledger, addr Address, providerSource string, providerConfig, lookup json.RawMessage) (*Observation, error) {
	o := &Observation{}
	observed, err := readWith(ctx, prov, l, addr, providerSource, providerConfig, lookup, func(resourceSchema any) (json.RawMessage, error) {
		o.ResourceSchema = resourceSchema
		return l.stateToSend(prov, resourceSchema, addr, lookup)
	})
	if err != nil {
		return nil, err
	}
	o.State = observed
	if l != nil {
		chain, err := l.Chain()
		if err != nil {
			return nil, err
		}
		recorded, err := l.foldStateOverChain(chain, addr)
		if err != nil {
			return nil, err
		}
		if recorded.Found {
			if err := o.compareWith(recorded); err != nil {
				return nil, err
			}
		}
	}
	if o.Hash, err = ObservedHash(o.State); err != nil {
		return nil, err
	}
	return o, nil
}

// readWith is the read itself, with what toSend says as the current state. That is
// made of lookup.
func readWith(ctx context.Context, prov StateReader, l *Ledger, addr Address, providerSource string, providerConfig, lookup json.RawMessage, toSend func(resourceSchema any) (json.RawMessage, error)) (observed json.RawMessage, err error) {
	providerSchema, resourceSchemas, err := prov.Schema(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch schema: %w", err)
	}
	resourceSchema, ok := resourceSchemas[addr.Type]
	if !ok {
		if a, ok := prov.(NotOfferedExplainer); ok {
			if why := a.WhyNotOffered(ctx, addr.Type); why != "" {
				return nil, fmt.Errorf("%w: %q. %s", ErrUnknownResourceType, addr.Type, why)
			}
		}
		return nil, fmt.Errorf("%w: %q", ErrUnknownResourceType, addr.Type)
	}
	if sp, ok := prov.(SensitivePlacer); ok && l != nil {
		if places, ok := sp.SensitivePlaces(resourceSchema, addr.Type); ok {
			if err := l.LearnSensitive(map[string][]string{addr.Type: places}); err != nil {
				return nil, err
			}
		}
	}
	if err := prov.Configure(ctx, providerSchema, providerConfig); err != nil {
		return nil, fmt.Errorf("configure provider: %w", err)
	}
	sent, err := toSend(resourceSchema)
	if err != nil {
		return nil, err
	}
	observed, err = prov.ReadResource(ctx, resourceSchema, addr.Type, sent)
	if err != nil {
		err = fmt.Errorf("read resource: %w", err)
		if text := wrongLookupText(prov, l, resourceSchema, addr, lookup, err); text != "" {
			err = fmt.Errorf("%w. %s", err, text)
		}
		return nil, err
	}
	if len(observed) == 0 || string(observed) == "null" {
		id := identityOf(prov, resourceSchema, addr.Type)
		if id.foundBy(lookup) {
			return nil, &nothingThere{addr.Type, id, lookup}
		}
		return nil, fmt.Errorf("%w: %s", ErrResourceUnreadable, lookupHintText(id, providerSource, addr.Type))
	}
	return l.fingerprintAsRecorded(addr, observed)
}

// nothingThere is ErrNothingThere for a lookup that has all that id needs.
type nothingThere struct {
	resourceType string
	id           identity
	lookup       json.RawMessage
}

func (e *nothingThere) Error() string {
	return fmt.Sprintf("%v: %s is identified by %s", ErrNothingThere, e.resourceType, e.id)
}

func (e *nothingThere) Unwrap() error { return ErrNothingThere }

// OnlyWith is what err, an ErrNothingThere, says about a resource that has what only
// some of its type have, such as the condition of a right. The lookup had none of that,
// or not all, and finds such a resource only with it. It is "" if there is nothing.
func OnlyWith(err error) string {
	var e *nothingThere
	if !errors.As(err, &e) {
		return ""
	}
	var without []string
	for _, path := range e.id.can {
		if !(identity{needs: []string{path}}).foundBy(e.lookup) {
			without = append(without, path)
		}
	}
	if len(without) == 0 {
		return ""
	}
	return "One that has " + quotedList(without) + " is only found if the lookup has that too"
}

// wrongLookupText is which keys a lookup of addr needs, and a lookup that has them, if
// prov says what identifies the type and lookup can be why the read ended with err: it
// has a key that the type doesn't have, or lacks one of them. It is "" for a resource
// that l has, because nobody wrote that lookup.
func wrongLookupText(prov StateReader, l *Ledger, resourceSchema any, addr Address, lookup json.RawMessage, err error) string {
	id := identityOf(prov, resourceSchema, addr.Type)
	if len(id.needs) == 0 || !errors.Is(err, ErrUnknownLookupKey) && id.foundBy(lookup) {
		return ""
	}
	if l != nil {
		if _, found, lerr := l.FoldState(addr); lerr != nil || found {
			return ""
		}
	}
	return identityText(addr.Type, id)
}

// identityOf is what prov says identifies a resource of the type, nothing if it says
// nothing of it. Only one of ubx's own does.
func identityOf(prov StateReader, resourceSchema any, resourceType string) (id identity) {
	pub, ok := prov.(ResourceIdentityPublisher)
	if !ok {
		return id
	}
	attrs, _ := pub.IdentityAttributes(resourceType)
	some, _ := prov.(OptionalIdentity)
	for _, path := range attrs {
		if some != nil && some.CanLack(resourceSchema, path) {
			id.can = append(id.can, path)
		} else {
			id.needs = append(id.needs, path)
		}
	}
	if len(id.needs) == 0 {
		return identity{needs: id.can} // something has to find it
	}
	return id
}

// identityText says what identifies a resource of the type, and how to look it up.
func identityText(resourceType string, id identity) string {
	return fmt.Sprintf("%s is identified by %s -- pass --lookup '{%s}' (%s)", resourceType, id, exampleLookupJSON(id.needs), scanDocs)
}

// scanDocs is docs.ubiquex.io, not the retired ubiquex-docs repo this used to name --
// see cli/init.go's own docsConfigRef for the same correction.
const scanDocs = "see https://docs.ubiquex.io/cli-reference/scan"

// foundBy reports whether lookup has all that id needs.
func (id identity) foundBy(lookup json.RawMessage) bool {
	var has any
	if len(id.needs) == 0 || json.Unmarshal(lookup, &has) != nil {
		return false
	}
	for _, path := range id.needs {
		keys, err := attrpath.Split(path)
		if err != nil {
			return false
		}
		if v, there := valueAtKeys(has, keys); !there || v == nil || v == "" {
			return false
		}
	}
	return true
}

// lookupHintText builds ErrResourceUnreadable's teaching-error suffix
// (UBI-20 workstream 3, ubiquex-knowledge/records/retired/architecture.md — Teaching errors): a
// (providerSource, resourceType)-specific hint for the handful of types
// core/lookuphints (generated from conformance.Registry's
// empirically-verified LookupHint field, keyed by provider source since
// UBI-21) actually knows about, or an honest fallback otherwise -- never
// a fabricated guess dressed up as a known fact. providerSource can be
// empty; lookuphints.For handles that by simply not matching, so it
// falls through to the same honest fallback an unrecognized type gets.
//
// The hint's direction was itself verified live against real AWS during
// UBI-20 (conformance/lookuphints_live_test.go), not assumed from the
// Notes prose alone: for aws_s3_bucket/aws_iam_role/aws_iam_user,
// {"id": "<name>"} alone successfully reads the resource, but
// {"bucket": "<name>"}/{"name": "<name>"} alone (the type's own natural,
// Terraform-attribute-shaped key -- an easy thing to reach for instead of
// "id") reads back null. So the actionable hint is "make sure id is
// included," not "you're missing bucket/name" -- lookuphints.For's stored
// value is the misleading natural-key attribute a user might have reached
// for alone, not the field that's actually missing.
// UBI-270 amendment: the provider's own published identity map is
// consulted FIRST, when it has one, and it answers a strictly better
// question than lookuphints does. lookuphints is a hand-curated table of
// three types, all keyed under "hashicorp/aws", and it names the
// misleading attribute a user might have reached for rather than the one
// that was missing. An identity map is generated per snapshot, covers
// every type that provider has, and names the attributes directly.
//
// lookuphints is kept, not replaced, and still runs for a stack with no
// snapshot to publish anything -- which is every Terraform-registry
// provider, where its three verified entries are the only thing anyone
// knows. Two overlapping tables would be a real problem if they could
// disagree about the same resource; they cannot, because they apply to
// disjoint kinds of provider.
func lookupHintText(id identity, providerSource, resourceType string) string {
	if len(id.needs) > 0 {
		return identityText(resourceType, id)
	}

	if naturalKey, ok := lookuphints.For(providerSource, resourceType); ok {
		return fmt.Sprintf("%s's lookup must include \"id\" -- %s alone is not enough (%s)",
			resourceType, strings.Join(naturalKey, "/"), scanDocs)
	}
	return fmt.Sprintf("check %s's provider schema for its required lookup fields (%s)", resourceType, scanDocs)
}

// quotedList renders attribute names for prose: `"queue_url"`, or
// `"bucket" and "region"`, or `"a", "b" and "c"`.
func quotedList(attrs []string) string {
	q := make([]string, len(attrs))
	for i, a := range attrs {
		q[i] = strconv.Quote(a)
	}
	if len(q) == 1 {
		return q[0]
	}
	return strings.Join(q[:len(q)-1], ", ") + " and " + q[len(q)-1]
}

// exampleLookupJSON renders the body of a runnable --lookup argument, with
// the values left as obvious placeholders. A copyable shape is the point:
// knowing the attribute is called "queue_url" and knowing what to type are
// not the same thing, and the second is what the reader is stuck on. A path
// such as metadata.name is an object, as DeriveLookupFromResult records it.
func exampleLookupJSON(attrs []string) string {
	var tops []string
	in := map[string][]string{} // what is wanted inside each of them
	for _, a := range attrs {
		top, rest, nested := strings.Cut(a, ".")
		if !slices.Contains(tops, top) {
			tops = append(tops, top)
		}
		if nested {
			in[top] = append(in[top], rest)
		}
	}
	parts := make([]string, len(tops))
	for i, top := range tops {
		parts[i] = fmt.Sprintf("%s:\"<%s>\"", strconv.Quote(top), top)
		if len(in[top]) > 0 {
			parts[i] = fmt.Sprintf("%s:{%s}", strconv.Quote(top), exampleLookupJSON(in[top]))
		}
	}
	return strings.Join(parts, ",")
}

// GenerateProposal builds the adoption/drift_adopt proposal for a scan
// result that found something to record. Callers must check
// res.Outcome != ScanUnchanged first — there is nothing to propose
// otherwise, and GenerateProposal returns an error rather than guessing.
func GenerateProposal(l *Ledger, stack string, res *ScanResult) (*Proposal, error) {
	if res.Outcome == ScanUnchanged {
		return nil, errors.New("generate proposal: scan result is unchanged, nothing to propose")
	}

	head, err := l.Head()
	if err != nil {
		return nil, fmt.Errorf("generate proposal: %w", err)
	}

	p := &Proposal{
		SchemaVersion: SchemaVersion,
		Stack:         stack,
		Resolution: Resolution{
			ResolvedAt: time.Now().UTC().Format(time.RFC3339),
			Inputs: []ResolutionInput{
				{
					Kind:         "live_state",
					Resource:     res.Address.String(),
					ObservedHash: res.ObservedHash,
					Lookup:       res.Lookup,
					Provider:     res.Through,
				},
			},
		},
		CostDelta:   CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius: BlastRadius{},
		Status:      StatusDraft,
	}
	if err := l.SetParent(p, head); err != nil {
		return nil, fmt.Errorf("generate proposal: %w", err)
	}

	switch res.Outcome {
	case ScanNew:
		p.Kind = KindAdoption
		p.Intent = Intent{Summary: fmt.Sprintf("adopt existing %s into the ledger (discovered by scan)", res.Address)}
		node, err := json.Marshal(map[string]interface{}{
			"stack": res.Address.Stack,
			"type":  res.Address.Type,
			"name":  res.Address.Name,
			"state": json.RawMessage(res.Observed),
		})
		if err != nil {
			return nil, fmt.Errorf("generate proposal: %w", err)
		}
		p.Delta = Delta{Creates: []json.RawMessage{node}}

	case ScanDrifted:
		p.Kind = KindDriftAdopt
		p.Intent = Intent{Summary: fmt.Sprintf("record drift on %s observed outside the ledger", res.Address)}
		if res.StateMissing != "" {
			p.Intent.Summary = fmt.Sprintf("record the state of %s, which was missing since it was created", res.Address)
		}
		if len(res.Another) > 0 {
			p.Intent.Summary = fmt.Sprintf("record another %s, which was made under the same name after the one in the ledger was gone (by its %s)", res.Address, strings.Join(res.Another, " and "))
		}
		prevState, found, err := l.FoldState(res.Address)
		if err != nil {
			return nil, fmt.Errorf("generate proposal: %w", err)
		}
		if !found {
			return nil, fmt.Errorf("generate proposal: %w: %s has a prior observed_hash but no reconstructable state",
				ErrCorruptLedgerEntry, res.Address)
		}
		before, after, err := res.Diff(prevState)
		if err != nil {
			return nil, fmt.Errorf("generate proposal: %w", err)
		}
		if len(before) == 0 && len(after) == 0 && res.StateMissing == "" {
			return nil, ErrNormalizationNoiseOnly
		}
		// Whoever accepts it reads what these were set from. The ledger has
		// no secret for them after that.
		secrets, err := l.SecretReferences(res.Address)
		if err != nil {
			return nil, fmt.Errorf("generate proposal: %w", err)
		}
		p.Delta = Delta{Modifies: []Modification{{Target: res.Address, Before: before, After: after, BeforeSecrets: SecretsUnder(secrets, before, after)}}}
	}

	return p, nil
}

// JoinAdoptions is one proposal that adopts all that found does. Each of those was
// made by GenerateProposal on the same head. Where a resource came from is said of
// the resource, because the sources of an intent are those of everything in it.
func JoinAdoptions(found []*Proposal) (*Proposal, error) {
	if len(found) == 1 {
		return found[0], nil
	}
	p := *found[0]
	p.Intent = Intent{Summary: fmt.Sprintf("adopt %d existing resources into the ledger (discovered by scan)", len(found))}
	p.Delta.Creates, p.Resolution.Inputs = nil, nil
	for _, q := range found {
		if q.Kind != KindAdoption || q.Parent != p.Parent {
			return nil, errors.New("join adoptions: not all of these are adoptions made on the same head")
		}
		for _, raw := range q.Delta.Creates {
			if len(q.Intent.Sources) > 0 {
				var node map[string]json.RawMessage
				if err := json.Unmarshal(raw, &node); err != nil {
					return nil, fmt.Errorf("join adoptions: %w", err)
				}
				var err error
				if node["sources"], err = json.Marshal(q.Intent.Sources); err != nil {
					return nil, fmt.Errorf("join adoptions: %w", err)
				}
				if raw, err = json.Marshal(node); err != nil {
					return nil, fmt.Errorf("join adoptions: %w", err)
				}
			}
			p.Delta.Creates = append(p.Delta.Creates, raw)
		}
		p.Resolution.Inputs = append(p.Resolution.Inputs, q.Resolution.Inputs...)
	}
	return &p, nil
}

// GenerateRevertProposal builds the drift_revert proposal for a scan result
// that found drift -- the corrective counterpart to GenerateProposal's
// drift_adopt from the same observation (ubiquex-knowledge/records/retired/architecture.md's "Revert
// path"). Only meaningful for ScanDrifted (a never-seen-before resource has
// nothing to revert to); callers must check res.Outcome first, same
// discipline as GenerateProposal.
//
// Unlike drift_adopt's before=ledger/after=observed, a drift_revert's delta
// is before=observed(drifted)/after=ledger(restored-to) -- the same
// diffAttributes function GenerateProposal uses, arguments swapped. Its
// blast_radius is real (ubiquex-knowledge/docs/engine/schema.md's drift_revert amendment): accepting
// it is a decision to actually change cloud, not a record of something that
// already happened.
//
// A sensitive attribute goes back through the declared secret that the ledger
// recorded for it, and the revert is refused without one (ErrNoSecretToUndo).
// What only the provider can set is left as it is.
func GenerateRevertProposal(l *Ledger, stack string, res *ScanResult) (*Proposal, error) {
	if res.Outcome != ScanDrifted {
		return nil, errors.New("generate revert proposal: scan result is not drifted, nothing to revert")
	}
	if res.StateMissing != "" {
		return nil, fmt.Errorf("generate revert proposal: %w", NoStateError(res.Address, res.StateMissing))
	}

	head, err := l.Head()
	if err != nil {
		return nil, fmt.Errorf("generate revert proposal: %w", err)
	}

	prevState, found, err := l.FoldState(res.Address)
	if err != nil {
		return nil, fmt.Errorf("generate revert proposal: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("generate revert proposal: %w: %s has a prior observed_hash but no reconstructable state",
			ErrCorruptLedgerEntry, res.Address)
	}

	recorded, _, err := l.LastLookup(res.Address)
	if err != nil {
		return nil, fmt.Errorf("generate revert proposal: %w", err)
	}
	if !SameLookup(res.Lookup, recorded) {
		return nil, fmt.Errorf("generate revert proposal: %w: %s", ErrRevertLookup, res.Address)
	}

	before, after, err := DiffAttributes(res.Observed, prevState)
	if err != nil {
		return nil, fmt.Errorf("generate revert proposal: %w", err)
	}
	before, after = FilterNormalizationNoise(before, after, res.ResourceSchema)
	if len(before) == 0 && len(after) == 0 {
		return nil, ErrNormalizationNoiseOnly
	}
	left := providerSets(before, after, res.ResourceSchema)
	if len(before) == 0 && len(after) == 0 {
		return nil, fmt.Errorf("generate revert proposal: %s: %s: %w", res.Address, strings.Join(left, ", "), ErrOnlyProviderSets)
	}
	secrets, err := l.SecretReferences(res.Address)
	if err != nil {
		return nil, fmt.Errorf("generate revert proposal: %w", err)
	}
	after, noSecret, err := withSecretsBack(after, secrets)
	if err != nil {
		return nil, fmt.Errorf("generate revert proposal: %w", err)
	}
	if len(noSecret) > 0 {
		return nil, fmt.Errorf("generate revert proposal: %w", noSecretError(res.Address, noSecret))
	}
	modifies := []Modification{{Target: res.Address, Before: before, After: after, UnchangedSecrets: UnchangedSecrets(secrets, before, after)}}

	p := &Proposal{
		SchemaVersion: SchemaVersion,
		Stack:         stack,
		Kind:          KindDriftRevert,
		Intent:        Intent{Summary: fmt.Sprintf("revert %s back to the ledger's recorded state", res.Address)},
		Delta:         Delta{Modifies: modifies},
		Resolution: Resolution{
			ResolvedAt: time.Now().UTC().Format(time.RFC3339),
			Inputs: []ResolutionInput{
				{
					Kind:         "live_state",
					Resource:     res.Address.String(),
					ObservedHash: res.ObservedHash,
					Lookup:       res.Lookup,
					Provider:     res.Through,
				},
			},
		},
		CostDelta:   CostDelta{MonthlyUSD: json.RawMessage(`0`)},
		BlastRadius: BlastRadius{Modifies: int64(len(modifies))},
		Status:      StatusDraft,
	}
	if err := l.SetParent(p, head); err != nil {
		return nil, fmt.Errorf("generate revert proposal: %w", err)
	}
	for _, path := range left {
		p.Resolution.Inputs = append(p.Resolution.Inputs, ResolutionInput{Kind: inputKindReconcileLeft, Resource: res.Address.String(), From: path})
	}
	return p, nil
}

// VerifyFreshness re-reads addr's live state and confirms it still matches
// p's recorded observed_hash for that address, blocking acceptance of a
// proposal whose claimed observation is now stale (reality changed
// between propose and accept). The lookup key is read
// back from p's own resolution.inputs entry (see ResolutionInput.Lookup) —
// callers don't need to already know, or re-supply, what was used to
// generate the proposal in the first place. providerSource is passed
// straight through to the teaching-error hint path (see
// ScanRequest.ProviderSource); may be empty.
//
// UBI-89 P1: a raw hash mismatch here used to always mean "stale," full
// stop -- unlike RunScan's own drift verdict, which already downgrades a
// candidate mismatch fully explained by null<->zero-value/materialization
// noise (FilterNormalizationNoise, UBI-63) before ever calling it real
// drift. This was a real, confirmed gap (hermetic repro:
// TestVerifyFreshness_FalseStaleOnNormalizationNoise), not a UBI-88
// regression -- UBI-88 never touched ObservedHash/resolution.inputs at
// all. For a core/resolver-produced modify specifically, "recorded" is
// the hash of the LEDGER's own reconstructed truth at resolve time
// (ObservedHash(FoldState(addr)), core/resolver.go's OpModify case) --
// not a fresh read the way an adoption/drift_adopt's recorded hash is
// (GenerateProposal's own res.ObservedHash, already fresh at generation
// time). A real SDKv2-vintage provider not round-tripping a "no value"
// attribute byte-for-byte between the resource's own last-recorded state
// and a later live read (the founder's own live AWS repro shape) can
// therefore raw-hash-mismatch on a genuinely UNTOUCHED resource. l is now
// used to re-derive that same raw recorded state (FoldState(addr) again
// -- the exact deterministic input that produced recorded's own hash,
// same pattern RunScan already uses) as a fallback ONLY when the raw
// hashes differ: a real, non-noise difference still refuses as stale
// (TestVerifyFreshness_RealChangeStillBlocksAlongsideNoise) -- this only
// ever downgrades a false positive, never masks a real one.
func VerifyFreshness(ctx context.Context, prov StateReader, l *Ledger, addr Address, providerSource string, providerConfig json.RawMessage, p *Proposal) error {
	in, found := p.ResourceInput(addr)
	if !found {
		return fmt.Errorf("verify freshness: no resolution.inputs entry for %s", addr)
	}
	recorded, lookup := in.ObservedHash, in.Lookup
	if len(lookup) == 0 {
		return fmt.Errorf("verify freshness: resolution.inputs entry for %s has no recorded lookup key", addr)
	}

	read, err := ReadAndFingerprint(ctx, prov, l, addr, providerSource, providerConfig, lookup)
	if err != nil {
		return fmt.Errorf("verify freshness: %w", err)
	}
	observed, fresh, resourceSchema := read.State, read.Hash, read.ResourceSchema
	if fresh == recorded {
		return nil
	}
	foldedState, ffound, ferr := l.FoldState(addr)
	if !p.Kind.NeedsApply() || p.Kind == KindDriftRevert {
		// It was planned on a read and not on what the ledger holds, so
		// going back to that is a change too (UBI-352).
		if ferr == nil && ffound {
			if changed, err := p.changedAgain(addr, foldedState, observed, resourceSchema); err == nil && len(changed) == 0 {
				return nil
			} else if err == nil {
				return staleSettlement(addr, changed)
			}
		}
	} else if ferr == nil && ffound {
		if before, after, derr := DiffAttributes(foldedState, observed); derr == nil {
			d := DriftBetween(addr.Type, before, after, resourceSchema)
			if d.None() {
				return nil
			}
			if len(d.Another) > 0 {
				return fmt.Errorf("%w: %s. %s", ErrStaleObservation, AnotherThing(addr, d.Another), "Look at it with a scan. If it should be this one from now on, have the ledger record what is there first, and then plan the change again")
			}
		}
	}
	return fmt.Errorf("%w: %s recorded %s, now %s. Look at what changed with a scan, and plan the change again", ErrStaleObservation, addr, recorded, fresh)
}

// VerifyDataSourceFreshness re-checks in, a "data_source"-kind
// resolution.inputs entry. Ship calls it for every one there is -- UBI-178's own "no new
// ledger machinery" claim is real for STORAGE (Kind: "data_source"
// reuses the exact same ResolutionInput shape "live_state" already
// established -- ObservedHash/Lookup, nothing new) but was incomplete
// for VERIFICATION: VerifyFreshness above is only ever called per
// Delta.Modifies target (core/executor/ship.go, both call sites,
// confirmed by reading them directly) -- a data source result never
// appears in a delta at all, it changes nothing, so nothing would ever
// re-check it without this.
//
// Deliberately stricter than VerifyFreshness's own FoldState/
// DiffAttributes/FilterNormalizationNoise fallback: that fallback exists
// for a real, specific provider-fidelity gap in how a MANAGED resource's
// own recorded state round-trips (this file's own doc comment on
// VerifyFreshness has the full account) -- whether the identical
// tolerance is correct for an arbitrary data source read is a real,
// separate, unanswered question, not assumed away by copying the same
// fallback here. A genuine hash mismatch always refuses; there is no
// silent-pass path.
//
// Each entry's own Resource field is expected to parse as an Address
// (ParseAddress) whose Type carries the data-source-vs-resource
// distinction by convention (e.g. "data_aws_ec2_instance", underscore,
// never a literal dot -- a dotted form does not survive
// Address.String()/ParseAddress's own round trip, ParseAddress splits
// on the first two dots only, ubiquex-knowledge/docs/engine/schema.md's own "Amendment: data
// sources" has the full real account, corrected here alongside that
// amendment rather than left disagreeing with it) -- the same
// three-component (stack, type, name) shape every other address in
// this codebase already uses, deliberately not a new struct.
func VerifyDataSourceFreshness(ctx context.Context, prov StateReader, providerSource string, providerConfig json.RawMessage, in ResolutionInput) error {
	addr, ok := ParseAddress(in.Resource)
	if !ok {
		return fmt.Errorf("verify data source freshness: %q is not a valid address", in.Resource)
	}
	if len(in.Lookup) == 0 {
		return fmt.Errorf("verify data source freshness: resolution.inputs entry for %s has no recorded lookup key", addr)
	}
	read, err := ReadAndFingerprint(ctx, prov, nil, addr, providerSource, providerConfig, in.Lookup)
	if err != nil {
		return fmt.Errorf("verify data source freshness: %w", err)
	}
	if read.Hash != in.ObservedHash {
		return fmt.Errorf("%w: %s recorded %s, now %s", ErrStaleObservation, addr, in.ObservedHash, read.Hash)
	}
	return nil
}

// NoStateError is ErrStateMissing for addr, with why and what to do.
func NoStateError(addr Address, why string) error {
	return fmt.Errorf("%w: %s was created, and what the provider answered couldn't be recorded: %s. Scan it and record what is there first", ErrStateMissing, addr, why)
}
