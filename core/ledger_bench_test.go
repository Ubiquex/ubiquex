package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

// ADR 0009 part 1 asks for the cost of the verified Read to be measured
// on a long chain rather than assumed. These benchmarks fold the same
// chain twice in one binary: through Chain (Read, which now recomputes
// each proposal's hash) and through the same walk on readUnverified (the
// read as it was before the check). The difference is the check.
//
//	go test ./core -run '^$' -bench 'BenchmarkChainFold' -benchtime 20x
//
// The result is recorded on UBI-324. UBI-325 added the apply-gate cases
// (what apply does before its first provider call, with and without an
// Operation) and recorded those figures there.

func benchChain(b *testing.B, proposals, resourcesPer int) *Ledger {
	b.Helper()
	l := Open(b.TempDir())
	parent := ""
	for i := 0; i < proposals; i++ {
		creates := make([]json.RawMessage, resourcesPer)
		for r := range creates {
			creates[r] = json.RawMessage(fmt.Sprintf(
				`{"stack":"payments","type":"aws_instance","name":"web-%d-%d","config":{"ami":"ami-0abcdef1234567890","instance_type":"t3.micro","tags":{"Name":"web-%d-%d","env":"prod","team":"payments"},"root_block_device":{"volume_size":20,"volume_type":"gp3"}}}`,
				i, r, i, r))
		}
		p := &Proposal{
			SchemaVersion: SchemaVersion,
			Stack:         "payments",
			Parent:        parent,
			Kind:          KindChange,
			Intent:        Intent{Summary: fmt.Sprintf("change %d", i)},
			Delta:         Delta{Creates: creates},
			Resolution:    Resolution{ResolvedAt: "2026-12-20T00:00:00Z"},
			CostDelta:     CostDelta{MonthlyUSD: json.RawMessage(`0`)},
			BlastRadius:   BlastRadius{Creates: int64(resourcesPer)},
			Status:        StatusDraft,
		}
		accepted, err := Accept(l, p)
		if err != nil {
			b.Fatal(err)
		}
		parent = accepted.ID
	}
	return l
}

func (l *Ledger) chainUnverifiedForBench() ([]*Proposal, error) {
	head, err := l.Head()
	if err != nil {
		return nil, err
	}
	var out []*Proposal
	for id := head; id != ""; {
		p, _, err := l.readUnverified(id)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
		id = p.Parent
	}
	return out, nil
}

func BenchmarkChainFold(b *testing.B) {
	for _, shape := range []struct{ proposals, resources int }{
		{1000, 1},
		{1000, 10},
		{5000, 5},
	} {
		l := benchChain(b, shape.proposals, shape.resources)
		name := fmt.Sprintf("proposals=%d/resources=%d", shape.proposals, shape.resources)
		b.Run(name+"/unverified", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := l.chainUnverifiedForBench(); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"/verified", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := l.Chain(); err != nil {
					b.Fatal(err)
				}
			}
		})
		// What `ubx mcp` adds to a call that does not fold the chain
		// itself before it answers (UBI-334).
		b.Run(name+"/one-stack-check", func(b *testing.B) {
			view := l.OnlyStack("payments", errors.New("shared"))
			for i := 0; i < b.N; i++ {
				if err := view.CheckOnlyStack(); err != nil {
					b.Fatal(err)
				}
			}
		})
		// The work apply does before its first provider call: the
		// handler's gate (ReadForExecution), executor.Ship's own gate
		// (ReadForExecution again), and a state fold. UBI-325 measures
		// this, not one fold, because the repetition is what it removes.
		head, err := l.Head()
		if err != nil {
			b.Fatal(err)
		}
		b.Run(name+"/apply-gate", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if err := benchApplyGate(l, head); err != nil {
					b.Fatal(err)
				}
			}
		})
		// The same three walks through one Operation, as apply now does:
		// a fresh one per iteration, because each iteration is one apply.
		b.Run(name+"/apply-gate-operation", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if err := benchApplyGate(l.Operation(), head); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func benchApplyGate(l *Ledger, head string) error {
	if _, _, err := l.ReadForExecution(head); err != nil {
		return err
	}
	if _, _, err := l.ReadForExecution(head); err != nil {
		return err
	}
	_, err := l.Chain()
	return err
}
