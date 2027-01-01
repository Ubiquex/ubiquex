package cli

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-426: what only a server sets is no drift.

func hook(active bool) obj {
	return obj{"name": "b", "active": active, "events": []any{"push"}, "config": obj{"url": "https://example.test/b"}}
}

// eitherKind runs test with the fake as one of ubx's own providers and as one of
// Terraform's.
func eitherKind(t *testing.T, typ string, test func(t *testing.T, c cloud)) {
	for name, stack := range map[string]func(*testing.T, string) cloud{
		"ubx's own":   func(t *testing.T, typ string) cloud { return ownCloudStack(t, typ, "") },
		"Terraform's": cloudStack,
	} {
		t.Run(name, func(t *testing.T) { test(t, stack(t, typ)) })
	}
}

func paths(diff []scanServedChange) (out []string) {
	for _, d := range diff {
		out = append(out, d.Path)
	}
	return out
}

// TestServerSet_IsNoDrift: a scan is clean and names them, and there is nothing to
// keep or to undo. A modify and a destroy that were planned before go through.
func TestServerSet_IsNoDrift(t *testing.T) {
	eitherKind(t, "fake_webhook", func(t *testing.T, c cloud) {
		c.create(t, hook(true))
		n := 0
		moves := func() {
			n++
			c.setHeld(t, "updated_at", "2027-02-01T00:00:0"+string(rune('0'+n))+"Z")
			c.setHeld(t, "last_response.status", "answered "+string(rune('0'+n)))
		}
		moves()
		set := []string{"last_response.status", "updated_at"}
		if got := c.scanB(t); got.Status != scanClean || !slices.Equal(got.ServerSet, set) || len(got.Diff)+len(got.MadeAnew) > 0 || got.Attribution != nil {
			t.Errorf("a scan says %s", jsonOf(t, got))
		}
		for _, args := range [][]string{{"scan"}, {"scan", "--type", c.typ, "--name", "b"}, {"scan", "--propose", "both"}, {"scan", "--type", c.typ, "--name", "b", "--propose", "both"}} {
			out, err := runUbx(t, nil, append(args, "--ledger", c.root, "--no-attribution")...)
			if err != nil {
				t.Errorf("ubx %q: %v", args, err)
			}
			saysAll(t, strings.Join(args, " "), out, []string{"no drift", "set by the provider: " + c.addr + ": last_response.status, updated_at"})
		}
		for _, action := range []string{core.ReconcileKeep, core.ReconcileUndo} {
			if out := toolTextContent(t, callTool(t, c.session, "plan", obj{"stack": "payments", "summary": "settle it", "reconcile": obj{"address": c.addr, "action": action}})); !strings.Contains(out, "nothing to keep or to undo") || !strings.Contains(out, "updated_at") {
				t.Errorf("plan to %s: %s", action, out)
			}
		}

		p, _ := c.modify(t, hook(false))
		moves()
		c.applied(t, p)
		destroy := c.plan(t, obj{"intent": obj{"summary": "destroy it"}, "destroys": []any{c.addr}})
		moves()
		c.applied(t, destroy)
		if _, err := os.Stat(c.file()); !os.IsNotExist(err) {
			t.Errorf("it is still there: %v", err)
		}
	})
}

// TestServerSet_BesideDrift: the diff has only what a person can set, and so has
// what is planned to settle it. That plan holds when the rest changes again.
func TestServerSet_BesideDrift(t *testing.T) {
	for _, action := range []string{core.ReconcileKeep, core.ReconcileUndo} {
		t.Run(action, func(t *testing.T) {
			eitherKind(t, "fake_webhook", func(t *testing.T, c cloud) {
				c.create(t, hook(true))
				c.setHeld(t, "active", false)
				c.setHeld(t, "updated_at", "2027-02-01T00:00:01Z")
				if got := c.scanB(t); got.Status != scanDrifted || !slices.Equal(paths(got.Diff), []string{"active"}) || !slices.Equal(got.ServerSet, []string{"updated_at"}) {
					t.Fatalf("a scan says %s", jsonOf(t, got))
				}
				var p planJSON
				callToolJSON(t, c.session, "plan", obj{"stack": "payments", "summary": "settle it", "reconcile": obj{"address": c.addr, "action": action}}, &p)
				mod := c.planned(t, p)
				if len(mod.Before) != 1 || len(mod.After) != 1 || mod.After["active"] == nil {
					t.Errorf("the plan changes %s", jsonOf(t, mod))
				}
				c.setHeld(t, "updated_at", "2027-02-01T00:00:02Z")
				c.approveAll(t, p)
				if action == core.ReconcileUndo {
					c.setHeld(t, "updated_at", "2027-02-01T00:00:03Z")
					if out := c.apply(t, p.ProposalHash); out.Outcome != outcomeApplied {
						t.Fatalf("%+v", out.ApplyRecord)
					}
				}
				if got := c.scanB(t); got.Status != scanClean {
					t.Errorf("after that a scan says %s", jsonOf(t, got))
				}
				if got := at(t, c.held(t), "active"); got != map[string]string{core.ReconcileKeep: "false", core.ReconcileUndo: "true"}[action] {
					t.Errorf("active is %s", got)
				}
			})
		})
	}
}

// TestMadeAnew: a thing that was deleted and made again under the same name is
// drifted, the scan says so, and nothing that was planned for the other one touches
// it. After a person has approved a keep it can go.
func TestMadeAnew(t *testing.T) {
	for typ, c := range map[string]struct {
		config, other obj
		at            string // what says so
		is            string // another value of it
		more          string // another attribute that only the provider sets
	}{
		"fake_deployment": {config: deployment("b", 1), other: deployment("b", 2), at: "metadata.uid", is: "uid-another", more: "metadata.resourceVersion"},
		"fake_webhook":    {config: hook(true), other: hook(false), at: "created_at", is: "2027-03-01T00:00:00Z", more: "updated_at"},
	} {
		t.Run(typ, func(t *testing.T) {
			eitherKind(t, typ, func(t *testing.T, s cloud) {
				s.create(t, c.config)
				modify, _ := s.modify(t, c.other)
				s.approveAll(t, modify)
				s.setHeld(t, c.at, c.is)
				s.setHeld(t, c.more, "another too")
				held := jsonOf(t, s.held(t))
				untouched := func(what string) {
					t.Helper()
					if got := jsonOf(t, s.held(t)); got != held {
						t.Errorf("%s left %s, and it was %s", what, got, held)
					}
				}
				if out := s.apply(t, modify.ProposalHash); out.Outcome == outcomeApplied || !strings.Contains(jsonOf(t, out), "another value for "+c.at) {
					t.Errorf("the modify: %s", jsonOf(t, out))
				}
				untouched("the modify")

				got := s.scanB(t)
				if got.Status != scanDrifted || !slices.Equal(got.MadeAnew, []string{c.at}) || !slices.Contains(paths(got.Diff), c.at) || !slices.Contains(paths(got.Diff), c.more) || len(got.ServerSet) > 0 {
					t.Errorf("a scan says %s", jsonOf(t, got))
				}
				out, err := runUbx(t, nil, "scan", "--ledger", s.root, "--no-attribution")
				if exitCode(err) != 1 {
					t.Errorf("ubx scan: %v", err)
				}
				saysAll(t, "ubx scan", out, []string{"made under the same name", c.at})

				remove := obj{"intent": obj{"summary": "destroy it"}, "destroys": []any{s.addr}}
				p := s.plan(t, remove)
				s.approveAll(t, p)
				if out := s.apply(t, p.ProposalHash); out.Outcome == outcomeApplied || !strings.Contains(jsonOf(t, out), "By its "+c.at+" this is another one") {
					t.Errorf("the destroy: %s", jsonOf(t, out))
				}
				untouched("the destroy")

				var keep planJSON
				callToolJSON(t, s.session, "plan", obj{"stack": "payments", "summary": "take the new one", "reconcile": obj{"address": s.addr, "action": "keep"}}, &keep)
				if !strings.Contains(keep.Next, "made under the same name") || !strings.Contains(keep.Render, c.is) {
					t.Errorf("the plan to keep it says %s\n%s", keep.Next, keep.Render)
				}
				s.approveAll(t, keep)
				if got := s.scanB(t); got.Status != scanClean {
					t.Errorf("after the keep: %s", jsonOf(t, got))
				}
				s.applied(t, s.plan(t, remove))
			})
		})
	}
}

// TestMadeAnew_TheSameAgain: between the plan to keep it and the approval there can
// come yet another one.
func TestMadeAnew_TheSameAgain(t *testing.T) {
	c := ownCloudStack(t, "fake_deployment", "")
	c.create(t, deployment("b", 1))
	c.setHeld(t, "metadata.uid", "uid-two")
	var keep planJSON
	callToolJSON(t, c.session, "plan", obj{"stack": "payments", "summary": "take the new one", "reconcile": obj{"address": c.addr, "action": "keep"}}, &keep)
	c.setHeld(t, "metadata.uid", "uid-three")
	p := c.waiting(t, "payments", keep.ProposalHash)
	var was json.RawMessage
	if p != nil {
		was = p.Delta.Modifies[0].After["metadata.uid"]
	}
	if string(was) != `"uid-two"` {
		t.Errorf("the plan keeps %s", was)
	}
	_, err := acceptRechecked(t.Context(), core.Open(c.root), configOf(t, core.Open(c.root)), p)
	if err == nil || !strings.Contains(err.Error(), "metadata.uid") {
		t.Errorf("it is approved: %v", err)
	}
}

// TestMadeAnew_NothingTells: where the ID is the name and there is no time of its
// creation, another thing looks like the one before.
func TestMadeAnew_NothingTells(t *testing.T) {
	c := ownCloudStack(t, "fake_network", "")
	c.create(t, obj{"name": "b"})
	c.setHeld(t, "etag", "W/other")
	if got := c.scanB(t); got.Status != scanClean || len(got.MadeAnew) > 0 || !slices.Equal(got.ServerSet, []string{"etag"}) {
		t.Errorf("a scan says %s", jsonOf(t, got))
	}
}

// TestScan_GoneIsNotFound: what is gone is not found for every way to scan it, as it
// is for the scan tool.
func TestScan_GoneIsNotFound(t *testing.T) {
	c := ownCloudStack(t, "fake_deployment", byPath)
	c.create(t, deployment("b", 1))
	scan := func(args ...string) string {
		t.Helper()
		out, err := runUbx(t, nil, append(append([]string{"scan"}, args...), "--ledger", c.root, "--no-attribution")...)
		if exitCode(err) != 2 {
			t.Errorf("ubx scan %q: %v", args, err)
		}
		return out + errText(err)
	}
	const nobody = `{"metadata":{"name":"nobody","namespace":"default"}}`
	for _, args := range [][]string{{"--name", "x", "--lookup", nobody}, {"--name", "x", "--lookup", nobody, "--propose", "adopt"}, {"--name", "b", "--lookup", nobody, "--propose", "both"}} {
		if said := scan(append([]string{"--type", c.typ}, args...)...); !strings.Contains(said, "not found: the provider finds nothing there") || strings.Contains(said, "unreadable") {
			t.Errorf("ubx scan %q says %s", args, said)
		}
	}
	// A lookup that lacks something can't say that.
	if said := scan("--type", c.typ, "--name", "x", "--lookup", `{"metadata":{"name":"nobody"}}`); !strings.Contains(said, "unreadable") || strings.Contains(said, "not found") {
		t.Errorf("without the namespace: %s", said)
	}

	// Terraform's providers return nothing for it, which says enough with the lookup of
	// the ledger.
	gone := func(name string, c cloud) {
		t.Helper()
		if err := os.Remove(c.file()); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"--propose", "both"}, {"--type", c.typ, "--name", "b", "--propose", "adopt"}} {
			out, err := runUbx(t, nil, append(append([]string{"scan"}, args...), "--ledger", c.root, "--no-attribution")...)
			said := out + errText(err)
			if exitCode(err) != 2 || !strings.Contains(said, "not found: ") || !strings.Contains(said, "the resource no longer exists") || strings.Contains(said, "unreadable") {
				t.Errorf("%s, ubx scan %q: %v\n%s", name, args, err, said)
			}
			if args[0] == "--propose" {
				saysAll(t, "the count", said, []string{"1 resource(s) scanned, 0 drifted, 0 proposal(s) saved, 1 not found"})
			}
		}
	}
	gone("ubx's own", c)
	c = cloudStack(t, "fake_deployment")
	c.create(t, deployment("b", 1))
	gone("Terraform's", c)
}
