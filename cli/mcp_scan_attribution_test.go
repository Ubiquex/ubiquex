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
	}{
		{"read, and holds it", "aws", auditLog{events: found}, nil, attributionFound, 0, []string{"does not say which"}, "hashicorp/aws"},
		{"read, and holds nothing", "aws", auditLog{}, nil, attributionNothing, 0, []string{"AWS CloudTrail was read from", "holds nothing about this resource"}, "hashicorp/aws"},
		{"read, and it may be too early", "google", auditLog{}, nil, attributionNothing, 100000 * time.Hour, []string{"the Google Cloud audit log was read from", "a later scan may find one"}, "hashicorp/google"},
		{"read fails", "aws", auditLog{err: errors.New("AccessDenied: no\n permission")}, nil, attributionNotRead, 0, []string{"could not be read, because", "AccessDenied: no permission", "not known whether it holds"}, "hashicorp/aws"},
		{"no credentials", "azure", auditLog{}, errors.New("no login"), attributionNotRead, 0, []string{"the Azure activity log could not be read, because", "no login"}, "hashicorp/azurerm"},
		{"not configured", "kubernetes", auditLog{}, errK8sAuditNotConfigured, attributionNotRead, 0, []string{"the Kubernetes audit log could not be read, because", "[k8s_audit] cluster"}, "hashicorp/kubernetes"},
		{"no log for it", "datadog", auditLog{}, nil, attributionNoAuditLog, 0, []string{"no audit log to read for provider ubiquex/datadog", "nothing was looked up"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &liveProviders{types: map[string][]string{"prod": {"fake_widget"}}, live: func(context.Context, string) (string, error) { return `{"id":"made-id","note":"changed"}`, nil }}
			root, _ := serveLive(t, l)
			writeConfig(t, root, "stack = \"payments\"\n\n[providers.prod]\nsource = \"ubiquex/"+tt.provider+"\"\n")
			adopt(t, root, paymentsAddr("fake_widget", "made"), `{"id":"made-id","note":"n"}`, `{"id":"made-id"}`)
			asked := ""
			orig := openAuditLog
			t.Cleanup(func() { openAuditLog = orig })
			openAuditLog = func(_ context.Context, source string, _ json.RawMessage, _ K8sAuditConfig) (core.EventLookup, core.AttributionBackend, func() error, error) {
				asked = source
				return tt.log, core.AttributionBackend{DeliveryLag: tt.lag}, func() error { return nil }, tt.openErr
			}

			out, text := scanCall(t, connectMCPTestClientServing(t, root), nil)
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
