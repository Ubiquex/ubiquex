package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ubiquex/ubiquex/core"
)

// A `ubx scan` that only looks (UBI-375): one without --propose, of what the
// ledger holds. It is the scan tool's own comparison and report, and it saves
// no plan. The one thing it can write is .ubx/sensitive.json, the names of
// attributes whose values the ledger's files hold in clear
// (core.Ledger.LearnSensitive).

type scanLook struct {
	stack          string
	cfg            *Config // with the provider that the flags name
	providerConfig string
	timeout        time.Duration
	noAttribution  bool
	json           bool

	one    core.Address // the zero value for the whole stack
	lookup json.RawMessage
}

// scanAdopts reports whether a scan of the one resource at addr, without
// --propose, is about a resource that the ledger doesn't hold and that --lookup
// says how to find. Then its purpose is a proposal to adopt it.
func scanAdopts(ledger *core.Ledger, addr core.Address, lookupGiven bool) (bool, error) {
	if !lookupGiven {
		return false, nil
	}
	fleet, err := ledger.Fleet(addr.Stack)
	if err != nil {
		return false, err
	}
	for _, e := range fleet {
		if e.Address == addr {
			return false, nil
		}
	}
	return true, nil
}

func (l scanLook) what() string {
	if l.one != (core.Address{}) {
		return "scan " + l.one.String()
	}
	return "scan --stack " + l.stack
}

// reasonFor is r's reason without the address in front of it, for a line that
// has it already.
func reasonFor(r scanServedResource) string {
	return strings.TrimPrefix(r.Reason, "scan "+r.Address+": ")
}

func (l scanLook) run(cmd *cobra.Command, st *styler, opened *core.Ledger) error {
	report, unsalted, err := l.report(cmd.Context(), opened.Operation())
	if err != nil {
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("%s: %w", l.what(), err)}
	}
	warnRecordedInClear(cmd.ErrOrStderr(), opened)
	if unsalted {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: this ledger's salt is not here, so ubx can't tell whether a sensitive attribute changed. "+
			"The salt is .ubx/salt, which is not in version control. Copy it from the checkout that the stack is applied from")
	}
	out := cmd.OutOrStdout()
	if l.json {
		if err := writeJSON(out, report); err != nil {
			return &ExitCodeError{Code: 2, Err: fmt.Errorf("%s: %w", l.what(), err)}
		}
	} else {
		l.render(out, st, report)
	}

	s := report.Summary
	switch unread := s.NotFound + s.Unreadable; {
	case unread > 0:
		return &ExitCodeError{Code: 2, Err: fmt.Errorf("%s: %d resource(s) not found or unreadable (see above)", l.what(), unread)}
	case s.Drifted > 0:
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("%s: %d resource(s) drifted (see above)", l.what(), s.Drifted)}
	case s.Unmanaged > 0:
		return &ExitCodeError{Code: 1, Err: fmt.Errorf("%s: something is there that the ledger doesn't hold (see above)", l.what())}
	}
	return nil
}

// report is what the scan tool answers for the same resources. unsalted is
// that a sensitive attribute couldn't be compared, for want of the salt.
func (l scanLook) report(ctx context.Context, ledger *core.Ledger) (report *scanServedJSON, unsalted bool, err error) {
	fleet, err := ledger.Fleet(l.stack)
	if err != nil {
		return nil, false, err
	}
	report = &scanServedJSON{Format: jsonFormatVersion, Stack: l.stack, Resources: []scanServedResource{}}
	targets, known, err := l.targets(ledger, fleet)
	if err != nil {
		return nil, false, err
	}
	if len(targets) == 0 {
		return report, false, nil
	}

	salt, salted, err := ledger.SaltToLook()
	if err != nil {
		return nil, false, err
	}
	if !hasProviderTable(l.cfg) {
		if err := validateProviderSelection(l.cfg.Provider.Path, l.cfg.Provider.Source, l.cfg.Provider.Version); err != nil {
			return nil, false, err
		}
	}
	limited, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	readers, err := newStackReaders(l.cfg, salt)
	if err != nil {
		return nil, false, err
	}
	defer readers.Close()
	readers.noSalt = !salted
	if readers.pool == nil {
		readers.singleConfig = json.RawMessage(l.providerConfig)
		if err := readers.launchSingle(limited); err != nil {
			return nil, false, err
		}
	}
	scan := stackScan{ledger: ledger, readers: readers, cfg: l.cfg, fleet: fleet, limit: l.timeout, attribute: !l.noAttribution,
		tooLate: "Give it more with --timeout"}
	if err := scan.run(ctx, targets, report); err != nil {
		return nil, false, err
	}
	if !known {
		return nil, false, l.notHeld(report.Resources[0])
	}
	for _, r := range report.Resources {
		unsalted = unsalted || len(r.unsalted) > 0
	}
	return report, unsalted, nil
}

// targets is what to read. known is false for a resource that the ledger has
// never held.
func (l scanLook) targets(ledger *core.Ledger, fleet []core.FleetEntry) (targets []scanTarget, known bool, err error) {
	if l.one != (core.Address{}) {
		addresses, err := ledger.Addresses(l.stack, true)
		if err != nil {
			return nil, false, err
		}
		for _, a := range addresses {
			known = known || a.Address == l.one
		}
		if !known {
			// Asked for with nothing to find it by, so that the provider
			// says what it would need.
			return []scanTarget{{addr: l.one, lookup: json.RawMessage("{}")}}, false, nil
		}
	}
	targets, err = scanTargets(ledger, fleet, l.one, nil)
	if err != nil {
		return nil, false, err
	}
	if l.lookup != nil {
		for i := range targets {
			targets[i].lookup, targets[i].recorded = l.lookup, false
		}
	}
	return targets, true, nil
}

func (l scanLook) notHeld(r scanServedResource) error {
	const adopt = "To adopt one that is at the provider, say with --lookup how to find it, and ubx makes a proposal"
	if r.Status == scanUnreadable {
		return fmt.Errorf("the ledger holds no such resource. %s. Without it: %s", adopt, reasonFor(r))
	}
	return errors.New("the ledger holds no such resource. " + adopt)
}

func (l scanLook) render(out io.Writer, st *styler, report *scanServedJSON) {
	if len(report.Resources) == 0 {
		noteNothingToScan(out, l.stack)
		return
	}
	for _, r := range report.Resources {
		addr, _ := core.ParseAddress(r.Address)
		next := fmt.Sprintf("ubx scan --stack %s --type %s --name %s --propose adopt", addr.Stack, addr.Type, addr.Name)
		var gone []string
		for _, p := range r.NotKnown {
			if !slices.Contains(r.unsalted, p) {
				gone = append(gone, p)
			}
		}
		noteNotKnown(out, addr, gone)
		if len(r.unsalted) > 0 {
			fmt.Fprintf(out, "not known: %s: %s -- the ledger's salt is not here\n", addr, strings.Join(r.unsalted, ", "))
		}
		switch r.Status {
		case scanDrifted:
			fmt.Fprintf(out, "%s %s\n", st.Yellow("drifted:"), addr)
			for _, d := range r.Diff {
				fmt.Fprintf(out, "    %s %s: %s -> %s\n", st.Yellow("~"), d.Path, rawOrAbsent(d.Before), rawOrAbsent(d.After))
			}
			if r.ReadVersion != "" {
				fmt.Fprintf(out, "    read through version %s of the provider. The ledger recorded %s, and the difference can come from that\n", r.ReadVersion, r.RecordedVersion)
			}
			if line := lookedForWho(st, r.Attribution); line != "" {
				fmt.Fprintf(out, "    %s\n", line)
			}
			fmt.Fprintf(out, "    next: %s  (the ledger records what is there now. With revert in place of adopt, what the ledger has is put back)\n", next)
		case scanUnmanaged:
			fmt.Fprintf(out, "%s %s: the ledger records it as destroyed, and something is there\n", st.Yellow("not managed:"), addr)
			if len(r.ManagedAs) > 0 {
				fmt.Fprintf(out, "    the stack manages it as %s\n", strings.Join(r.ManagedAs, ", "))
			} else {
				fmt.Fprintf(out, "    next: %s, to have the ledger hold it again\n", next)
			}
		case scanNotFound:
			fmt.Fprintf(out, "%s %s: %s\n", st.Red("not found:"), addr, reasonFor(r))
		case scanUnreadable:
			fmt.Fprintf(out, "%s %s: %s\n", st.Red("unreadable:"), addr, reasonFor(r))
		}
	}

	s := report.Summary
	if l.one == (core.Address{}) {
		fmt.Fprintln(out)
	}
	if s.Clean == s.Total {
		if l.one != (core.Address{}) {
			fmt.Fprintln(out, st.GreenBold(fmt.Sprintf("no drift: %s matches the ledger", l.one)))
		} else {
			fmt.Fprintln(out, st.GreenBold(fmt.Sprintf("no drift: all %d resource(s) in stack %s match the ledger", s.Total, l.stack)))
		}
		return
	}
	if l.one != (core.Address{}) {
		return
	}
	counts := fmt.Sprintf("%d resource(s) scanned, %s", s.Total, st.Yellow(fmt.Sprintf("%d drifted", s.Drifted)))
	if s.NotFound > 0 {
		counts += ", " + st.Red(fmt.Sprintf("%d not found", s.NotFound))
	}
	if s.Unreadable > 0 {
		counts += ", " + st.Red(fmt.Sprintf("%d unreadable", s.Unreadable))
	}
	fmt.Fprintln(out, st.forceBold(counts))
}

func noteNothingToScan(out io.Writer, stack string) {
	fmt.Fprintf(out, "0 resource(s) tracked for stack %s -- nothing to scan (create one first with ubx plan and ubx ship, or adopt one with ubx scan --type, --name and --lookup)\n", stack)
}

// lookedForWho is one line on who made a change, or why that isn't known.
func lookedForWho(st *styler, a *scanAttribution) string {
	switch {
	case a == nil:
		return ""
	case a.Result == attributionNoAuditLog:
		return st.Dim("attribution:") + " not known (ubx has no audit log to read for this provider)"
	case len(a.Events) == 0:
		return st.Dim("attribution:") + " " + a.Detail
	}
	e := a.Events[0]
	line := fmt.Sprintf("%s %s · %s · %s", st.Purple("who:"), e.Actor, e.Event, e.Time)
	if e.SourceIP != "" {
		line += " from " + e.SourceIP
	}
	if n := len(a.Events); n > 1 {
		line += fmt.Sprintf(" (the newest of %d events about it. --json gives them all)", n)
	}
	return line
}

// withoutFingerprints takes out of diff each attribute whose two sides differ
// in their fingerprints only, and names them. It is for a ledger whose salt is
// missing: the live side's was made with another one.
func withoutFingerprints(diff []scanServedChange) (rest []scanServedChange, unsalted []string) {
	for _, d := range diff {
		if d.Before != nil && d.After != nil && core.SameButFingerprints(d.Before, d.After) {
			unsalted = append(unsalted, d.Path)
			continue
		}
		rest = append(rest, d)
	}
	return rest, unsalted
}
