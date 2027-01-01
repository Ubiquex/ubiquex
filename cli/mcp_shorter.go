package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/ubiquex/ubiquex/core"
)

// What each tool leaves out first when its answer is too long (addTool). Each says
// what is missing and how to get it.

// fitCount is how many of sizes fit in room, from the first one on.
func fitCount(sizes []int, room int) int {
	for i, s := range sizes {
		if room -= s; room < 0 {
			return i
		}
	}
	return len(sizes)
}

// jsonSizes is how long each of in is as JSON, with a comma.
func jsonSizes[T any](in []T) []int {
	out := make([]int, len(in))
	for i, v := range in {
		b, _ := json.Marshal(v) // fitAnswer has marshalled all of them
		out[i] = len(b) + 1
	}
	return out
}

func jsonSize(v any) int { return jsonSizes([]any{v})[0] }

// cutFirst: with an address, the state is what was asked for.
func (s stateJSON) cutFirst() []string {
	if s.Address == "" {
		return nil
	}
	return []string{"resources"}
}

// planPartsLen is what the lists beside render can take of an answer without it.
const planPartsLen = 8_000

// shorter is without render, of which there is all or nothing.
func (p planJSON) shorter() any {
	size := len(p.Render)
	p.Render, p.Next = "", shortText(p.Next, maxNext)
	for _, t := range p.sets {
		p.Resources = append(p.Resources, t.op+" "+t.addr.String())
	}
	all := len(p.Resources)
	p.Resources = p.Resources[:fitCount(jsonSizes(p.Resources), planPartsLen)]
	p.RenderOmitted = fmt.Sprintf("render has %d bytes, which is too long for an answer, and no part of it is here. The page at approval_url has all of it, and the human has to read it there. "+
		"resources has %d of the %d that the plan changes. Tell the human that you have not seen what the page shows.", size, len(p.Resources), all)
	if n := fitCount(jsonSizes(p.UnappliedChanges), planPartsLen/2); n < len(p.UnappliedChanges) {
		p.UnappliedOmitted, p.UnappliedChanges = len(p.UnappliedChanges)-n, p.UnappliedChanges[:n]
	}
	return p
}

func (p planJSON) rest() string { return "The page at approval_url has the plan." }

// shorter is without what state has, and then without the resources of which there
// is nothing to say but that they were applied.
func (out applyJSON) shorter() any {
	left := 0
	out.Note = shortText(out.Note, maxNext)
	each := func(rec *core.ApplyRecord, keep func(*core.ResourceApply) bool) *core.ApplyRecord {
		if rec == nil {
			return nil
		}
		short := *rec
		short.Resources = nil
		for _, ra := range rec.Resources {
			if !keep(ra) {
				left++
				continue
			}
			ra := *ra
			ra.ProviderResult = nil
			short.Resources = append(short.Resources, &ra)
		}
		return &short
	}
	all := func(keep func(*core.ResourceApply) bool) applyJSON {
		short := out
		short.ApplyRecord = each(out.ApplyRecord, keep)
		short.Applies = nil
		for _, rec := range out.Applies {
			short.Applies = append(short.Applies, each(rec, keep))
		}
		return short
	}
	const says = "This answer was too long, so provider_result is left out everywhere: state has it. "
	short := all(func(*core.ResourceApply) bool { return true })
	short.Shortened = says
	if jsonSize(short) <= maxAnswer {
		return short
	}
	short = all(func(ra *core.ResourceApply) bool {
		state, _ := ra.LastState()
		return state != core.ResourceApplied || len(ra.Errors)+len(ra.NotKnown)+len(ra.SentAgainUnchanged) > 0 || ra.StateMissing != ""
	})
	short.Shortened = says + fmt.Sprintf("%d entries of resources that were applied, with nothing else to say about them, are left out too. ", left) + out.rest()
	return short
}

func (out applyJSON) rest() string {
	return "For all that is recorded about one resource, call why with this proposal_hash as subject and with its address."
}

// shorter has fewer entries, and fewer resources in them. The page of history
// that comes next begins where this one ends, whatever the limit was.
func (h *historyJSON) shorter() any {
	short := *h
	short.Entries = slices.Clone(h.Entries)
	sizes := make([]int, len(h.Entries))
	for i, e := range h.Entries {
		e.Resources = nil
		sizes[i] = jsonSize(e)
	}
	// Two thirds are for what says what happened, and the rest for the resources.
	n := max(1, fitCount(sizes, maxAnswer*2/3))
	room := maxAnswer - 3_000 // words, and what is around the entries
	for _, s := range sizes[:n] {
		room -= s
	}
	short.Entries = short.Entries[:n]
	omitted := false
	for i := range short.Entries {
		e := &short.Entries[i]
		each := jsonSizes(e.Resources)
		k := fitCount(each, room)
		for _, s := range each[:k] {
			room -= s
		}
		e.ResourcesOmitted += len(e.Resources) - k
		e.Resources = e.Resources[:k]
		omitted = omitted || e.ResourcesOmitted > 0
	}
	if n < len(h.Entries) {
		short.Truncated = true
		short.Shortened = fmt.Sprintf("Only %d of the %d entries of this page fit. For the older ones call again with before set to the id of the last one. ", n, len(h.Entries))
	}
	if omitted {
		short.Shortened += "Where resources_omitted is, call why with the id of the entry for what became of each resource."
	}
	return &short
}

func (h *historyJSON) rest() string { return "Call why with the id of the entry for the rest." }

// shorter gives less room to the steps and the values, which a call for one
// resource of one proposal gives in full.
func (out *whyServedJSON) shorter() any {
	if out.oneResource {
		return out
	}
	short := *out
	short.Records = slices.Clone(out.Records)
	for i := range short.Records {
		rec := &short.Records[i]
		rec.Changes = slices.Clone(rec.Changes)
		if rec.Applied != nil {
			applied := *rec.Applied
			rec.Applied = &applied
		}
	}
	if limitSteps(short.Records, whyMaxStepBytes/4) != nil || limitValues(short.Records, whyMaxValueBytes/4) != nil {
		return out
	}
	return &short
}

// scanShortJSON is a scan of a whole stack that didn't fit.
type scanShortJSON struct {
	Format          int               `json:"format"`
	Shortened       string            `json:"shortened"`
	Stack           string            `json:"stack"`
	Summary         scanServedSummary `json:"summary"`
	Resources       []json.RawMessage `json:"resources"`
	RecordedInClear []clearJSON       `json:"recorded_in_clear,omitempty"`
}

// scanLeast is the least that a resource gets in the answer to a scan of a stack.
const scanLeast = 700

// shorter is what a scan of a whole stack found, without what is as the ledger has
// it.
func (out *scanServedJSON) shorter() any {
	if !out.whole {
		return out
	}
	short := scanShortJSON{Format: out.Format, Stack: out.Stack, Summary: out.Summary, Shortened: "This answer was too long. "}
	var tell []scanServedResource
	set := 0
	for _, r := range out.Resources {
		if r.Status != scanClean || len(r.NotKnown) > 0 || r.RecordedVersion != "" {
			tell = append(tell, r)
		} else if len(r.ServerSet) > 0 {
			set++
		}
	}
	if clean := len(out.Resources) - len(tell); clean > 0 {
		short.Shortened += fmt.Sprintf("%d resources that came back clean, with nothing else to say about them, are not listed. ", clean)
	}
	if set > 0 {
		short.Shortened += fmt.Sprintf("%d of those have a server_set. ", set)
	}
	n := fitCount(jsonSizes(out.RecordedInClear), maxAnswer/5)
	short.RecordedInClear = out.RecordedInClear[:n]
	if n < len(out.RecordedInClear) {
		short.Shortened += fmt.Sprintf("recorded_in_clear has %d of %d. A person sees all of them with `ubx scan`. ", n, len(out.RecordedInClear))
	}

	room := maxAnswer - 2_000 - jsonSize(short.RecordedInClear)
	sizes := jsonSizes(tell)
	share, _ := shareOf(sizes, room, scanLeast)
	share = max(share, scanLeast)
	cut := false
	for i, r := range tell {
		b, _ := json.Marshal(r) // as in jsonSizes
		if len(b) > share {
			b, cut = cutter{}.cut(b, "", "", share), true
		}
		short.Resources = append(short.Resources, b)
		sizes[i] = len(b) + 1
	}
	n = fitCount(sizes, room)
	if len(tell) > 0 {
		n = max(n, 1)
	}
	if n < len(tell) {
		missing := map[string]int{}
		for _, r := range tell[n:] {
			missing[r.Status]++
		}
		each := ""
		for _, status := range slices.Sorted(maps.Keys(missing)) {
			each += fmt.Sprintf("%d %s, ", missing[status], status)
		}
		short.Resources = short.Resources[:n]
		short.Shortened += fmt.Sprintf("%d more that are not simply clean did not fit: %sall behind %s. Call scan with that address as after to read only what comes behind it. ", len(tell)-n, each, tell[n-1].Address)
	}
	if cut {
		short.Shortened += omittedKey + " stands wherever a value is left out, with how much it is. " + short.rest()
	}
	return short
}

func (scanShortJSON) rest() string { return "Scan an address alone to get all of it." }
