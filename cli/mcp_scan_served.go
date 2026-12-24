package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// The served scan tool (UBI-308; ADR 0005, design in
// ubiquex-knowledge/plans/cli-to-mcp-migration.md §5). It compares a
// served stack's resources, or one the ledger does not know, with live
// infrastructure, and reports. It proposes nothing and has no parameter
// that writes: what to do about drift is an open decision (plan Q-5).
//
// ubx_scan and ubx_status stay alongside it for now: removing them is a
// later step of the migration, not this one.

// Per-resource scan statuses.
const (
	scanClean      = "clean"
	scanDrifted    = "drifted"
	scanUnmanaged  = "unmanaged"
	scanUnreadable = "unreadable"
)

// scanTimeLimit bounds one scan call, as it does ubx_status's drift walk.
// Tests shorten it.
var scanTimeLimit = 60 * time.Second

type scanServedInput struct {
	Stack   string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	Address string `json:"address,omitempty" jsonschema:"optional: one resource the stack holds (<stack>.<type>.<name>). Omit to scan every resource the stack holds"`
	Type    string `json:"type,omitempty" jsonschema:"only for a resource the ledger does not know, with name and lookup and without address: its resource type, e.g. aws_s3_bucket"`
	Name    string `json:"name,omitempty" jsonschema:"only with type: a name to report the resource under"`
	Lookup  string `json:"lookup,omitempty" jsonschema:"only with type: a JSON object identifying the resource to the provider. Which attributes it needs differs per resource type and is often not id: an aws_sqs_queue is identified by queue_url. If it is wrong the resource comes back unreadable, with the attributes to use when the provider publishes them"`
}

type scanServedJSON struct {
	Format    int                  `json:"format"`
	Stack     string               `json:"stack"`
	Resources []scanServedResource `json:"resources"`
	Summary   scanServedSummary    `json:"summary"`
}

type scanServedResource struct {
	Address     string              `json:"address"`
	Status      string              `json:"status"`
	Reason      string              `json:"reason,omitempty"`      // unreadable: why
	Diff        []scanServedChange  `json:"diff,omitempty"`        // drifted: what
	Attribution []core.IntentSource `json:"attribution,omitempty"` // drifted: who, best effort
	State       json.RawMessage     `json:"state,omitempty"`       // unmanaged: the live state
}

// scanServedChange is one attribute that differs. Before is what the
// ledger holds and After is live; one that is missing was absent there.
type scanServedChange struct {
	Path   string          `json:"path"`
	Before json.RawMessage `json:"before,omitempty"`
	After  json.RawMessage `json:"after,omitempty"`
}

type scanServedSummary struct {
	Total      int `json:"total"`
	Clean      int `json:"clean"`
	Drifted    int `json:"drifted"`
	Unmanaged  int `json:"unmanaged"`
	Unreadable int `json:"unreadable"`
}

const scanToolDescription = "Compare a served stack with live infrastructure. With stack alone it reads every resource the stack's ledger holds; with address, that one. " +
	"Each comes back clean (live state matches the ledger); drifted, with diff (before is what the ledger holds, after is live) and attribution " +
	"(who changed it, best effort, from the cloud's audit log, or why that is not known); or unreadable, with the reason. " +
	"A resource deleted outside ubx is unreadable: the provider returns no state for it. " +
	"To look at a resource the ledger does not know, pass type, name and lookup instead of address: it comes back unmanaged, with its live state, or unreadable. " +
	"This makes real network reads. It creates no proposal, never ships or accepts anything, and adds nothing to the ledger. " +
	"It does write one thing to the stack: the ledger's salt, created on first use if the stack has none (on a git store, .ubx/salt and a .gitignore line). " +
	"A resource the ledger knows is read with the lookup, and through the provider, that the ledger recorded for it; a call that gives a lookup for one is refused. " +
	providerFromStackClaim + " " +
	"A sensitive attribute's value is returned only as a salted fingerprint, in the diff as well. " +
	"No tool here acts on what this finds: none adopts an unmanaged resource, and none records or reverts drift. Tell the person you are working for what you found."

func registerServedScanTool(server *mcp.Server, served *servedStacks) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "scan",
		Description: scanToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in scanServedInput) (*mcp.CallToolResult, any, error) {
		st, err := served.get(in.Stack)
		if err != nil {
			return nil, nil, err
		}
		out, err := computeServedScan(ctx, st, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})
}

// scanTarget is one resource to read, and how.
type scanTarget struct {
	addr     core.Address
	known    bool // the ledger holds it
	lookup   json.RawMessage
	provider *core.ProviderRef // the one the ledger recorded, if any
}

// parseScanInput checks the two forms the input can take, without the
// ledger. An empty address means the whole stack.
func parseScanInput(stack string, in scanServedInput) (addr core.Address, lookup json.RawMessage, err error) {
	if in.Type == "" && in.Name == "" && in.Lookup == "" {
		if in.Address == "" {
			return core.Address{}, nil, nil
		}
		addr, ok := core.ParseAddress(in.Address)
		if !ok {
			return core.Address{}, nil, fmt.Errorf("address %q is not of the form <stack>.<type>.<name>", in.Address)
		}
		if addr.Stack != stack {
			return core.Address{}, nil, fmt.Errorf("address %s belongs to stack %q, not %q", in.Address, addr.Stack, stack)
		}
		return addr, nil, nil
	}
	if in.Address != "" {
		return core.Address{}, nil, errors.New("pass address alone, for a resource the ledger holds, or type, name and lookup, for one it does not know; not both")
	}
	if in.Type == "" || in.Name == "" || in.Lookup == "" {
		return core.Address{}, nil, errors.New("type, name and lookup are all required for a resource the ledger does not know")
	}
	addr = core.Address{Stack: stack, Type: in.Type, Name: in.Name}
	if parsed, ok := core.ParseAddress(addr.String()); !ok || parsed != addr {
		return core.Address{}, nil, fmt.Errorf("type %q cannot be part of a resource address: it holds a dot", in.Type)
	}
	var key map[string]json.RawMessage
	if err := json.Unmarshal([]byte(in.Lookup), &key); err != nil || len(key) == 0 {
		return core.Address{}, nil, errors.New(`lookup must be a JSON object with at least one attribute, for example {"id": "..."}`)
	}
	return addr, json.RawMessage(in.Lookup), nil
}

// scanTargets is what the call reads, from the stack's live resources. A
// lookup from the call is used only for a resource the ledger has never
// recorded one for.
func scanTargets(ledger *core.Ledger, fleet []core.FleetEntry, addr core.Address, lookup json.RawMessage) ([]scanTarget, error) {
	var targets []scanTarget
	for _, e := range fleet {
		if addr != (core.Address{}) && e.Address != addr {
			continue
		}
		if lookup != nil {
			return nil, fmt.Errorf("the ledger already holds %s and recorded how to look it up, so a lookup from the call is not accepted. Call scan with address %s", addr, addr)
		}
		// Not e.Lookup: after a modify that is still the key the change
		// was planned with, and LastLookup has the one from after it.
		recorded, _, err := ledger.LastLookup(e.Address)
		if err != nil {
			return nil, err
		}
		targets = append(targets, scanTarget{addr: e.Address, known: true, lookup: recorded, provider: e.Provider})
	}
	if addr == (core.Address{}) || len(targets) > 0 {
		return targets, nil
	}
	_, seen, err := ledger.LastLookup(addr)
	if err != nil {
		return nil, err
	}
	switch {
	case seen:
		return nil, fmt.Errorf("the ledger records %s as destroyed, so scan has nothing to compare it with. Call why with subject %s to see what destroyed it", addr, addr)
	case lookup == nil:
		return nil, fmt.Errorf("stack %s holds no live resource at %s. Call stacks to see the addresses it does hold, or pass type, name and lookup to look at one the ledger does not know", addr.Stack, addr)
	}
	return []scanTarget{{addr: addr, lookup: lookup}}, nil
}

func computeServedScan(ctx context.Context, st *servedStack, in scanServedInput) (*scanServedJSON, error) {
	addr, lookup, err := parseScanInput(st.Name, in)
	if err != nil {
		return nil, err
	}
	opened, closeLedger, err := st.openLedgerToFold(ctx)
	if err != nil {
		return nil, err
	}
	defer closeLedger()
	// One scan is one operation: each resource folds the chain again, and
	// this way an entry is hashed once per call (UBI-325).
	ledger := opened.Operation()

	// The fold comes before anything else, the salt above all: it is what
	// refuses a ledger that holds another stack (openLedgerToFold).
	fleet, err := ledger.Fleet(st.Name)
	if err != nil {
		return nil, err
	}
	targets, err := scanTargets(ledger, fleet, addr, lookup)
	if err != nil {
		return nil, err
	}
	if err := requireStackProvider(st.Cfg); err != nil {
		return nil, err
	}
	out := &scanServedJSON{Format: jsonFormatVersion, Stack: st.Name, Resources: []scanServedResource{}}
	if len(targets) == 0 {
		return out, nil
	}
	salt, err := ledger.Salt()
	if err != nil {
		return nil, err
	}
	readers, err := newStackReaders(st.Cfg, salt)
	if err != nil {
		return nil, err
	}
	defer readers.Close()

	limited, cancel := context.WithTimeout(ctx, scanTimeLimit)
	defer cancel()
	// Attribution waits until every resource has been read, so that a slow
	// audit log cannot use up the time the reads need.
	var attribute []func()
	for _, target := range targets {
		r := scanServedResource{Address: target.addr.String()}
		observed, prov, err := readTarget(limited, ledger, readers, target, &r)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch {
		case err != nil && limited.Err() != nil:
			r.Status, r.Reason = scanUnreadable, fmt.Sprintf("not read: the scan reached its %s limit. Call scan with this resource alone", scanTimeLimit)
		case err != nil:
			r.Status, r.Reason = scanUnreadable, err.Error()
		case r.Status == scanDrifted:
			i, target := len(out.Resources), target
			attribute = append(attribute, func() {
				out.Resources[i].Attribution = driftSources(limited, ledger, target.addr, observed, time.Now().UTC(), prov.Config, prov.Source, st.Cfg.K8sAudit)
			})
		}
		out.Resources = append(out.Resources, r)
		out.Summary.count(r.Status)
	}
	for _, f := range attribute {
		f()
	}
	return out, nil
}

func (s *scanServedSummary) count(status string) {
	s.Total++
	switch status {
	case scanClean:
		s.Clean++
	case scanDrifted:
		s.Drifted++
	case scanUnmanaged:
		s.Unmanaged++
	default:
		s.Unreadable++
	}
}

// readTarget reads one resource and fills in what r says about it. An
// error is the reason it is unreadable.
func readTarget(ctx context.Context, ledger *core.Ledger, readers *stackReaders, target scanTarget, r *scanServedResource) (observed json.RawMessage, prov *stackProvider, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(target.lookup) == 0 {
		return nil, nil, errors.New("the ledger recorded no lookup for this resource, so the provider cannot be asked for it")
	}
	recorded := target.provider
	if recorded != nil && recorded.Source == "" {
		// Created through a provider configured by path, which has no name
		// to record: the same as nothing recorded.
		recorded = nil
	}
	if err := readers.checkRecorded(recorded); err != nil {
		return nil, nil, err
	}
	prov, err = readers.forResource(ctx, target.addr, recorded)
	if err != nil {
		return nil, nil, err
	}
	res, err := core.RunScan(ctx, prov.Reader, ledger, core.ScanRequest{
		Address:        target.addr,
		ProviderConfig: prov.Config,
		CurrentState:   target.lookup,
		ProviderSource: prov.Source,
	})
	if target.known && errors.Is(err, core.ErrResourceUnreadable) {
		// The error's own text is about choosing a lookup, and here the
		// ledger's was used.
		return nil, nil, errors.New("the provider returned no state for the lookup the ledger recorded: the resource no longer exists, or is no longer found by it")
	}
	if err != nil {
		return nil, nil, err
	}

	switch {
	case !target.known:
		r.Status, r.State = scanUnmanaged, res.Observed
	case res.Outcome == core.ScanNew:
		return nil, nil, errors.New("the ledger lists this resource but holds no state to compare it with")
	case res.Outcome == core.ScanUnchanged:
		r.Status = scanClean
	default:
		if r.Diff, err = readers.driftDiff(prov, res); err != nil {
			return nil, nil, err
		}
		r.Status = scanDrifted
		if len(r.Diff) == 0 {
			r.Status = scanClean
		}
	}
	return res.Observed, prov, nil
}

// checkRecorded refuses to read a resource through any provider but the
// one the ledger recorded for it. A provider table already refuses this
// itself, in words about proposals; a single [provider] does not, since it
// has nothing to choose between. A provider configured by path has no name
// to compare.
func (r *stackReaders) checkRecorded(recorded *core.ProviderRef) error {
	if recorded == nil {
		return nil
	}
	pinned, declared := r.cfg.Provider.Version, r.cfg.Provider.Source == recorded.Source
	if r.pool != nil {
		if _, dynamic := r.cfg.Providers[recorded.Source]; dynamic {
			return nil
		}
		pinned, declared = r.cfg.ThirdpartyProviders[recorded.Source]
	} else if r.cfg.Provider.Path != "" {
		return nil
	}
	switch {
	case !declared:
		return fmt.Errorf("the ledger recorded provider %s for this resource, and the stack's .ubx/config does not declare it", recorded.Source)
	case recorded.Version != "" && recorded.Version != pinned:
		return fmt.Errorf("the ledger recorded provider %s at version %s for this resource, and the stack's .ubx/config pins %s", recorded.Source, recorded.Version, pinned)
	}
	return nil
}

// driftDiff is what differs between the ledger and the live state, with
// the same normalization RunScan's own verdict applies. The live side
// comes redacted. The ledger's side was redacted when it was recorded, by
// what the provider called sensitive then; an attribute it has come to
// call sensitive since is still in the ledger as its value. So that side
// is redacted again by today's schema. The two then compare as
// fingerprints, which can leave no difference at all.
func (r *stackReaders) driftDiff(prov *stackProvider, res *core.ScanResult) ([]scanServedChange, error) {
	schema, ok := res.ResourceSchema.(*provider.Schema)
	if !ok {
		return nil, fmt.Errorf("unexpected resource schema type %T", res.ResourceSchema)
	}
	recorded, err := redactRecorded(prov.Source, res.Address.Type, schema.Block, r.salt, res.PreviousState)
	if err != nil {
		return nil, err
	}
	before, after, err := core.DiffAttributes(recorded, res.Observed)
	if err != nil {
		return nil, err
	}
	before, after = core.FilterNormalizationNoise(before, after, res.ResourceSchema)
	var diff []scanServedChange
	for _, path := range sortedAttributePaths(before, after) {
		diff = append(diff, scanServedChange{Path: path, Before: before[path], After: after[path]})
	}
	return diff, nil
}

// redactRecorded is provider.Redact for state the ledger already holds,
// where a value may be a fingerprint already. Redact would fingerprint the
// fingerprint, so those are put back.
func redactRecorded(source, typeName string, block provider.Block, salt []byte, state json.RawMessage) (json.RawMessage, error) {
	redacted, err := provider.Redact(source, typeName, block, salt, state)
	if err != nil {
		return nil, err
	}
	var was, now any
	if err := json.Unmarshal(state, &was); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(redacted, &now); err != nil {
		return nil, err
	}
	return json.Marshal(keepFingerprints(was, now))
}

// keepFingerprints returns now with every value that was a fingerprint in
// was restored.
func keepFingerprints(was, now any) any {
	switch w := was.(type) {
	case map[string]any:
		if marker, ok := w[core.RedactedMarkerKey].(map[string]any); ok && len(w) == 1 && marker != nil {
			return w
		}
		if n, ok := now.(map[string]any); ok {
			for k, v := range w {
				if _, ok := n[k]; ok {
					n[k] = keepFingerprints(v, n[k])
				}
			}
		}
	case []any:
		if n, ok := now.([]any); ok && len(n) == len(w) {
			for i, v := range w {
				n[i] = keepFingerprints(v, n[i])
			}
		}
	}
	return now
}
