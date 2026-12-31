package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/ubiquex/ubiquex/core"
)

// parseDestroyBatch validates intent's own destroys[] list and returns it
// as (address-by-key, ordered keys) -- ubiquex-knowledge/docs/engine/resolver.md's own "Amendment
// (UBI-30): destroys" resolve-time validation, symmetric to op:"create"/
// op:"modify"'s own presence check but the opposite direction: every
// destroy target must already be present in FoldState (ErrDestroyTargetMissing
// otherwise), duplicates within destroys[] are rejected
// (ErrDuplicateDestroy), and an address appearing in both resources[] and
// destroys[] is rejected outright (ErrDestroyResourceConflict) -- creating/
// modifying and destroying the same address in one intent file is
// structurally contradictory, never something to silently prioritize one
// way or the other. Called before any resources[] value resolution, so its
// result (the destroy-target set) can be threaded into resolveValue/
// resolveRef to refuse a $ref into a resource this same proposal is
// removing (ErrRefToDestroyTarget).
func parseDestroyBatch(l *core.Ledger, stack string, destroys []string, resourceBatch map[string]*batchEntry) (byKey map[string]core.Address, order []string, err error) {
	if len(destroys) == 0 {
		return nil, nil, nil
	}
	byKey = make(map[string]core.Address, len(destroys))
	order = make([]string, 0, len(destroys))
	for _, s := range destroys {
		addr, ok := core.ParseAddress(s)
		if !ok {
			return nil, nil, fmt.Errorf("%w: %q is not a valid address", ErrRefNotFound, s)
		}
		if addr.Stack != stack {
			return nil, nil, fmt.Errorf("%w: %s targets stack %q, this document is stack %q -- a destroy can only target its own stack's resources", ErrDestroyOutsideStack, addr, addr.Stack, stack)
		}
		key := addr.String()
		if _, dup := byKey[key]; dup {
			return nil, nil, fmt.Errorf("%w: %s", ErrDuplicateDestroy, addr)
		}
		if _, conflict := resourceBatch[key]; conflict {
			return nil, nil, fmt.Errorf("%w: %s", ErrDestroyResourceConflict, addr)
		}
		_, found, ferr := l.FoldState(addr)
		if ferr != nil {
			return nil, nil, fmt.Errorf("resolve destroy %s: %w", addr, ferr)
		}
		if !found {
			return nil, nil, fmt.Errorf("%w: %s", ErrDestroyTargetMissing, addr)
		}
		byKey[key] = addr
		order = append(order, key)
	}
	return byKey, order, nil
}

// destroyAddrSet converts parseDestroyBatch's own byKey map into the plain
// membership set resolveValue/resolveRef need -- a separate, smaller type
// than map[string]core.Address purely so refs.go doesn't need to import
// anything beyond "is this address being destroyed," not what it equals.
func destroyAddrSet(byKey map[string]core.Address) map[string]bool {
	if len(byKey) == 0 {
		return nil
	}
	set := make(map[string]bool, len(byKey))
	for k := range byKey {
		set[k] = true
	}
	return set
}

// resolveDestroys finishes ubiquex-knowledge/docs/engine/resolver.md's own "Amendment (UBI-30):
// destroys" resolution -- resolve-time orphan protection (intra-stack via
// what the ledger records about what refers to what, core.DependentsOf,
// cross-stack via the operator-supplied knownDependents) and building each
// DestroyEntry's own full folded state plus reversed depends_on. modifies are
// those of the same change: one that takes a reference to a target away goes
// before its destroy, and one that leaves it there is refused (UBI-361).
//
// providers is ubiquex-knowledge/docs/engine/resolver.md's own "Amendment (2026-07-18, UBI-43):
// multi-provider stacks" input, threaded through from resolveOnce: each
// destroy target's own provider is inferred fresh against the currently
// declared set (by its own Address.Type), never inherited from whichever
// provider originally created it -- trusting stale history over the stack's own
// current declaration would be exactly the silent-drift risk this project
// exists to catch. destroys[] entries carry no per-entry provider hint
// (ubiquex-knowledge/docs/engine/schema.md's own amendment scopes that escape hatch to
// resources[]) -- a genuinely ambiguous destroy target's type is a hard
// error, full stop.
func resolveDestroys(
	l *core.Ledger,
	byKey map[string]core.Address,
	order []string,
	resourceBatch map[string]*batchEntry,
	modifies []core.Modification,
	knownDependents []string,
	providers []DeclaredProvider,
) ([]core.DestroyEntry, []core.ResolutionInput, error) {
	chains := map[string][]*core.Proposal{}
	if len(order) == 0 {
		return nil, nil, nil
	}

	targets := make([]core.Address, 0, len(order))
	for _, key := range order {
		targets = append(targets, byKey[key])
	}
	dependents, err := l.DependentsOf(targets, modifies)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve destroys: %w", err)
	}
	modified := map[string]bool{}
	for _, m := range modifies {
		modified[m.Target.String()] = true
	}

	// dependsOn[key] is the reversed-edge set feeding DestroyEntry.DependsOn:
	// what has to be destroyed, or changed so that it lets go, before key is.
	dependsOn := make(map[string][]string, len(order))
	var loose [][2]string // a destroy, and one that only a depends_on puts before it
	for _, key := range order {
		for _, d := range dependents[key] {
			depender := d.Address.String()
			_, alsoDestroyed := byKey[depender]
			_, inBatch := resourceBatch[depender]
			switch {
			case alsoDestroyed && len(d.Paths) == 0:
				loose = append(loose, [2]string{key, depender})
			case alsoDestroyed:
				dependsOn[key] = append(dependsOn[key], depender)
			case modified[depender] && len(d.Kept) > 0:
				return nil, nil, fmt.Errorf("%w: %s is still referenced by %s at %s, which this change modifies and leaves as it is there",
					ErrDestroyOrphaned, key, depender, strings.Join(d.Kept, ", "))
			case modified[depender]:
				dependsOn[key] = append(dependsOn[key], depender)
			case inBatch && len(d.Paths) == 0:
				// A program that says all there is to say about it, and does
				// not name key any more. Nothing about it changes, so there is
				// nothing to wait for.
			case len(d.Paths) == 0:
				return nil, nil, fmt.Errorf("%w: %s is still referenced by %s, which this proposal does not also destroy or update. "+
					"The ledger says that it needs that one, and not for which attribute, as with a depends_on. If %s does not need it any more, name it as a modify in the same change, with the config it has",
					ErrDestroyOrphaned, key, depender, depender)
			default:
				return nil, nil, fmt.Errorf("%w: %s is still referenced by %s, which this proposal does not also destroy or update",
					ErrDestroyOrphaned, key, d)
			}
		}
	}
	// These only say what went first once. Where they would make a cycle with
	// what refers to what, they are left out.
	for _, e := range loose {
		if !reaches(dependsOn, e[1], e[0]) {
			dependsOn[e[0]] = append(dependsOn[e[0]], e[1])
		}
	}
	for _, key := range order {
		sort.Strings(dependsOn[key])
	}

	// topoSort's own DFS (shared with the creates-batch sort, graph.go)
	// unconditionally follows every edge edgesOf returns, including outside
	// nodes -- sound for creates, whose own edges are already restricted to
	// the batch (scanRefEdges' own doc comment), but not for destroys:
	// dependsOn[key] can legitimately name a same-batch MODIFY (the
	// "handled" case above), which isn't itself a destroy target and so
	// isn't in order/byKey at all. Restrict the ordering walk to
	// destroy-internal edges only -- the full dependsOn[key] (including any
	// non-destroy addresses) still ends up on the DestroyEntry itself,
	// below; only the topo-sort's own traversal needs the closed subset.
	topoOrder, err := topoSort(order, func(key string) []string {
		var withinBatch []string
		for _, dep := range dependsOn[key] {
			if _, ok := byKey[dep]; ok {
				withinBatch = append(withinBatch, dep)
			}
		}
		return withinBatch
	})
	if errors.Is(err, ErrCycleDetected) {
		return nil, nil, fmt.Errorf("%w%w", err, errDestroyCycle)
	}
	if err != nil {
		return nil, nil, err
	}

	entries := make([]core.DestroyEntry, 0, len(topoOrder))
	var inputs []core.ResolutionInput
	for _, key := range topoOrder {
		addr := byKey[key]
		state, _, ferr := l.FoldState(addr) // presence already confirmed, parseDestroyBatch
		if ferr != nil {
			return nil, nil, fmt.Errorf("resolve destroy %s: %w", addr, ferr)
		}
		missing, ferr := l.StateMissing(addr)
		if ferr != nil {
			return nil, nil, fmt.Errorf("resolve destroy %s: %w", addr, ferr)
		}
		prov, perr := InferProvider(providers, addr.Type, nil) // no per-entry hint for destroys -- ubiquex-knowledge/docs/engine/schema.md's own amendment
		if perr != nil {
			return nil, nil, perr
		}
		if err := keepsProvider(l, providers, addr, prov); err != nil {
			return nil, nil, err
		}
		// A destroy has no intent to copy provenance from -- it is built
		// from an address and the ledger alone -- so it is recovered by the
		// same fold that produced state just above, reading the same walk
		// rather than a second one (core.Ledger.FoldSources). Nil is
		// ordinary: it means no declaration claims this resource.
		sources, _, serr := l.FoldSources(addr)
		if serr != nil {
			return nil, nil, fmt.Errorf("resolve destroy %s: %w", addr, serr)
		}
		entries = append(entries, core.DestroyEntry{
			Address:      addr,
			State:        state,
			StateMissing: missing,
			DependsOn:    dependsOn[key],
			Provider:     prov.Ref(),
			Sources:      sources,
		})

		observedHash, herr := core.ObservedHash(state)
		if herr != nil {
			return nil, nil, fmt.Errorf("resolve destroy %s: %w", addr, herr)
		}
		lookup, found, lerr := l.LastLookup(addr)
		if lerr != nil {
			return nil, nil, fmt.Errorf("resolve destroy %s: %w", addr, lerr)
		}
		if !found {
			return nil, nil, fmt.Errorf("%w: %s", ErrDestroyTargetNoLookup, addr)
		}
		inputs = append(inputs, core.ResolutionInput{
			Kind:         "destroy_target",
			Resource:     key,
			ObservedHash: observedHash,
			Lookup:       lookup,
		})

		crossInput, cerr := crossStackOrphanCheck(l, addr, knownDependents, chains)
		if cerr != nil {
			return nil, nil, cerr
		}
		inputs = append(inputs, crossInput)
	}

	return entries, inputs, nil
}

// errDestroyCycle is what to do about a cycle among destroys, after its names.
var errDestroyCycle = errors.New(". Each of these refers to one that would have to be destroyed after it, so no order works. " +
	"Change one of them first, in a change of its own, so that it does not refer to another any more, and then destroy them")

// reaches reports whether from has to wait for to, by after.
func reaches(after map[string][]string, from, to string) bool {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(at string) bool {
		if at == to {
			return true
		}
		if seen[at] {
			return false
		}
		seen[at] = true
		return slices.ContainsFunc(after[at], walk)
	}
	return walk(from)
}

// crossStackOrphanCheck implements ubiquex-knowledge/docs/engine/resolver.md's own best-effort,
// explicit cross-stack half of orphan protection: walk every named
// neighbor ledger for a cross_stack_pin naming addr, refusing
// (ErrDestroyOrphaned) if one is found. Returns the resolution.inputs
// evidence entry to record either way -- "not_performed" (knownDependents
// empty: an honest, expected gap, never silently indistinguishable from a
// real check) or "checked_clear" (every named dir was walked, none
// pinned addr). Each entry in knownDependents is an operator-supplied
// address exactly like $cross's own "ledger_dir" -- a git-directory path
// or a store URI, either fine, via core.OpenRef -- the same "explicit
// path over a fancy registry" instinct this whole mechanism already
// used, extended rather than reinvented.
//
// chains keeps the chain of each dependent for the next destroy.
func crossStackOrphanCheck(l *core.Ledger, addr core.Address, knownDependents []string, chains map[string][]*core.Proposal) (core.ResolutionInput, error) {
	target := addr.String()
	if len(knownDependents) == 0 {
		return core.ResolutionInput{
			Kind:     "cross_stack_orphan_check",
			Resource: target,
			Status:   "not_performed",
		}, nil
	}
	var checked []string // as recorded: without credentials (UBI-340)
	for _, dir := range knownDependents {
		name, err := core.RecordedLedgerAddress(dir)
		if err != nil {
			return core.ResolutionInput{}, fmt.Errorf("resolve destroy %s: known_dependents: %w", addr, err)
		}
		checked = append(checked, name)
		chain, read := chains[dir]
		if !read {
			neighbor, closeNeighbor, err := core.OpenRef(context.Background(), l.WithLogin(dir))
			if err != nil {
				return core.ResolutionInput{}, fmt.Errorf("resolve destroy %s: known_dependents %s: %w", addr, name, err)
			}
			if !neighbor.Exists() {
				closeNeighbor()
				return core.ResolutionInput{}, fmt.Errorf("%w: %s", ErrDependentLedgerMissing, name)
			}
			chain, err = neighbor.Chain()
			closeNeighbor()
			if err != nil {
				return core.ResolutionInput{}, fmt.Errorf("resolve destroy %s: known_dependents %s: %w", addr, name, err)
			}
			chains[dir] = chain
		}
		for _, p := range chain {
			for _, in := range p.Resolution.Inputs {
				if in.Kind == "cross_stack_pin" && in.Resource == target {
					return core.ResolutionInput{}, fmt.Errorf("%w: %s is pinned by a cross-stack reference in %s",
						ErrDestroyOrphaned, addr, name)
				}
			}
		}
	}
	return core.ResolutionInput{
		Kind:              "cross_stack_orphan_check",
		Resource:          target,
		Status:            "checked_clear",
		CheckedLedgerDirs: checked,
	}, nil
}
