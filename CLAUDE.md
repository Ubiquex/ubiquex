# CLAUDE.md — ubiquex

`ubiquex` (binary: `ubx`) is an infrastructure change engine. Every change is a
typed, hashed proposal in an append-only per-stack ledger. Current
infrastructure is fold(applied proposals); there is no state file. An agent
authors a change, a human approves it out of band, and the ledger records what
was approved and what the approver was looking at.

## Where things live

- **Decisions** are ADRs in `Ubiquex/ubiquex-knowledge`, under `decisions/`.
  They are the authority. Do not restate them here and do not contradict them.
- **Current state** is `state/current.md` in that repo. There is no `STATE.md`
  here any more.
- **Work** comes from a Linear ticket, which carries the detail and the
  acceptance criteria. If something is not in the ticket, ask rather than guess.
- **No design documentation in this repo.** No `docs/` folder, no design notes
  in the root. If implementation shows a decision is wrong, say so in the
  session and on the ticket. It is recorded as an ADR amendment, not here.

A code comment that cites `ubiquex-knowledge/<path>` names a file in that repo.

## Conventions

- Commit under Roozbeh's own git identity. No AI attribution anywhere, in
  commits or in PR bodies.
- Branch, commit, open the PR. Never merge it.
- Never run a real apply against a cloud provider. Tests use `fakeprovider`.
- A tool description that states a safety property is a claim under test. If
  you change what a tool does, change what it says, and test the claim.
