package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ubiquex/ubiquex/audit/azure"
	"github.com/ubiquex/ubiquex/audit/cloudtrail"
	"github.com/ubiquex/ubiquex/audit/gcp"
	"github.com/ubiquex/ubiquex/audit/k8s"
	"github.com/ubiquex/ubiquex/core"
)

// errK8sAuditNotConfigured means a kubernetes_*/helm_release drift was
// detected but .ubx/config's [k8s_audit] table (or its required "cluster"
// key) is absent -- UBI-22's "ONE configured backend in v1" constraint.
// This is a deliberate, non-error condition, not a real failure:
// attributeDrift recognizes it (errors.Is) and records
// audit_unattributed/not_configured instead of the generic not_logged
// every other newAttributionBackend failure produces.
var errK8sAuditNotConfigured = errors.New("k8s_audit: not configured in .ubx/config")

// attributeDrift best-effort attaches audit-log attribution (UBI-10, and
// UBI-21's generalization to a per-provider-source backend registry) to a
// drift_adopt proposal's Intent.Sources before it's printed/written.
// Best-effort by construction, all the way out to this call site: any
// failure along the way (no region/project to search in, can't build a
// backend client, credentials denied) degrades to an unattributed source
// via core.AttributeDrift itself, or is recorded directly as one here when
// the failure happens before core.AttributeDrift even gets a chance to
// run. This never returns an error that could block `ubx scan` from
// printing/writing the proposal it already generated.
func attributeDrift(ctx context.Context, ledger *core.Ledger, addr core.Address, res *core.ScanResult, proposal *core.Proposal, providerConfig json.RawMessage, providerSource string, k8sAudit K8sAuditConfig) {
	until, err := time.Parse(time.RFC3339, proposal.Resolution.ResolvedAt)
	if err != nil {
		until = time.Now().UTC()
	}
	proposal.Intent.Sources = append(proposal.Intent.Sources, driftSources(ctx, ledger, addr, res.Observed, until, providerConfig, providerSource, k8sAudit)...)
}

// driftSince is when to look for the cause of drift at addr from: the
// ledger's last observation of it.
func driftSince(ledger *core.Ledger, addr core.Address, until time.Time) time.Time {
	since, found, err := ledger.LastObservationTime(addr)
	if err != nil || !found {
		// Drift implies a prior observation exists (RunScan only classifies
		// ScanDrifted when a PreviousHash was already found), so this
		// shouldn't happen -- but best-effort means never blocking on it.
		// Fall back to a conservative 90-day window (CloudTrail's own
		// default retention) rather than skipping attribution outright.
		return until.Add(-90 * 24 * time.Hour)
	}
	return since
}

// driftSources is the attribution as a proposal records it. The scan tool,
// which records nothing, says it in its own words (driftAttribution).
func driftSources(ctx context.Context, ledger *core.Ledger, addr core.Address, observed json.RawMessage, until time.Time, providerConfig json.RawMessage, providerSource string, k8sAudit K8sAuditConfig) []core.IntentSource {
	since := driftSince(ledger, addr, time.Now().UTC())

	source, ok := auditLogSource(providerSource, addr)
	if !ok {
		return noAuditLog()
	}
	lookup, backend, closeFn, err := openAuditLog(ctx, source, providerConfig, k8sAudit)
	if err != nil {
		reason := core.ReasonNotLogged
		if errors.Is(err, errK8sAuditNotConfigured) {
			reason = core.ReasonNotConfigured
		}
		return []core.IntentSource{{Kind: backend.UnattributedKind, Reason: reason, Backend: backend.Name}}
	}
	defer closeFn()

	return core.AttributeDrift(ctx, lookup, addr, observed, since, until, backend)
}

// auditLogSource is the source that newAttributionBackend knows the audit log
// for addr by, and false if ubx has none to read for its provider. A provider
// that is given by its path has no source, and there the resource type says
// whose it is.
func auditLogSource(providerSource string, addr core.Address) (string, bool) {
	name := providerShortName(providerSource)
	if name == "" {
		name, _, _ = strings.Cut(addr.Type, "_")
	}
	log, ok := auditLogs[name]
	return log.source, ok
}

// noAuditLog is what a proposal records where there was nothing to read.
func noAuditLog() []core.IntentSource {
	return []core.IntentSource{{Kind: "audit_unattributed", Reason: core.ReasonNoAuditLog}}
}

// attributeGenesis best-effort attaches genesis-attribution audit-log
// evidence (UBI-45, ubiquex-knowledge/docs/engine/discovery.md's own "attribution bonus") to a
// freshly discovered resource's own new adoption proposal, before it's
// printed/written -- the exact same best-effort, never-blocking posture
// attributeDrift already established for drift, reusing
// newAttributionBackend completely unchanged (the same per-provider-
// source backend registry). The two real differences are entirely in
// what's searched for and what window: core.AttributeGenesis's own
// creationVerbs narrowing (never any drift-time anchor to work from --
// a discovered resource's own creation time is exactly the unknown this
// exists to find), so the search window is simply "as far back as this
// backend's own default retention goes" (CloudTrail's own documented
// 90-day management-event trail) through resolvedAt (or now).
func attributeGenesis(ctx context.Context, addr core.Address, observed json.RawMessage, proposal *core.Proposal, providerConfig json.RawMessage, providerSource string, k8sAudit K8sAuditConfig, creationVerbs []string) {
	until := time.Now().UTC()
	if resolvedAt, err := time.Parse(time.RFC3339, proposal.Resolution.ResolvedAt); err == nil {
		until = resolvedAt
	}
	since := until.Add(-90 * 24 * time.Hour) // CloudTrail's own default management-event retention

	source, ok := auditLogSource(providerSource, addr)
	if !ok {
		proposal.Intent.Sources = append(proposal.Intent.Sources, noAuditLog()...)
		return
	}
	lookup, backend, closeFn, err := openAuditLog(ctx, source, providerConfig, k8sAudit)
	if err != nil {
		reason := core.ReasonNotLogged
		if errors.Is(err, errK8sAuditNotConfigured) {
			reason = core.ReasonNotConfigured
		}
		proposal.Intent.Sources = append(proposal.Intent.Sources, core.IntentSource{
			Kind: backend.UnattributedKind, Reason: reason, Backend: backend.Name,
		})
		return
	}
	defer closeFn()

	sources := core.AttributeGenesis(ctx, lookup, addr, observed, since, until, backend, creationVerbs)
	proposal.Intent.Sources = append(proposal.Intent.Sources, sources...)
}

// newAttributionBackend picks the right core.EventLookup/
// core.AttributionBackend pair for providerSource (UBI-21,
// ubiquex-knowledge/records/retired/architecture.md — GCP support: "a small registry mapping provider
// source -> attribution backend"; UBI-22 adds a third entry). Dispatch is
// by which provider *scanned* the drifted resource, not by which cloud
// hosts it -- a kubernetes_*/helm_release resource is only ever scanned
// via --source hashicorp/kubernetes or hashicorp/helm, which is exactly
// what disambiguates it from an aws_eks_cluster's own CloudTrail-attributable
// drift (ubiquex-knowledge/records/retired/architecture.md — Kubernetes support §3). "hashicorp/google"
// gets audit/gcp; "hashicorp/kubernetes"/"hashicorp/helm" get audit/k8s,
// returning errK8sAuditNotConfigured if .ubx/config's [k8s_audit].cluster
// is unset -- never blocking, degrading to audit_unattributed/not_configured
// at the call site instead; "hashicorp/azurerm" gets audit/azure (UBI-37);
// everything else gets audit/cloudtrail. Callers ask auditLogSource or
// auditLogs first, so nothing but "hashicorp/aws" gets that far. closeFn is always non-nil and
// safe to call even when err != nil (a no-op in that case).
func newAttributionBackend(ctx context.Context, providerSource string, providerConfig json.RawMessage, k8sAudit K8sAuditConfig) (lookup core.EventLookup, backend core.AttributionBackend, closeFn func() error, err error) {
	noop := func() error { return nil }
	switch providerSource {
	case "hashicorp/google":
		client, err := gcp.New(ctx, projectFromProviderConfig(providerConfig))
		if err != nil {
			return nil, gcp.Backend, noop, err
		}
		return client, gcp.Backend, client.Close, nil
	case "hashicorp/kubernetes", "hashicorp/helm":
		if k8sAudit.Cluster == "" {
			return nil, k8s.Backend, noop, errK8sAuditNotConfigured
		}
		logGroup := k8sAudit.LogGroup
		if logGroup == "" {
			logGroup = k8s.LogGroupForCluster(k8sAudit.Cluster)
		}
		client, err := k8s.New(ctx, k8sAudit.Region, logGroup)
		if err != nil {
			return nil, k8s.Backend, noop, err
		}
		return client, k8s.Backend, noop, nil
	case "hashicorp/azurerm":
		client, err := azure.New(ctx, subscriptionFromProviderConfig(providerConfig))
		if err != nil {
			return nil, azure.Backend, noop, err
		}
		return client, azure.Backend, noop, nil
	default:
		client, err := cloudtrail.New(ctx, regionFromProviderConfig(providerConfig))
		if err != nil {
			return nil, cloudtrail.Backend, noop, err
		}
		return client, cloudtrail.Backend, noop, nil
	}
}

// regionFromProviderConfig extracts "region" from a provider config JSON
// object, e.g. {"region":"us-east-1"} -- the same config already passed to
// Provider.Configure for the scan itself, so attribution doesn't need the
// operator to supply a region twice.
func regionFromProviderConfig(raw json.RawMessage) string {
	var cfg struct {
		Region string `json:"region"`
	}
	_ = json.Unmarshal(raw, &cfg)
	return cfg.Region
}

// projectFromProviderConfig is regionFromProviderConfig's GCP counterpart:
// extracts "project" from the same provider-config JSON already passed to
// Provider.Configure, e.g. {"project":"my-project"}.
func projectFromProviderConfig(raw json.RawMessage) string {
	var cfg struct {
		Project string `json:"project"`
	}
	_ = json.Unmarshal(raw, &cfg)
	return cfg.Project
}

// subscriptionFromProviderConfig is regionFromProviderConfig's Azure
// counterpart: extracts "subscription_id" from the same provider-config
// JSON already passed to Provider.Configure, e.g.
// {"subscription_id":"...", "features":[{}]}.
func subscriptionFromProviderConfig(raw json.RawMessage) string {
	var cfg struct {
		SubscriptionID string `json:"subscription_id"`
	}
	_ = json.Unmarshal(raw, &cfg)
	return cfg.SubscriptionID
}

// recordedAttributedActor finds sources' own first (newest, per
// AttributeDrift's own ordering) real cloudtrail/gcp_audit source with an
// actor identity -- the "who:" half of a scan card or status --drift's
// own recorded-attribution surfacing. ok is false if sources carries no
// real attribution at all (never attempted, or attempted and empty).
func recordedAttributedActor(sources []core.IntentSource) (s core.IntentSource, ok bool) {
	for _, src := range sources {
		if core.IsAuditEvent(src.Kind) && src.ActorARN != "" {
			return src, true
		}
	}
	return core.IntentSource{}, false
}

// recordedUnattributedReason finds sources' own recorded
// cloudtrail_unattributed/audit_unattributed entry, if any -- UBI-49
// residual #5's correction: attribution having come back empty is
// already recorded, WITH its reason, at scan-propose time; this is just
// the read side other call sites (scan's own card, ship's recent-drift
// warning) share instead of each re-deriving it.
func recordedUnattributedReason(sources []core.IntentSource) (reason, backend string, ok bool) {
	for _, s := range sources {
		if s.Kind == "cloudtrail_unattributed" || s.Kind == "audit_unattributed" {
			return s.Reason, s.Backend, true
		}
	}
	return "", "", false
}

// lastRecordedAttribution finds addr's own most recent drift_adopt/
// adoption proposal and surfaces its recorded attribution, if any --
// UBI-49 residual round 1 finding #3's own reconciliation of
// ubiquex-knowledge/records/retired/cli-output-spec.md's status --drift mockup (which shows a "who:"
// line for the drift being displayed) against the real architecture
// (attribution only ever happens at scan-propose time, a fresh CloudTrail
// lookback with its own correlation window -- status --drift has no
// business attempting one itself, just to render one line). This only
// ever replays HISTORY: whatever a prior scan --propose/accept cycle
// already recorded for this exact address, never a live attempt for the
// drift being shown right now -- callers render it accordingly (e.g. with
// an explicit "(recorded at ...)" qualifier, not as if it explains the
// CURRENT drift). Stops at the most recent adopt-kind proposal
// specifically: if THAT one carries no real attribution, older history
// isn't consulted either, since surfacing a much staler actor as "who"
// would be more misleading than surfacing nothing.
func lastRecordedAttribution(st *styler, ledger *core.Ledger, addr core.Address) (line string, ok bool) {
	proposals, err := ledger.ProposalsForAddress(addr)
	if err != nil {
		return "", false
	}
	for i := len(proposals) - 1; i >= 0; i-- {
		p := proposals[i]
		if p.Kind != core.KindDriftAdopt && p.Kind != core.KindAdoption {
			continue
		}
		s, found := recordedAttributedActor(p.Intent.Sources)
		if !found {
			return "", false
		}
		return fmt.Sprintf("%s %s · %s · %s (recorded at %s)", st.Purple("who:"), s.ActorARN, s.EventName, s.EventTime, p.Kind), true
	}
	return "", false
}

// attributionCardLine renders sources' own attribution outcome as one
// display line for a scan card (ubiquex-knowledge/records/retired/cli-output-spec.md's own "who:"
// line) -- "" if sources carries no attribution info at all (attribution
// was never attempted for this proposal's kind, or --no-attribution was
// given). UBI-49 residual #5's correction made this necessary: before,
// an unattributed result was silently indistinguishable from "never
// attempted" -- now it renders its own recorded reason plus a re-scan
// hint, exactly like an attributed result renders its own actor.
func attributionCardLine(st *styler, sources []core.IntentSource) string {
	if s, ok := recordedAttributedActor(sources); ok {
		line := fmt.Sprintf("%s %s · %s · %s", st.Purple("who:"), s.ActorARN, s.EventName, s.EventTime)
		if s.SourceIP != "" {
			line += " from " + s.SourceIP
		}
		return line
	}
	if reason, backend, ok := recordedUnattributedReason(sources); ok {
		if reason == core.ReasonNoAuditLog {
			return fmt.Sprintf("%s not known (%s)", st.Dim("attribution:"), unattributedReason(reason, backend))
		}
		if backend != "" {
			return fmt.Sprintf("%s none found yet (%s, %s) -- re-scan to attribute", st.Dim("attribution:"), unattributedReason(reason, backend), backend)
		}
		return fmt.Sprintf("%s none found yet (%s) -- re-scan to attribute", st.Dim("attribution:"), unattributedReason(reason, ""))
	}
	return ""
}
