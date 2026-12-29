package cli

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-349: who made the drift. A log that was read and holds nothing, a
// log that could not be read, and a provider with no log are three answers.

type auditLog struct {
	events []core.CloudTrailEvent
	err    error
}

func (a auditLog) LookupEvents(context.Context, string, time.Time, time.Time) ([]core.CloudTrailEvent, error) {
	return a.events, a.err
}

var awsWords = regexp.MustCompile(`(?i)\baws\b|cloudtrail|\barn\b`)

// TestMCPScan_SaysWhoMadeTheDrift drives scan with a [providers] table whose
// key is not the provider's name, so the source is what decides.
func TestMCPScan_SaysWhoMadeTheDrift(t *testing.T) {
	found := []core.CloudTrailEvent{{EventID: "e-1", EventName: "TagResource", EventTime: time.Now().Add(time.Minute), ActorARN: "dana", Resources: []string{"made-id"}}}
	for _, tt := range []struct {
		name, provider string
		log            auditLog
		openErr        error
		result         string
		lag            time.Duration
		says           []string
		asked          string // the backend that was opened
		page           []string
		source         core.IntentSource // what keep records
	}{
		{"read, and holds it", "aws", auditLog{events: found}, nil, attributionFound, 0, []string{"does not say which"}, "hashicorp/aws", []string{"cloudtrail: TagResource by dana at"}, core.IntentSource{Kind: "cloudtrail"}},
		{"read, and holds nothing", "aws", auditLog{}, nil, attributionNothing, 0, []string{"AWS CloudTrail was read from", "holds nothing about this resource"}, "hashicorp/aws", []string{"Not known: the audit log was read, and has no event about this resource"}, core.IntentSource{Kind: "cloudtrail_unattributed", Reason: core.ReasonNoMatchingEvent}},
		{"read, and it may be too early", "google", auditLog{}, nil, attributionNothing, 100000 * time.Hour, []string{"the Google Cloud audit log was read from", "a later scan may find one"}, "hashicorp/google", []string{"has no event about this resource yet"}, core.IntentSource{Kind: "audit_unattributed", Reason: core.ReasonDeliveryWindow, Backend: "gcp_audit_logs"}},
		{"read fails", "aws", auditLog{err: errors.New("AccessDenied: no\n permission")}, nil, attributionNotRead, 0, []string{"could not be read, because", "AccessDenied: no permission", "not known whether it holds"}, "hashicorp/aws", []string{"Not known: the audit log could not be read"}, core.IntentSource{Kind: "cloudtrail_unattributed", Reason: core.ReasonNotRead}},
		{"no credentials", "azure", auditLog{}, errors.New("no login"), attributionNotRead, 0, []string{"the Azure activity log could not be read, because", "no login"}, "hashicorp/azurerm", []string{"Not known: the audit log could not be read"}, core.IntentSource{Kind: "audit_unattributed", Reason: core.ReasonNotRead, Backend: "azure_activity_log"}},
		{"not configured", "kubernetes", auditLog{}, errK8sAuditNotConfigured, attributionNotRead, 0, []string{"the Kubernetes audit log could not be read, because", "k8s_audit.cluster"}, "hashicorp/kubernetes", []string{"Not known: "}, core.IntentSource{Kind: "audit_unattributed", Reason: core.ReasonNotConfigured, Backend: "k8s_audit_logs"}},
		{"no log for it", "datadog", auditLog{}, nil, attributionNoAuditLog, 0, []string{"no audit log to read for provider ubiquex/datadog", "nothing was looked up"}, "", []string{"ubx has no audit log to read for this provider"}, core.IntentSource{Kind: "audit_unattributed", Reason: core.ReasonNoAuditLog}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &liveProviders{types: map[string][]string{"prod": {"fake_widget"}}, live: func(context.Context, string) (string, error) { return `{"id":"made-id","note":"changed"}`, nil }}
			root, _ := serveLive(t, l)
			recordSettings(t, core.Open(root), "payments", with(core.SettingsProvider{Kind: core.ProviderUbx, Name: "prod", Source: "ubiquex/" + tt.provider, Version: "1.0.0"}))
			adopt(t, root, paymentsAddr("fake_widget", "made"), `{"id":"made-id","note":"n"}`, `{"id":"made-id"}`)
			asked := ""
			orig := openAuditLog
			t.Cleanup(func() { openAuditLog = orig })
			openAuditLog = func(_ context.Context, source string, _ json.RawMessage, _ core.K8sAudit) (core.EventLookup, core.AttributionBackend, func() error, error) {
				asked = source
				return tt.log, core.AttributionBackend{DeliveryLag: tt.lag}, func() error { return nil }, tt.openErr
			}

			h := newChangeHarnessFor(t, root, "")
			out, text := scanCall(t, h.session, nil)
			a := out.Resources[0].Attribution
			if a == nil || a.Result != tt.result || asked != tt.asked {
				t.Fatalf("asked %q, want %q: %s", asked, tt.asked, text)
			}
			for _, want := range tt.says {
				if !strings.Contains(a.Detail, want) {
					t.Errorf("does not say %q: %s", want, a.Detail)
				}
			}
			if (a.AuditLog == "") != (tt.asked == "") || (len(a.Events) > 0) != (tt.result == attributionFound) {
				t.Errorf("audit log %q, events %+v", a.AuditLog, a.Events)
			}
			if tt.provider != "aws" && awsWords.MatchString(text) {
				t.Errorf("speaks of AWS for %s: %s", tt.provider, text)
			}
			if tt.result == attributionFound && (a.Events[0].Actor != "dana" || a.Events[0].Event != "TagResource") {
				t.Errorf("events: %+v", a.Events)
			}
			if strings.Contains(text, "not_logged") {
				t.Errorf("uses the recorded word: %s", text)
			}

			// What keep records about it is told apart in the same way.
			p, _, err := planReconcile(context.Background(), core.Open(root), inCall(t, h.served.byName["payments"]), nil, &planReconcileInput{Address: "payments.fake_widget.made", Action: core.ReconcileKeep}, "keep it")
			if err != nil {
				t.Fatal(err)
			}
			page, err := core.RenderProposal(p)
			if err != nil {
				t.Fatal(err)
			}
			saysAll(t, "the page", string(page), append([]string{"== WHO CHANGED IT =="}, tt.page...))
			if tt.provider != "aws" && awsWords.Match(page) {
				t.Errorf("the page speaks of AWS for %s:\n%s", tt.provider, page)
			}
			if err := core.Validate(p); err != nil {
				t.Error(err)
			}
			if got := p.Intent.Sources; len(got) != 1 || got[0].Kind != tt.source.Kind || got[0].Reason != tt.source.Reason || got[0].Backend != tt.source.Backend {
				t.Errorf("it records %+v, want %+v", got, tt.source)
			}
			accepted, err := acceptAfter(t, core.Open(root), p)
			if err != nil {
				t.Fatal(err)
			}
			w := h.why(t, obj{"subject": accepted.ID})
			if a := w.Records[0].Attribution; a == nil || a.UnattributedReason != tt.source.Reason || tt.source.Reason != "" && w.Words[tt.source.Reason] == "" {
				t.Errorf("why: %+v %v", a, w.Words)
			}
		})
	}
}

// TestMCPScan_RealLogWithoutCredentials: the real CloudTrail client, with
// nothing to sign in with, says that it was not read, and why.
func TestMCPScan_RealLogWithoutCredentials(t *testing.T) {
	l := &liveProviders{types: map[string][]string{"aws": {"fake_widget"}}, live: func(context.Context, string) (string, error) { return `{"id":"made-id","note":"changed"}`, nil }}
	root, session := serveLive(t, l)
	adopt(t, root, paymentsAddr("fake_widget", "made"), `{"id":"made-id","note":"n"}`, `{"id":"made-id"}`)
	out, text := scanCall(t, session, nil)
	if a := out.Resources[0].Attribution; a == nil || a.Result != attributionNotRead || !strings.Contains(a.Detail, "AWS CloudTrail could not be read, because the lookup failed: ") {
		t.Errorf("attribution: %s", text)
	}
}
