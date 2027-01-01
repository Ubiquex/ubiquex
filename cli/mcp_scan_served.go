package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/provider"
)

// The served scan tool (UBI-308; ADR 0005, design in
// ubiquex-knowledge/plans/cli-to-mcp-migration.md §5). It compares a
// served stack's resources, or one the ledger does not know, with live
// infrastructure, and reports. It proposes nothing and has no parameter
// that writes: plan's reconcile settles what it finds (ADR 0014).

// Per-resource scan statuses.
const (
	scanClean      = "clean"
	scanDrifted    = "drifted"
	scanNotFound   = "not_found"
	scanUnmanaged  = "unmanaged"
	scanUnreadable = "unreadable"
)

// scanTimeLimit bounds one scan call. Tests shorten it.
var scanTimeLimit = 60 * time.Second

type scanServedInput struct {
	Stack   string `json:"stack" jsonschema:"a stack name, as the stacks tool lists it"`
	Address string `json:"address,omitempty" jsonschema:"one resource the stack holds or has destroyed (<stack>.<type>.<name>). Omit to scan every live one"`
	Type    string `json:"type,omitempty" jsonschema:"for a resource the ledger does not know, with name and lookup and without address: e.g. aws_s3_bucket"`
	Name    string `json:"name,omitempty" jsonschema:"only with type: a name to report the resource under"`
	Lookup  string `json:"lookup,omitempty" jsonschema:"only with type: a JSON object that identifies it. Which attributes it needs differs per type and is often not id: an aws_sqs_queue has queue_url. If it is wrong the resource comes back unreadable, with the attributes to use when the provider publishes them"`
	placeInput
}

// place is where in the answer to look. With the whole stack, After is an address
// (scanTargets), and there is no path: a second scan would read everything again.
func (in scanServedInput) place() placeInput {
	if in.Address == "" && in.Type == "" {
		return placeInput{}
	}
	return in.placeInput
}

type scanServedJSON struct {
	Format    int                  `json:"format"`
	Stack     string               `json:"stack"`
	Resources []scanServedResource `json:"resources"`
	Summary   scanServedSummary    `json:"summary"`

	// RecordedInClear is about the whole stack, whatever was scanned.
	RecordedInClear []clearJSON `json:"recorded_in_clear,omitempty"`

	whole bool // the scan is of the whole stack
}

type scanServedResource struct {
	Address     string             `json:"address"`
	Status      string             `json:"status"`
	Reason      string             `json:"reason,omitempty"`      // unreadable, not_found: why
	Diff        []scanServedChange `json:"diff,omitempty"`        // drifted: what
	Attribution *scanAttribution   `json:"attribution,omitempty"` // drifted: who, best effort
	State       json.RawMessage    `json:"state,omitempty"`       // unmanaged: the live state
	NotKnown    []string           `json:"not_known,omitempty"`   // clean, drifted: what the status says nothing about

	// StateMissing is set for a drifted one of which the ledger never had the
	// state, and says why (core.Ledger.StateMissing).
	StateMissing string `json:"state_missing,omitempty"`

	ServerSet []string `json:"server_set,omitempty"` // clean, drifted: core.ScanResult.ServerSet
	MadeAnew  []string `json:"made_anew,omitempty"`  // drifted: core.ScanResult.Another

	unsalted []string // those of NotKnown that only the ledger's missing salt keeps from being compared

	// ManagedAs is set for what comes back unmanaged, a destroyed address
	// or a lookup from the call: the stack's live resources of the same
	// type that the ledger looks up in the same way, so what was found is
	// one of theirs (UBI-336, UBI-340).
	ManagedAs []string `json:"managed_as,omitempty"`

	// Both are set when the stack's settings pin another version of the
	// resource's provider than the ledger recorded for it.
	RecordedVersion string `json:"recorded_version,omitempty"`
	ReadVersion     string `json:"read_version,omitempty"`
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
	NotFound   int `json:"not_found"`
	Unmanaged  int `json:"unmanaged"`
	Unreadable int `json:"unreadable"`
}

// providerFromStackClaim is what scan says about where the provider comes
// from. It is a claim under test (TestMCP_DescriptionClaimsAreTested).
const providerFromStackClaim = "The provider it launches, and that provider's configuration, come from the stack's own settings as they are when you call, " +
	"exactly as for schema, plan and apply; no call can name a binary to run or supply provider configuration."

const scanToolDescription = "Compare a served stack with live infrastructure. With stack alone it reads every live resource the stack's ledger holds; with address, that one. " +
	"Each comes back clean (live state matches the ledger, but for what only the provider can set); drifted, with diff (before is what the ledger holds, after is live) and attribution " +
	"(who changed it); not_found (the provider answered, and has no state for the lookup); or unreadable, with the reason " +
	"(the provider failed, the scan ran out of time, or the ledger recorded no lookup). " +
	"clean covers only what the provider returned. not_known names the sensitive attributes that the ledger holds and the provider returned no value for: nothing says whether one of those changed, so say so when you report clean. " +
	"A read of a live resource sends the provider the recorded state, without its sensitive values, and an ordinary attribute that the provider does not return can come back just as it was sent. A change to one of those is not seen, and nothing here tells which they are. " +
	"server_set names the attributes that have another value now and that only the provider can set, such as an etag or a status. They are not in diff, a resource where nothing else differs is clean, and a change or a destroy that was planned before still goes through: nobody has to have done anything, and there is nothing to keep or to undo. " +
	"made_anew, on a drifted one, names the attributes that say that this is another thing than the one in the ledger: its own ID, or when it was made. The one in the ledger is gone, and somebody made this one under the same name, so tell the person. A change or a destroy of it is refused until they have approved a keep. " +
	"Without made_anew it can still be another one, if the provider returns nothing that would tell the two apart. " +
	"state_missing, on a drifted one, says why the ledger never had its state: ubx created it, and what the provider answered then couldn't be recorded. diff is all that is there now, and nobody has to have changed anything, so nothing is looked up about who did. " +
	"Reconcile it with keep, which records the state; undo is refused. " +
	"attribution.result is found (with events: who, what and when, from the provider's audit log), nothing_found (that log was read and holds nothing about the resource), " +
	"not_read (it could not be read, and detail says why), or no_audit_log (ubx has none to read for this provider, so nothing was looked up). " +
	"Only nothing_found means that a log was read and came back empty: do not say so for not_read or no_audit_log. " +
	"not_found means the resource no longer exists, or the recorded lookup no longer finds it. The provider cannot tell the two apart, so do not report it as deleted. " +
	"To check that a destroy worked, pass the address of the destroyed resource: not_found means the provider finds nothing there, and anything found is unmanaged, with its live state. " +
	"If that one carries managed_as, the destroy did not fail: the stack has live resources of the same type, recorded with the same lookup, at the addresses listed there, and what was found is theirs. " +
	"Only this stack is checked for that, so without managed_as the resource may still belong to another stack. " +
	"A scan of the whole stack leaves destroyed resources out. " +
	"To look at a resource the ledger does not know, pass type, name and lookup instead of address: it comes back unmanaged, with its live state, or not_found if the lookup has everything that identifies one of that type and the provider finds nothing. " +
	"It is unreadable if the lookup lacks some of that, and for one of Terraform's providers also when nothing is there, because those don't say what identifies a resource. " +
	"If that one carries managed_as, the stack already manages it, at the addresses listed there: it has live resources of the same type, recorded with exactly this lookup. " +
	"Without managed_as, this stack may still manage it under a lookup with other attributes, and another stack may manage it. " +
	"This makes real network reads. It creates no proposal, never ships or accepts anything, and adds nothing to the ledger. " +
	"It can write two things beside the ledger: the ledger's salt, created on first use if the stack has none (on a git store, .ubx/salt and a .gitignore line), " +
	"and, if the ledger's files hold the value of a sensitive attribute in the clear, a list of the names of such attributes (.ubx/sensitive.json), by which every tool hides it from then on. " +
	"recorded_in_clear lists those values, by address, attribute and the first proposal that has it, without the value: tell the person that each has to be rotated, if it was not since. " +
	"A resource the ledger knows, live or destroyed, is read with the lookup, and through the provider source, that the ledger recorded for it; a call that gives a lookup for one is refused. " +
	"If the stack's settings no longer have that provider, or have one of ubx's own under that name with another source, the resource is unreadable. If they have another version of it, that version does the reading and the resource carries " +
	"recorded_version and read_version; a difference it shows can then come from the version, with nobody having changed anything. " +
	providerFromStackClaim + " " +
	"A sensitive attribute's value is returned only as a salted fingerprint, in the diff as well. " +
	"To settle a resource that is drifted, call plan with reconcile and its address. Action keep has the ledger record what is there now, and undo puts back what the ledger recorded. For one that is not_found, keep records it as gone. " +
	"Tell the person you are working for what you found, and ask which of the two they want unless they have said so: it is their approval that settles it. " +
	"No tool here adopts an unmanaged resource: a person does that, with `ubx scan --lookup` and `ubx accept`."

func registerServedScanTool(server *mcp.Server, served *servedStacks) {
	addTool(server, &mcp.Tool{
		Name:        "scan",
		Description: scanToolDescription,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in scanServedInput) (any, error) {
		st, err := served.get(ctx, in.Stack)
		if err != nil {
			return nil, err
		}
		out, err := computeServedScan(ctx, st, in)
		if err != nil {
			return nil, err
		}
		return out, nil
	})
}

// scanTarget is one resource to read, and how.
type scanTarget struct {
	addr     core.Address
	live     bool // the ledger holds it
	recorded bool // lookup is the ledger's: the resource is live, or was destroyed
	lookup   json.RawMessage
	provider *core.ProviderRef // the one the ledger recorded, if any
}

// parseScanInput checks the two forms the input can take, without the
// ledger. An empty address means the whole stack.
func parseScanInput(stack string, in scanServedInput) (addr core.Address, lookup json.RawMessage, err error) {
	if in.Type == "" && in.Name == "" && in.Lookup == "" {
		if in.Address == "" {
			if in.Path != "" {
				return core.Address{}, nil, errors.New("path goes with the address of one resource. A scan of the whole stack goes on with after alone, which is the last address that the answer before had")
			}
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
		return core.Address{}, nil, errors.New(`lookup must be a JSON object with at least one attribute, for example {"id": "..."}. If that is not what identifies the type, the answer says what does, where the provider publishes it`)
	}
	return addr, json.RawMessage(in.Lookup), nil
}

// scanTargets is what the call reads: the stack's live resources, or the
// one at addr, which may also be one the ledger records as destroyed. A
// lookup from the call is used only for a resource the ledger has never
// held.
func scanTargets(ledger *core.Ledger, fleet []core.FleetEntry, addr core.Address, lookup json.RawMessage) ([]scanTarget, error) {
	var targets []scanTarget
	for _, e := range fleet {
		if addr != (core.Address{}) && e.Address != addr {
			continue
		}
		if lookup != nil {
			return nil, fmt.Errorf("the ledger already holds %s and recorded how to look it up, so a lookup from the call is not accepted. Call scan with address %s", addr, addr)
		}
		targets = append(targets, scanTarget{addr: e.Address, live: true, recorded: true, lookup: e.Lookup, provider: e.Provider})
	}
	if addr == (core.Address{}) || len(targets) > 0 {
		return targets, nil
	}
	addresses, err := ledger.Addresses(true)
	if err != nil {
		return nil, err
	}
	for _, a := range addresses {
		if a.Address != addr || !a.Tombstoned {
			continue
		}
		if lookup != nil {
			return nil, fmt.Errorf("the ledger records %s as destroyed, so a lookup from the call is not accepted. Call scan with address %s to read it with the lookup the ledger recorded", addr, addr)
		}
		recorded, _, err := ledger.LastLookup(addr)
		if err != nil {
			return nil, err
		}
		return []scanTarget{{addr: addr, recorded: true, lookup: recorded, provider: a.Provider}}, nil
	}
	if lookup == nil {
		return nil, fmt.Errorf("stack %s holds no live resource at %s. Call stacks to see the addresses it does hold, or pass type, name and lookup to look at one the ledger does not know", addr.Stack, addr)
	}
	return []scanTarget{{addr: addr, lookup: lookup}}, nil
}

func computeServedScan(ctx context.Context, served *servedStack, in scanServedInput) (*scanServedJSON, error) {
	addr, lookup, err := parseScanInput(served.Name, in)
	if err != nil {
		return nil, err
	}
	ledger, closeLedger, err := served.openLedger(ctx)
	if err != nil {
		return nil, err
	}
	defer closeLedger()

	// The fold comes before anything else, the salt above all: it is what
	// refuses a ledger that holds another stack (ErrMisplacedEntry).
	fleet, err := ledger.Fleet()
	if err != nil {
		return nil, err
	}
	st, err := served.inCall(ledger)
	if err != nil {
		return nil, err
	}
	targets, err := scanTargets(ledger, fleet, addr, lookup)
	if err != nil {
		return nil, err
	}
	whole := addr == core.Address{}
	if whole && in.After != "" {
		if _, ok := core.ParseAddress(in.After); !ok {
			return nil, fmt.Errorf("after has to be an address, <stack>.<type>.<name>, and %q is not", in.After)
		}
		// The fleet is sorted by address.
		targets = slices.DeleteFunc(targets, func(t scanTarget) bool { return t.addr.String() <= in.After })
	}
	if err := st.Cfg.checkHasProvider(); err != nil {
		return nil, err
	}
	out := &scanServedJSON{Format: jsonFormatVersion, Stack: st.Name, Resources: []scanServedResource{}, whole: whole}
	if len(targets) == 0 {
		return out, nil
	}
	salt, err := ledger.Salt()
	if err != nil {
		return nil, err
	}
	readers, err := newStackReaders(st.Cfg, salt, st.secrets(), st.set.schemas)
	if err != nil {
		return nil, err
	}
	defer readers.Close()
	scan := stackScan{ledger: ledger, readers: readers, cfg: st.Cfg, fleet: fleet, limit: scanTimeLimit, attribute: true,
		tooLate: "Call scan with this resource alone"}
	if err := scan.run(ctx, targets, out); err != nil {
		return nil, err
	}
	return out, nil
}

// stackScan compares resources with the ledger, for the scan tool and for a
// `ubx scan` that only looks.
type stackScan struct {
	ledger  *core.Ledger
	readers *stackReaders
	cfg     *Config
	fleet   []core.FleetEntry // what the stack holds

	limit     time.Duration
	tooLate   string // what to do about a resource that limit left unread
	attribute bool   // look for who changed what has drifted
}

// run reads targets and adds what it finds to out.
func (s *stackScan) run(ctx context.Context, targets []scanTarget, out *scanServedJSON) error {
	limited, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	// Attribution waits until every resource has been read, so that a slow
	// audit log cannot use up the time the reads need.
	var attribute []func()
	for _, target := range targets {
		r := scanServedResource{Address: target.addr.String()}
		res, prov, err := readTarget(limited, s.ledger, s.readers, target, &r)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err != nil && limited.Err() != nil:
			r.Status, r.Reason = scanUnreadable, fmt.Sprintf("not read: the scan reached its %s limit. %s", s.limit, s.tooLate)
		case err != nil:
			r.Status, r.Reason = scanUnreadable, err.Error()
		case r.Status == scanDrifted && s.attribute && r.StateMissing == "":
			i, target := len(out.Resources), target
			attribute = append(attribute, func() {
				out.Resources[i].Attribution = driftAttribution(limited, s.ledger, target.addr, res.Observed, prov, s.cfg)
			})
		}
		if r.Status == scanUnmanaged {
			r.ManagedAs = managedAs(s.fleet, target)
		}
		out.Resources = append(out.Resources, r)
		out.Summary.count(r.Status)
	}
	for _, f := range attribute {
		f()
	}
	var err error
	out.RecordedInClear, err = recordedInClear(s.ledger)
	return err
}

// managedAs lists the resources in fleet, one stack's live ones, that the
// ledger records with target's type and lookup.
func managedAs(fleet []core.FleetEntry, target scanTarget) []string {
	var addresses []string
	for _, e := range fleet {
		if e.Address.Type == target.addr.Type && core.SameLookup(e.Lookup, target.lookup) {
			addresses = append(addresses, e.Address.String())
		}
	}
	return addresses
}

func (s *scanServedSummary) count(status string) {
	s.Total++
	switch status {
	case scanClean:
		s.Clean++
	case scanDrifted:
		s.Drifted++
	case scanNotFound:
		s.NotFound++
	case scanUnmanaged:
		s.Unmanaged++
	default:
		s.Unreadable++
	}
}

// notThere is why err means that the thing at addr is gone, or "" if it can also be
// that it couldn't be read. recorded is that it was looked for with the lookup in
// the ledger.
func notThere(err error, addr core.Address, recorded bool) string {
	switch {
	case recorded && errors.Is(err, core.ErrResourceUnreadable):
		// The provider answered. The error's own text is about choosing a
		// lookup, and here the ledger's was used.
		return "the provider returned no state for the lookup the ledger recorded: the resource no longer exists, or that lookup no longer finds it"
	case errors.Is(err, core.ErrNothingThere):
		says := "the provider finds nothing there, and the lookup has everything that identifies a " + addr.Type + ". It looked only where the settings of the provider, or the lookup, say, such as in one region or account"
		if with := core.OnlyWith(err); with != "" {
			says += ". " + with
		}
		return says
	}
	return ""
}

// readTarget reads one resource and fills in what r says about it. An
// error is the reason it is unreadable. res is nil if the provider answered
// and has no such resource.
func readTarget(ctx context.Context, ledger *core.Ledger, readers *stackReaders, target scanTarget, r *scanServedResource) (res *core.ScanResult, prov *stackProvider, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(target.lookup) == 0 {
		return nil, nil, errors.New("the ledger recorded no lookup for this resource, so the provider cannot be asked for it")
	}
	prov, err = readers.forRecorded(ctx, target.addr, target.provider)
	if err != nil {
		return nil, nil, err
	}
	if prov.RecordedVersion != "" {
		r.RecordedVersion, r.ReadVersion = prov.RecordedVersion, prov.Through.Version
	}
	res, err = core.RunScan(ctx, prov.Reader, ledger, core.ScanRequest{
		Address:        target.addr,
		ProviderConfig: prov.Config,
		CurrentState:   target.lookup,
		ProviderSource: prov.Source,
		Through:        prov.Through,
	})
	if reason := notThere(err, target.addr, target.recorded); reason != "" {
		r.Status, r.Reason = scanNotFound, reason
		return nil, prov, nil
	}
	if err != nil {
		return nil, nil, err
	}

	r.NotKnown, r.StateMissing = res.NotKnown, res.StateMissing
	if target.live {
		r.ServerSet, r.MadeAnew = res.ServerSet, res.Another
	}
	switch {
	case !target.live:
		r.Status, r.State = scanUnmanaged, res.Observed
	case res.Outcome == core.ScanNew:
		return nil, nil, errors.New("the ledger lists this resource but holds no state to compare it with")
	case res.Outcome == core.ScanUnchanged:
		r.Status = scanClean
	default:
		if r.Diff, err = readers.driftDiff(prov, res); err != nil {
			return nil, nil, err
		}
		if readers.noSalt {
			r.Diff, r.unsalted = withoutFingerprints(r.Diff)
			r.NotKnown = slices.Sorted(slices.Values(slices.Concat(r.NotKnown, r.unsalted)))
		}
		r.Status = scanDrifted
		if len(r.Diff) == 0 && r.StateMissing == "" {
			r.Status = scanClean
		}
	}
	return res, prov, nil
}

// atPinnedVersion is the provider scan reads a resource through, given the
// one the ledger recorded for it: the same source, at the version the
// stack's settings pin now, so that a version bump does not hide every
// resource until each is modified (UBI-335). A source the settings do not
// have is refused, and so is one of ubx's own providers that has another
// schema source under the same name now: that is another provider.
//
// Only scan reads this way. apply ships through the exact version a
// proposal was approved with, and providerPool.Get refuses any other.
func (r *stackReaders) atPinnedVersion(recorded *core.ProviderRef) (*core.ProviderRef, error) {
	if recorded == nil {
		return nil, nil
	}
	now, declared := declaredNow(r.cfg, recorded.Source)
	if !declared {
		return nil, fmt.Errorf("the ledger recorded provider %s for this resource, and the stack does not declare it", recorded.Source)
	}
	if recorded.Schema != "" && now.Schema != "" && recorded.Schema != now.Schema {
		return nil, fmt.Errorf("the ledger recorded %s as provider %s for this resource, and the stack has %s under that name now", recorded.Schema, recorded.Source, now.Schema)
	}
	ref := now.Ref()
	return &ref, nil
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
	recorded, err := provider.Redact(prov.Source, res.Address.Type, schema.Block, r.salt, res.PreviousState)
	if err != nil {
		return nil, err
	}
	before, after, err := res.Diff(recorded)
	if err != nil {
		return nil, err
	}
	var diff []scanServedChange
	for _, path := range sortedAttributePaths(before, after) {
		diff = append(diff, scanServedChange{Path: path, Before: before[path], After: after[path]})
	}
	return diff, nil
}
