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

// Who made the drift, as the scan tool says it (UBI-349). `ubx scan
// --propose` records the answer as an intent source, whose words are fixed
// by the ledger's schema: there a lookup that failed, and a provider with no
// audit log at all, both read cloudtrail_unattributed / not_logged. An agent
// took that for an audit log that had been read and held nothing. Scan
// records nothing, so it says which of the three it was.
const (
	attributionFound      = "found"
	attributionNothing    = "nothing_found"
	attributionNotRead    = "not_read"
	attributionNoAuditLog = "no_audit_log"
)

type scanAttribution struct {
	Result string `json:"result"`
	Detail string `json:"detail"`
	// AuditLog names the log that was read, or that could not be.
	AuditLog string      `json:"audit_log,omitempty"`
	Events   []scanEvent `json:"events,omitempty"`
}

// scanEvent is one entry of the audit log about the resource.
type scanEvent struct {
	Actor    string `json:"actor"`
	Event    string `json:"event"`
	Time     string `json:"time"`
	SourceIP string `json:"source_ip,omitempty"`
	EventID  string `json:"event_id"`
}

// auditLogs are the audit logs ubx can read: by the last part of a
// provider's source, the name to give the log and the registry source
// newAttributionBackend knows it by, and how a proposal records it. ubx's own
// providers are named as the vendor's are, but for azure.
var auditLogs = map[string]struct {
	name, source string
	backend      core.AttributionBackend
}{
	"aws":        {"AWS CloudTrail", "hashicorp/aws", cloudtrail.Backend},
	"google":     {"the Google Cloud audit log", "hashicorp/google", gcp.Backend},
	"azurerm":    {"the Azure activity log", "hashicorp/azurerm", azure.Backend},
	"azure":      {"the Azure activity log", "hashicorp/azurerm", azure.Backend},
	"kubernetes": {"the Kubernetes audit log", "hashicorp/kubernetes", k8s.Backend},
	"helm":       {"the Kubernetes audit log", "hashicorp/helm", k8s.Backend},
}

// declaredSource is the source of the provider that the config names source.
// Under [providers] that name is a key of the config's own choosing.
func declaredSource(cfg *Config, source string) string {
	if cfg != nil {
		if declared, ok := cfg.Providers[source]["source"].(string); ok && declared != "" {
			return declared
		}
	}
	return source
}

// openAuditLog is newAttributionBackend. Tests replace it.
var openAuditLog = newAttributionBackend

// maxAuditErrorBytes is how much of a failed lookup's error is repeated.
const maxAuditErrorBytes = 500

// driftAttribution looks for who changed addr. source is the provider's, as
// the stack's config names it: under [providers] that is a key of the
// config's own choosing, and declared is what it stands for.
func driftAttribution(ctx context.Context, ledger *core.Ledger, addr core.Address, observed json.RawMessage, prov *stackProvider, cfg *Config) *scanAttribution {
	said, _ := whoDrifted(ctx, ledger, addr, observed, prov, cfg)
	return said
}

// whoDrifted is driftAttribution, and the same as a plan to keep the change
// records it. That tells the cases apart as scan does, and names AWS only for
// AWS (UBI-352).
func whoDrifted(ctx context.Context, ledger *core.Ledger, addr core.Address, observed json.RawMessage, prov *stackProvider, cfg *Config) (*scanAttribution, []core.IntentSource) {
	source := declaredSource(cfg, prov.Source)
	log, ok := auditLogs[providerShortName(source)]
	if !ok {
		which := "provider " + source
		if source == "" {
			which = "a provider that the stack configures by path"
		}
		return &scanAttribution{Result: attributionNoAuditLog,
			Detail: fmt.Sprintf("ubx has no audit log to read for %s, so nothing was looked up. Who made this change is not known, and that says nothing about whether anyone is on record", which)}, noAuditLog()
	}
	unknown := func(reason string) []core.IntentSource {
		return []core.IntentSource{{Kind: log.backend.UnattributedKind, Reason: reason, Backend: log.backend.Name}}
	}
	notRead := func(reason, why string) (*scanAttribution, []core.IntentSource) {
		return &scanAttribution{Result: attributionNotRead, AuditLog: log.name,
			Detail: fmt.Sprintf("%s could not be read, because %s. So it is not known whether it holds who made this change", log.name, why)}, unknown(reason)
	}
	failed := func(err error) (*scanAttribution, []core.IntentSource) {
		if ctx.Err() != nil {
			return notRead(core.ReasonNotRead, "the scan ran out of time")
		}
		return notRead(core.ReasonNotRead, "the lookup failed: "+cutText(strings.Join(strings.Fields(err.Error()), " "), maxAuditErrorBytes))
	}

	lookup, backend, closeFn, err := openAuditLog(ctx, log.source, prov.Config, cfg.K8sAudit)
	if errors.Is(err, errK8sAuditNotConfigured) {
		return notRead(core.ReasonNotConfigured, "the stack's .ubx/config does not say which cluster's log to read ([k8s_audit] cluster)")
	}
	if err != nil {
		return failed(err)
	}
	defer closeFn()
	until := time.Now().UTC()
	since := driftSince(ledger, addr, until)
	events, err := core.DriftEvents(ctx, lookup, addr, observed, since, until)
	if err != nil {
		return failed(err)
	}
	if len(events) == 0 {
		reason := core.ReasonNoMatchingEvent
		detail := fmt.Sprintf("%s was read from %s on, and holds nothing about this resource", log.name, since.Format(time.RFC3339))
		if until.Sub(since) < backend.DeliveryLag {
			detail += fmt.Sprintf(". An event can take up to %s to appear there, so a later scan may find one", backend.DeliveryLag)
			reason = core.ReasonDeliveryWindow
		}
		return &scanAttribution{Result: attributionNothing, AuditLog: log.name, Detail: detail}, unknown(reason)
	}
	out := &scanAttribution{Result: attributionFound, AuditLog: log.name,
		Detail: "these are the events about this resource since the ledger last recorded it, newest first. ubx does not say which of them caused the difference"}
	for _, e := range events {
		out.Events = append(out.Events, scanEvent{Actor: e.ActorARN, Event: e.EventName, Time: e.EventTime.UTC().Format(time.RFC3339), SourceIP: e.SourceIP, EventID: e.EventID})
	}
	return out, core.AttributedTo(events, log.backend)
}
