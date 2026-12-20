# Schema Constitution — Proposal & IR (v0.1 DRAFT)

> The most load-bearing document in the project. Hashing rules are effectively
> unfixable after the first real ledger exists — settle them before Slice 2 writes
> a hash. Everything here is draft until marked ratified.

## Versioning

Every persisted object carries `schema_version` (integer). The ledger is forever;
readers must support all prior versions or provide migration. Start at `1`.

## IR — resource node (draft)

```json
{
  "schema_version": 1,
  "kind": "resource",
  "type": "aws_db_instance",
  "name": "payments-db",
  "stack": "payments",
  "provider": { "source": "registry.terraform.io/hashicorp/aws", "version": "6.x" },
  "config": { "...": "typed values; see value encoding below" },
  "refs": [
    { "kind": "intra", "to": "aws_vpc.main.id" },
    { "kind": "cross", "to": "@network.vpc_id", "pinned_head": "7fc2..." }
  ],
  "lifecycle": { "status": "pending | in_flight | unknown_post_timeout | applied | failed" }
}
```

Value encoding (draft):
- Concrete values: JSON scalars/objects/arrays.
- Computed: `{ "$computed": { "from": "aws_db_instance.payments-db.endpoint" } }` —
  type-level distinction between known-now and known-after-apply.
- Secret refs: `{ "$secret": { "backend": "aws_secrets_manager", "path": "db-password" } }` —
  NEVER material. (Corrected 2026-07-28, UBI-33/34: this founding draft
  originally sketched a bare `{"ref": "db-password"}` inner shape; every
  real worked example since — this document's own UBI-27 intent-file
  amendment, `docs/architecture.md`'s intent file — has actually used
  `{backend, path}` instead, and `core/resolver/refs.go`'s real
  `asMarker`/resolve-time handling never interprets the inner object's
  own keys at all, only that the outer envelope is exactly
  `{"$secret": {...one object...}}` and that the attribute path is
  schema-`Sensitive` — so neither shape was ever technically "wrong,"
  but leaving the founding draft's stale example uncorrected was. See
  the amendment section's own note, below, found while implementing
  `@ubx/sdk`'s `secret()` constructor.)
- Ephemeral: `{ "$ephemeral": true, ... }` — excluded from persisted state.

## Proposal (draft)

```json
{
  "schema_version": 1,
  "id": "<content-hash, short form for display>",
  "stack": "payments",
  "parent": "<previous ledger head hash>",
  "kind": "change | adoption | drift_adopt | drift_revert | revert",
  "intent": {
    "summary": "postgres for payments, modeled on staging, ~50% capacity",
    "sources": [
      { "kind": "dialogue", "ref": "d-99f2", "content_hash": "sha256:9f2a..." },
      { "kind": "manual_edit", "ref": "PR #315", "content_hash": "sha256:1b7c..." },
      { "kind": "issue", "ref": "UBX-241", "content_hash": "sha256:4e0d..." }
    ]
  },
  "delta": {
    "creates": [ "<IR nodes>" ],
    "modifies": [
      {
        "target": { "stack": "payments", "type": "aws_db_instance", "name": "payments-db" },
        "before": { "instance_class": "db.t3.medium" },
        "after":  { "instance_class": "db.t3.large" }
      }
    ],
    "destroys": [
      { "stack": "payments", "type": "aws_db_instance", "name": "old-payments-db" }
    ]
  },
  "resolution": {
    "resolved_at": "2026-07-10T...Z",
    "inputs": [
      {
        "kind": "live_state",
        "resource": "payments.aws_db_instance.payments-db",
        "observed_hash": "sha256:9f2a...",
        "lookup": { "id": "payments-db", "bucket": "payments-db" }
      }
    ]
  },
  "cost_delta": { "monthly_usd": 59 },
  "blast_radius": { "creates": 0, "modifies": 1, "destroys": 0 },
  "invariants_checked": [ { "policy": "no_public_db", "verdict": "pass" } ],
  "acceptance": {
    "method": "pr_merge | local | crypto",
    "merge_sha": "8c1d2e...",
    "pr_number": 42,
    "approvers": [ "roozbeh" ],
    "accepted_at": "..."
  },
  "status": "draft | refined | accepted | applied | stale | rejected"
}
```

### Delta element shapes — PINNED (2026-07-10)

`delta.creates` stays an array of IR resource nodes (see §IR above); the IR
node schema itself isn't fully built out yet, but its `stack`/`type`/`name`
fields are already load-bearing (canonical hashing sorts by them).
`delta.modifies` and `delta.destroys` were the draft's "..." placeholders;
both are now pinned:

- **Address** — `{ "stack": "...", "type": "...", "name": "..." }`. This is
  `delta.destroys`' element shape directly, and `delta.modifies[].target`'s
  shape. Its canonical string form is `<stack>.<type>.<name>` (e.g.
  `payments.aws_db_instance.payments-db`) — this is what
  `resolution.inputs[].resource` must contain when it backs a modification
  (see below).
- **Modification** — `{ "target": Address, "before": {...}, "after": {...} }`.
  `before`/`after` hold ONLY the attributes that changed, not full resource
  state, keyed by dot-notation attribute path for nested values (e.g.
  `"tags.Environment"`, not a nested `"tags": {"Environment": ...}` object).
- **Every `delta.modifies` entry MUST have a corresponding
  `resolution.inputs` entry** whose `resource` equals that entry's
  `target`'s canonical address string, with a non-empty `observed_hash`
  covering that resource's observed state. This is enforced as **propose-time
  validation** (a proposal missing this is rejected before it can be
  hashed/accepted, not just discouraged by convention) — a modification's
  claimed "before" must be provable against what was actually observed, not
  merely asserted. `delta.creates` has no equivalent requirement.

Since these shapes feed the canonical hash's `(stack, type, name)` sort
directly, changing them again is a hashed-content shape change — same
migration bar as §Canonical hashing (schema_version bump required).

### Amendment: persist resource lookup key (2026-07-10, UBI-7 follow-up)

`resolution.inputs[].lookup` is added: the JSON object passed to the
provider's `ReadResource` to identify the resource (e.g.
`{"id": "...", "bucket": "..."}`), for `kind: "live_state"` entries.
Without it, re-verifying a proposal's observation later (`ubx accept
--reverify-with`) required the caller to already know, and re-supply
byte-for-byte, exactly what `ubx scan` used the first time — workable but
brittle, and a dead end for anything beyond one CLI invocation talking to
itself.

This does **not** require a `schema_version` bump, unlike the delta
element shapes above: it's a purely additive, optional field. Existing
ledger entries authored before this amendment simply don't have it and
remain exactly as valid as they always were (`omitempty`, and no reader
ever required it) — their hashes are unaffected because their content is
unaffected; only proposals authored from now on will include it, and their
hash correctly reflects that they now carry more information than before.
That's ordinary content hashing working as intended, not a rule change.
Contrast with §Canonical hashing's RATIFIED rules (domain prefix, exclusion
list, number encoding, array sort) or the pinned delta shapes above:
changing any of *those* changes how hashing itself works, or what "the
address of a modifies entry" even means, which does need a version bump
and a migration path. Adding an optional field elsewhere in the tree does
not.

### Amendment: CloudTrail attribution intent sources (2026-07-10, UBI-10)

Two new `intent.sources[].kind` values, both attached to `drift_adopt`
proposals only (attribution answers "who/when did this drift," which only
means something once a drift has already been detected and recorded):

- **`cloudtrail`** — a matched CloudTrail management event. Carries, in
  addition to the existing `ref`/`content_hash` fields:
  `event_id`, `event_name`, `event_time` (RFC3339), `actor_arn`
  (`userIdentity.arn` from the event record — the IAM principal that made
  the change), `source_ip`, and `session_context` (the raw
  `userIdentity.sessionContext` object, opaque — present for assumed-role
  callers, e.g. SSO, absent for long-lived IAM users). `ref` is the event
  ID (a human-usable locator, same role `ref` plays for dialogue/PR/issue
  sources); `content_hash` is `sha256:<hex>` of the raw `CloudTrailEvent`
  JSON record — tamper-evidence, same reasoning as every other
  `content_hash` use in this document. **Multiple matching events attach
  as multiple `cloudtrail` sources, newest `event_time` first** — ubx never
  guesses which of several candidate events caused the drift; if more than
  one real management event touched the resource in the correlation
  window, all of them are recorded and a human decides.
- **`cloudtrail_unattributed`** — attribution was attempted and failed,
  recorded as evidence in its own right rather than silently producing a
  drift_adopt proposal with no intent.sources at all. Carries `reason`,
  one of:
  - `no_matching_event` — the correlation window was searched successfully
    and wide enough to rule out delivery latency (see below), but no
    event matched this resource's identity.
  - `delivery_window` — the correlation window is narrower than
    CloudTrail's known event-delivery latency (~15 minutes for
    `LookupEvents`), so a real causal event may simply not have
    propagated yet; distinct from `no_matching_event`, which asserts a
    search that could actually rule something out.
  - `not_logged` — the CloudTrail `LookupEvents` call itself could not be
    made (denied credentials, no CloudTrail visibility in this
    account/region, or any other API-level failure) — ubx has no
    visibility into whether an event exists at all, as opposed to having
    searched and found nothing.

Correlation always runs over `[last ledger observation, scan time]` — the
resolved_at of whichever proposal most recently recorded this address's
state, through the current scan's own `resolved_at`. Matching is against
whichever of the resource's own observed `id`/`arn`/`name` attributes
CloudTrail's `ResourceName` lookup attribute actually recognizes for that
service — empirically NOT always the ARN (see Surprises in STATE.md: for
`aws_s3_bucket`/`aws_iam_role`/`aws_vpc`, `id` is the value CloudTrail
expects; searching by the full ARN returns nothing even for genuinely
matching events). ubx tries the resource's own `id` first, falling back to
`arn` then `name` only if `id` doesn't turn up a match — never assumed
from one resource type, checked per attempt.

Attribution is **best-effort by construction**: a `cloudtrail_unattributed`
source is exactly as valid a proposal as one with `cloudtrail` sources —
attribution failure of any kind (denied credentials, no matching event,
delivery lag) never blocks or delays generating and accepting the
underlying drift_adopt proposal. The drift itself is always recorded;
who/when caused it is best-effort evidence layered on top, not a
precondition.

Same reasoning as the lookup-key/provider-checksum amendments above:
purely additive and optional (new `kind` values, new optional fields on
`IntentSource`), no `schema_version` bump — existing proposals with
`dialogue`/`manual_edit`/`issue` sources are entirely unaffected, and the
hash of a proposal that does carry these sources reflects exactly the
content it actually has, same as any other content hash.

### Amendment: `audit_unattributed` and `gcp_audit` (2026-07-16, UBI-21)

`ubx` gaining a second platform (GCP, docs/architecture.md — GCP support)
means attribution failure can no longer be assumed to mean "CloudTrail
had nothing" — it might mean GCP's Cloud Audit Logs backend (`gcpaudit/`,
implemented and live-verified in Stage 2 of this same session) had
nothing instead. Two new `intent.sources[].kind` values:

- **`gcp_audit`** — a matched Cloud Audit Log entry, GCP's counterpart to
  `cloudtrail`. Reuses `cloudtrail`'s own fields rather than introducing
  GCP-specific ones: `actor_arn` carries the GCP principal's email
  address (not literally an ARN), `event_id`/`event_name`/`event_time`/
  `source_ip` map onto Cloud Logging's insert ID/method name/timestamp/
  caller IP directly, and `session_context` is always absent (an
  AWS-assumed-role-specific concept with no GCP equivalent). This was a
  live implementation decision, not assumed in advance: both backends
  implement the same `core.EventLookup` interface and produce the same
  `core.CloudTrailEvent` shape (see `gcpaudit/client.go`'s own doc
  comment), so reusing the existing fields was the honest, non-forcing
  choice once it was actually built, rather than the GCP-specific-fields
  possibility this document originally left open.
- **`audit_unattributed`** — generalizes `cloudtrail_unattributed`:
  - Same `reason` enum (`no_matching_event`, `delivery_window`,
    `not_logged`) — an audit-log backend's own delivery latency and
    correlation semantics are the same *shape* of problem regardless of
    platform, even though the actual latency numbers differ (CloudTrail's
    ~15-minute documented ceiling, ~2 minutes measured in UBI-10; GCP
    Cloud Audit Logs has no equivalent published ceiling — measured
    directly in Stage 2 at roughly 18 seconds for one Pub/Sub mutation,
    `gcpaudit.Backend`'s own `DeliveryLag` set well above that single
    measurement as a safety margin, not tuned tightly to it).
  - One new field, **`backend`**: `"gcp_audit_logs"` today, more values
    as more backends are added — which platform's attribution attempt
    this records the failure of. `cloudtrail_unattributed` (the
    pre-existing kind) carries no `backend` field at all, since it was
    never ambiguous which backend it meant.

**`cloudtrail_unattributed` is not deprecated or migrated** — it remains
a permanently valid kind, and `cloudtrail/`'s own backend (`cloudtrail.Backend`)
keeps emitting it unchanged, not `audit_unattributed` — a deliberate,
conservative choice made during Stage 2 implementation: every existing
and newly-generated AWS proposal's attribution shape stays byte-identical
to before UBI-21, and only the newer GCP backend uses the generalized
kind, since there's no existing AWS output to preserve compatibility with
there. `audit_unattributed`/`gcp_audit` are additive: `schema_version`
does not bump, existing tooling reading `cloudtrail`/`cloudtrail_unattributed`
needs no update, and a reader that doesn't yet know about the two new
kinds simply doesn't recognize kinds it hasn't been taught yet — the same
purely-additive posture as every prior amendment in this document.

**Known gap, found during Stage 2 live verification, not silently
resolved**: which value a GCP service's own audit log entry uses for its
resource identifier is not consistent across services. Pub/Sub's audit
entries name a topic as `"projects/<PROJECT_ID>/topics/<name>"` —
matching `google_pubsub_topic`'s own observed `id` attribute exactly, so
correlation (`core.AttributeDrift`'s `identityCandidates`, unchanged
since UBI-10) works. Secret Manager's entries instead name a secret as
`"projects/<PROJECT_NUMBER>/secrets/<name>"` — the numeric project
number, which never appears in `google_secret_manager_secret`'s own
observed state at all, so `identityCandidates` can never produce a
matching candidate; every secret's drift is unattributable via
`gcpaudit/` today, indistinguishable from a genuine no-event case (always
`audit_unattributed`/`no_matching_event`). See `gcpaudit/client.go`'s own
doc comment and STATE.md for the full writeup — this needs either a
per-service resourceName-shape table or a project-number lookup added as
a candidate, follow-up work, not done under time pressure here.

### Amendment: record verified provider binary checksum (2026-07-10, UBI-8)

`resolution.inputs[].provider_checksum` is added: `"sha256:<hex>"` of the
exact provider binary (the extracted executable, not the release archive)
that produced this observation, once acquired and signature-verified via
`provider.Acquire` (see docs/architecture.md — Provider binary acquisition).
Distinct from `observed_hash`, which fingerprints the *resource's* state —
this fingerprints the *tool* that read it, attribution evidence for `ubx
why` to eventually surface alongside who/when. Empty when the caller used a
hand-picked `--provider` path rather than an acquired/verified one — there
is nothing to attribute in that case beyond what the operator already
knows.

Same reasoning as the lookup-key amendment above: purely additive and
optional, no `schema_version` bump.

### Amendment: `pr_merge` acceptance fields (2026-07-11, UBI-11 stage 1)

> **Superseded (UBI-300, 2026-11-15):** the method is removed and nothing writes it. The fields this amendment added stay on `Acceptance`, read-only, so existing records keep their meaning. See the UBI-300 amendment at the end of this document.

`acceptance.pr_number` is added: the GitHub pull request number the
`merge_sha` belongs to, for `method: "pr_merge"` acceptances. Purely a
convenience — everything needed to re-derive acceptance is already
derivable from `merge_sha` alone (the GitHub API resolves a commit to its
merged PR), but recording the PR number directly means `ubx why` and any
future re-verification don't need that extra lookup just to print a link
or re-fetch reviews. Additive/optional, no `schema_version` bump — same
reasoning as every amendment above: `acceptance` is entirely excluded
from the content hash (see §Canonical hashing), so nothing about its
shape is load-bearing for the hash chain in the first place.

The full `pr_merge` acceptance shape, all fields already present in the
Proposal draft's own example at the top of this document:

```json
"acceptance": {
  "method": "pr_merge",
  "merge_sha": "8c1d2e...",
  "pr_number": 42,
  "approvers": ["roozbeh"],
  "accepted_at": "2026-07-11T00:00:00Z"
}
```

**Derived, never asserted** (docs/architecture.md — Decision loop, PR-merge
acceptance): every field above except `accepted_at` is independently
re-checkable for the life of the ledger, against git history (`merge_sha`
must exist, and the proposal file's content at that commit must hash to
exactly this proposal's `id`) and the GitHub API (`approvers` is every
reviewer whose *most recent* review on `pr_number` is `APPROVED` — a
later `CHANGES_REQUESTED` from the same person supersedes an earlier
approval; nothing here is asserted by whoever ran `ubx accept
--from-merge` and trusted at face value the way `method: "local"`
trusts `os/user`). `approvers` MAY be an empty array — a merge with zero
approving reviews is recorded exactly as it happened, not rejected;
enforcing "this needed N approvals" is entirely GitHub's job (branch
protection), never ubx's. See docs/architecture.md for the full flow and
the `--verify-acceptance` re-check `ubx why` gains alongside this.

The convention this acceptance tier depends on, also pinned here since
it's part of what "derived" means in practice: the PR body that gets
merged MUST carry a line matching `^ubx-proposal: [0-9a-f]{64}$` (the
exact hash `ubx propose` printed when the proposal was first resolved,
before review). `ubx accept --from-merge` treats a missing trailer, or one
whose hash doesn't match the proposal file's own recomputed hash, as a
hard failure — see docs/architecture.md's "hash mismatch" case.

### Amendment: `pr_merge` acceptance platform field (2026-08-14, UBI-160 Phase 1)

> **Superseded (UBI-300, 2026-11-15):** the method is removed and nothing writes it. The fields this amendment added stay on `Acceptance`, read-only, so existing records keep their meaning. See the UBI-300 amendment at the end of this document.

`acceptance.platform` is added: `"github"` | `"gitlab"`, only meaningful
for `method: "pr_merge"` -- which platform's own API `merge_sha`/
`pr_number`/`approvers` were actually derived against. Additive/optional,
same hash-exclusion reasoning as every other `acceptance` field (see
above): `acceptance` is entirely excluded from the content hash, so
nothing about its shape is load-bearing for the hash chain.

This session extended `ubx accept --from-merge` to derive acceptance
against GitLab merge requests too (a new `--gitlab-project` flag,
structurally parallel to `--github-repo`), not just GitHub pull requests.
Both platforms use plain integers for `pr_number` (a GitHub PR number, or
a GitLab merge request IID) -- that value alone can't say which API a
later re-derivation should call, so `platform` records it directly,
exactly the same "self-contained from the ledger entry alone" reasoning
`pr_number`/`proposal_file` already used above.

```json
"acceptance": {
  "method": "pr_merge",
  "platform": "gitlab",
  "merge_sha": "8c1d2e...",
  "pr_number": 17,
  "approvers": ["roozbeh"],
  "accepted_at": "2026-08-14T00:00:00Z"
}
```

GitLab's own approval model, confirmed directly against GitLab's current
API docs rather than assumed symmetric with GitHub's: no
CHANGES_REQUESTED-supersedes-APPROVED concept exists at all. Instead
GitLab's merge request approvals endpoint (`GET
/projects/:id/merge_requests/:iid/approvals`) already returns the
authoritative, current `approved_by` set directly -- nothing to fold or
dedupe client-side the way GitHub's raw review-event history needs. By
default GitLab clears every existing approval outright when a new commit
lands on the MR's source branch (`reset_approvals_on_push`, true unless a
project turns it off) -- so `approvers`, read from an already-merged MR,
reflects exactly who approved the version that was actually merged,
whether that's because nobody re-approved after a late push or because
the merge was never reviewed at all; either way it's recorded as it
happened, never rejected, same "enforcement is the platform's own job"
principle as GitHub's empty-`approvers` case above.

`ubx why --verify-acceptance`'s reviewer re-check (the API-side half --
git-history re-verification already covers both platforms, since it's
platform-agnostic) remains GitHub-only as of this amendment: a
`platform: "gitlab"` acceptance is reported as git-checked but
reviewer-re-check-skipped, honestly, not silently treated as
inconclusive-for-lack-of-a-flag the way a genuinely-GitHub acceptance
missing `--github-repo` is. Extending the re-check itself to GitLab is
real, scoped-out follow-up work, not done in this amendment.

### Amendment: `pr_review` acceptance method (2026-08-18, UBI-28 Phase 1)

> **Superseded (UBI-300, 2026-11-15):** the method is removed and nothing writes it. The fields this amendment added stay on `Acceptance`, read-only, so existing records keep their meaning. See the UBI-300 amendment at the end of this document.

`acceptance.method` gains a third value, `"pr_review"`, alongside
`"pr_merge"` and `"local"`. `ubx server`'s GitHub App triggers this tier
from a real, native "Approve" review action on a still-open PR --
structurally different from `pr_merge`, which derives acceptance from a
commit already on the base branch, after the fact. A `pr_review`
acceptance can be recorded well before the PR ever merges, or
independently of whether it ever merges at all (shipping is a separate,
later decision -- see "Core flow" in `ubx server`'s own docs).

A new field, `acceptance.review_comment`, carries the reviewer's own
optional review body verbatim:

```json
"acceptance": {
  "method": "pr_review",
  "platform": "github",
  "pr_number": 42,
  "proposal_file": "proposals/db-replica.json",
  "approvers": ["roozbeh"],
  "review_comment": "LGTM, matches what we discussed",
  "accepted_at": "2026-08-18T00:00:00Z"
}
```

**Real, open schema question this amendment resolves**: whether the
reviewer's comment lives on `acceptance` directly, or folds into
`intent.sources` as a new source kind. Decided in favor of `acceptance`:
every existing `intent.sources` kind (`dialogue`, `document`,
`cloudtrail`, `promotion`, etc.) is provenance for the proposal's own
*content* -- what informed the change being proposed, populated at draft
or resolve time, before acceptance ever happens. A reviewer's comment is
not that; it's provenance for *how this was signed*, the exact same
category `approvers`/`accepted_at` already occupy on `acceptance`.
Folding it into `sources` would conflate two genuinely different
provenance chains under one list. `review_comment` is additive/optional,
same hash-exclusion reasoning as every other `acceptance` field:
`acceptance` is entirely excluded from the content hash, so nothing
about its shape is load-bearing.

`merge_sha` is deliberately absent from a `pr_review` acceptance -- there
is no merge commit yet at review time, and `pr_review` never claims one.
`AcceptFromReview` (core/accept.go) reads the `ubx-proposal: <hash>`
trailer and the proposal file's own content at the review's own
`commit_id` specifically, not the PR's current HEAD, which can have
moved on with new commits since the review was submitted without
invalidating it -- GitHub only dismisses stale reviews automatically
when a repo's branch protection is configured to require it, never by
default. Reading at the review's own commit closes that real
TOCTOU-shaped gap the same way `AcceptFromMerge`'s own trailer-hash check
closes the equivalent one for `pr_merge`.

### Amendment: `drift_revert` proposals (2026-07-16, UBI-16)

`kind: "drift_revert"` was already an enumerated value in this document's
own Proposal example (`"kind": "change | adoption | drift_adopt |
drift_revert | revert"`) with no rules behind it. This amendment pins those
rules — see docs/architecture.md's "Revert path" section for the full
design and rationale; this is the schema-constitution half.

A `drift_revert` proposal is the *corrective* counterpart to a
`drift_adopt` generated from the same drift observation (`ubx scan
--propose revert|both`):

- **`delta.modifies`** uses the same `Modification` shape as every other
  modifies entry (§Delta element shapes), but with `before`/`after`
  reversed relative to `drift_adopt`'s convention: `before` is the
  *observed* (drifted) value, `after` is the *ledger-recorded* value being
  restored to. At least one `delta.modifies` entry is required — a revert
  with nothing to revert is invalid. `delta.creates` and `delta.destroys`
  MUST both be empty — revert only ever corrects existing attributes.
- **`blast_radius` is real, not all-zero** — the one place `drift_revert`
  differs from every other drift/adoption kind. `blast_radius.modifies`
  MUST equal the number of `delta.modifies` entries exactly;
  `blast_radius.creates`/`.destroys` MUST both be zero (still no
  creates/destroys). This is enforced as propose-time validation, same as
  every other kind-specific rule in this document. The reason: accepting a
  `drift_adopt`/`adoption` records something that already happened (hence
  zero blast radius — nothing is *about* to change); accepting a
  `drift_revert` is a decision that something is *about to* change in
  cloud (via `ubx revert-plan`'s emitted plan, applied by the operator's
  own tooling) — that's a real blast radius by the same definition every
  other non-zero blast radius in this document already uses.
- **`resolution.inputs`** follows the existing cross-reference rule
  unchanged (§Delta element shapes: every `delta.modifies` target needs a
  matching `resolution.inputs` entry with a non-empty `observed_hash`) —
  and that `observed_hash` is the *observed/drifted* state's hash, the same
  value a `drift_adopt` generated from the same scan would carry, **not**
  the restore-target's hash. This is what lets `accept --reverify-with`/
  `--reverify-source` keep meaning "has reality moved again since this was
  drafted?" — comparing against the restore target instead would make that
  check meaningless (it would never match anything currently live, since
  the whole point of the drift is that live state doesn't match the
  restore target yet).
- **No `schema_version` bump** — `drift_revert` was already a legal enum
  value in the schema's own Proposal example; this amendment only pins
  behavior for a value that already existed, the same posture as every
  other post-ratification amendment in this document.

Notes:
- `id` is a content hash (git's lesson) — no sequential numbering; human-friendly
  aliases allowed as labels.
- `parent` forms the per-stack hash chain. `ledger.lock` records the current head.
- Staleness: any `resolution.inputs` observed_hash mismatch, parent advancement
  conflict, or pinned cross-stack head advancement ⇒ status becomes `stale`;
  re-resolution required before acceptance/ship.
- **Adoption proposals** (kind `adoption`) MUST have all-zero `blast_radius`
  and empty `delta.modifies`/`delta.destroys` (record-only, enforced as
  propose-time validation, kind-specific). `delta.creates` MAY be populated —
  adoption records the resource's IR node into the ledger — but since
  `blast_radius` is all-zero, the executor must never treat it as a real
  create.
- **Drift-adopt proposals** (kind `drift_adopt`, pinned 2026-07-10 alongside
  `ubx scan` — see docs/plan.md §Slice 3) MUST also have all-zero
  `blast_radius` and empty `delta.destroys` (record-only against the cloud,
  same as adoption). Unlike adoption, `delta.modifies` IS expected — a
  drift_adopt's whole point is recording a change that already happened in
  reality, using the same `Modification` shape as any other modifies entry
  (and therefore the same `resolution.inputs` cross-reference requirement
  above).
- **Drift-revert proposals** (kind `drift_revert`, pinned 2026-07-16,
  UBI-16 — see "Amendment: drift_revert proposals" below) are the opposite
  of drift-adopt in exactly one respect: `blast_radius` is real, not
  all-zero. Everything else about the record-only/cross-reference
  discipline above still applies.
- `acceptance` binds a signature to the exact hash. Timestamps and acceptance data
  live OUTSIDE the hashed content (see below).
- `intent.sources[].content_hash` is a SHA-256 content hash (`sha256:<hex>`) of the
  referenced dialogue/PR/issue content at resolution time — tamper-evidence for
  intent evidence, which otherwise lives outside the proposal's own hash chain
  (dialogues can be edited or deleted upstream; the content_hash catches that).

### Amendment: `$redacted` value encoding (2026-07-17, UBI-23)

Secrets must never enter the ledger — not even as an accidental byproduct
of adopting or drift-recording a resource that happens to have one. This
amendment pins the JSON *value* shape any provider-`Sensitive`-flagged
attribute takes, wherever it would otherwise appear in hashed content:
`resolution.inputs[].observed_hash`'s source data, `delta.creates`' state
snapshots, and `delta.modifies[].before`/`after`.

A redacted value is:

```json
{ "$redacted": { "sha256": "<hex>" } }
```

replacing the ENTIRE attribute value — whatever its own type (scalar,
list, set, map, nested object) — never a partial/field-level redaction
within it. `sha256` is `sha256(salt || canonical-json-bytes-of-the-real-value)`,
where `salt` is a 32-byte value generated once per ledger directory on
first use and persisted at `.ubx/salt` (never itself part of any hashed
content, never committed — see docs/architecture.md's "Secrets" section
for the salt's own lifecycle and the honest recovery-implication tradeoff
of losing it). "Canonical" here means the same decode-then-remarshal
convention `ObservedHash` already uses (sorted object keys, no
insignificant whitespace) — consistent with every other canonicalization
rule in this document, not a new one.

**This is a value-shape convention, not a new field** — `$redacted` can
appear anywhere an attribute value already could, so no `schema_version`
bump is needed, the same reasoning as every additive amendment above. A
reader that has never heard of `$redacted` still sees perfectly valid
JSON at that position; it just won't know to render it specially. What a
reader/writer of this document's canonical hashing rules DOES need to
know: a `$redacted` object is **atomic** for diff purposes — comparing two
resource states never recurses into one (see below); it is compared and
hashed exactly like any scalar value would be.

**Where this applies**: `provider.Redact` (see docs/architecture.md)
walks a resource's schema `Sensitive` flags over its observed state
immediately after every live `ReadResource` call, before that state is
handed back to `core` for fingerprinting/hashing/diffing. By the time
`core` ever sees observed state, any sensitive attribute is already in
`$redacted` form — `core` has no schema knowledge and never decides what's
sensitive; it only recognizes the `$redacted` shape once it's already
there.

**Amendment (2026-07-18, UBI-24): the provider's own schema is a floor,
not a ceiling.** `provider.Redact` also consults a small, ubx-owned
override table (`provider/overrides.go`'s `SensitiveOverrides`, keyed by
the same `(provider source, type)` pair `conformance.Registry`/
`core/lookuphints` already use) naming additional attribute paths to
redact regardless of what the upstream schema flags — closing a real gap
UBI-22 found: `helm_release.manifest`/`metadata.values`/`metadata.notes`
can carry a sensitive value's plaintext (rendered into a chart's output)
without ever being `Sensitive`-flagged upstream. Redaction is the
**union** of schema flags and this table; the table can only ever ADD an
attribute to what gets redacted, never remove one the schema itself
flags. This is purely a `provider`-internal decision about *what*
triggers a `$redacted` value — the wire shape above, and everything
`core` does with it, is completely unchanged. See docs/architecture.md's
"Sensitive overrides" section for the full mechanism.

**Diff behavior**: `core`'s attribute-diff (`diffAttributes`/`diffObjects`)
treats a `$redacted`-shaped value as atomic, not as a nested object to
recurse into. Two equal `$redacted` values (same salt, same underlying
secret — same `sha256`) diff as unchanged, exactly like two equal scalars
would; two different `$redacted` values (the underlying secret actually
changed) diff as a whole-attribute change, `before`/`after` both holding
the complete `$redacted` object at that dot-path — never a spurious
`attr.$redacted.sha256: <hash1> -> <hash2>` sub-path, which would be
technically accurate but violate "before/after hold only the attributes
that changed" at the wrong granularity for what's actually a single
attribute's value changing.

**Recovery implication of losing the salt, stated honestly**: regenerating
`.ubx/salt` (lost, deleted, or a fresh checkout of a ledger directory
whose salt was never itself committed — correctly so) means every
subsequently-computed `$redacted` hash for a given real secret value no
longer matches what's already recorded in ledger history, even though the
real value hasn't changed. The next scan reports every sensitive attribute
as drifted — a false positive, not a missed detection. This is the
deliberate, disclosed tradeoff: losing the salt degrades *equality
comparison across history*, it does not ever cause a real secret to leak,
and it does not cause a real change to go undetected (a scan always
re-reads live state fresh; nothing about salt loss makes drift detection
blind, only noisier for sensitive attributes specifically, exactly once,
until the next observation re-settles against the new salt).

### Amendment: `k8s_audit` and `not_configured` (2026-07-17, UBI-22)

`ubx` gaining Kubernetes/Helm support (docs/architecture.md — Kubernetes
support) means a third attribution backend, alongside `cloudtrail`
(UBI-10) and `gcp_audit` (UBI-21): `k8saudit/`, against EKS control-plane
audit logs delivered to CloudWatch Logs. One new `intent.sources[].kind`
value, plus one new `reason`:

- **`k8s_audit`** — a matched Kubernetes audit event
  (`audit.k8s.io/v1`'s own `Event` schema). Reuses `cloudtrail`/`gcp_audit`'s
  own fields rather than inventing Kubernetes-specific ones, the same
  choice UBI-21 made for GCP: `actor_arn` carries the acting user's
  `user.username` (not an ARN or email — whatever identity string the
  cluster's authentication layer reports), `event_name` carries the
  audit event's `verb` (`create`/`update`/`patch`/`delete`, Kubernetes'
  own vocabulary, not an AWS/GCP-style `PutBucketTagging`-shaped name),
  `event_time` from `requestReceivedTimestamp`, `event_id` from
  `auditID`, `source_ip` from `sourceIPs[0]` when present.
  `session_context` is always absent (an AWS-assumed-role-specific
  concept with no Kubernetes equivalent, same as GCP's own sources).
- **`not_configured`** — a fourth value for the existing `reason` enum
  (`no_matching_event`, `delivery_window`, `not_logged`, now
  **`not_configured`**), used only by `audit_unattributed` sources whose
  `backend` names a backend that requires operator configuration `ubx`
  has no way to derive on its own (`k8s_audit_logs` in v1 — unlike AWS's
  region or GCP's project, there is nothing in `provider_config` that
  implies "which EKS cluster, which CloudWatch log group"). Recorded
  exactly like every other unattributed reason — evidence in its own
  right, never silently omitted — and, per this project's own
  best-effort-attribution posture (UBI-10), never blocks generating or
  accepting the drift proposal it's attached to. Distinguishing
  `not_configured` from `not_logged` matters for the same reason the
  other three reasons stay distinct from each other: an operator reading
  `ubx why` should be able to tell "I haven't set this up" apart from "I
  set it up and it's failing," without having to guess from context.

Both are purely additive: `schema_version` does not bump, an existing
reader that doesn't recognize `k8s_audit`/`not_configured` simply doesn't
render them specially, the same posture as `gcp_audit`/`audit_unattributed`
before it. `cloudtrail`/`cloudtrail_unattributed` and `gcp_audit`/
`audit_unattributed`'s existing three reasons are entirely unchanged.

**A correlation gap, checked and partially closed, not assumed clean
(mirroring UBI-21's own GCP precedent)**: which identity value a
Kubernetes audit event's `objectRef` can be matched against — a
`kubernetes_*` resource's own observed `id` attribute, since
`name`/`namespace`/`uid` live nested inside `metadata[0]` rather than at
the top level `identityCandidates` (`core/attribution.go`) reads from —
was checked against a real (local `kind`) cluster in Stage 2: `id`'s real
shape is `<namespace>/<name>`, exactly one of the candidate forms
`k8saudit.Client`'s own defensive `Resources`-building already offers.
What remains unverified is the EKS-audit-log leg itself (no real EKS
cluster with control-plane audit logging was available/provisioned this
session — a deliberate, recorded decision, not a silent gap). See
docs/architecture.md's "Kubernetes support" section for the full
reasoning, and STATE.md for the complete Stage 2 writeup.

### Amendment: apply records (2026-07-17, UBI-26)

Phase 2 opens: the executor. v1 scope is narrow and explicit — shipping
*accepted* `drift_revert` proposals only (see docs/executor.md for the full
design). This amendment pins the ledger object that records what actually
happened when `ubx ship` executes one: the **apply record**.

An apply record is a new, distinct object family — `ledger/applies/<id>.apply.json`
— not a modification to `Proposal`'s own shape. `Proposal.schema_version`
does not bump; nothing about what a proposal *is* changes. `ApplyRecord`
carries its own `schema_version`, starting at `1`, per this document's own
general versioning rule.

```json
{
  "schema_version": 1,
  "id": "<content hash, sealed only>",
  "proposal": "<the drift_revert proposal's own id>",
  "parent": "<previous sealed apply record's id for this proposal, or \"\" for attempt 1>",
  "attempt": 1,
  "resources": [
    {
      "address": { "stack": "payments", "type": "aws_db_instance", "name": "payments-db" },
      "transitions": [
        { "state": "pending", "at": "2026-07-17T18:00:00Z" },
        { "state": "in_flight", "at": "2026-07-17T18:00:01Z" },
        { "state": "applied", "at": "2026-07-17T18:00:04Z" }
      ],
      "provider_result": { "...": "ApplyResourceChange's returned attributes, redacted exactly like ReadResource's own observed state" },
      "reconciliation": [
        { "at": "2026-07-17T18:00:32Z", "outcome": "applied", "detail": "ReadResource confirms restored value" }
      ],
      "errors": [
        { "at": "2026-07-17T18:00:30Z", "message": "context deadline exceeded", "classification": "retryable" }
      ]
    }
  ],
  "summary": {
    "outcome": "applied",
    "started_at": "2026-07-17T18:00:00Z",
    "finished_at": "2026-07-17T18:00:32Z",
    "resources_applied": 1,
    "resources_failed": 0,
    "resources_still_unknown": 0
  }
}
```

### Hash-chained, two ways, one new domain

Like a Proposal, an apply record's `id` is a content hash — domain-prefixed
SHA-256 (`ubx:apply:v1\n`, same construction as `hashDomainPrefix`, its own
distinct domain so an apply record's hash can never collide with a
proposal's, or with any other object's, over the same canonical bytes),
excluding exactly `id` itself (the only self-referential field — an apply
record carries no `acceptance`/`status` fields of its own the way a
Proposal does, since it never needs a separate acceptance step; it *is* the
evidence, not something layered on top of one).

Two independent chain links, not one:

- **`proposal`** — the accepted `drift_revert` proposal's own `id`. This is
  the link "which proposal did this attempt execute," not a position in any
  chain.
- **`parent`** — the previous *sealed* apply record's `id`, for the *same*
  proposal. `""` for a proposal's first ship attempt. **Records are
  append-per-attempt: a re-run creates a new apply record chained to the
  prior one via `parent`, never edits an already-sealed one.** This mirrors
  `Proposal.Parent`'s own per-stack chain, one level down: where a stack's
  ledger chain is proposals chained by stack, one proposal's *apply history*
  is apply records chained by proposal.

### Sealed vs. live: why an apply record's `id` cannot exist from the start

Every other content-hashed object in this document (Proposal) is complete
and immutable from the moment it's first written — its hash is computed
once, over its full final content, before the first byte ever touches disk.
An apply record cannot work that way, and this is a deliberate divergence,
not an oversight: **THE invariant** driving the whole executor design
(docs/executor.md) is that a resource's state transition must be durably
persisted *before* the risky provider call it precedes (`in_flight` written
before `ApplyResourceChange` is called) — which means the apply record's
content necessarily accretes, transition by transition, over the course of
one running attempt. Its content isn't fixed, so its hash isn't fixed,
until the attempt reaches a terminal outcome.

Consequently: the on-disk filename during a live attempt is
`<proposal-id>.attempt-<N>.apply.json` — a deterministic name assigned
*before* content exists (`N` a monotonic per-proposal attempt counter,
assigned under the same ledger lock `Append` already uses, see
docs/executor.md's "double ship invocation racing" case), never a content
hash. `id` is populated, and the record is renamed/finalized, only once
`summary` is written and the attempt is sealed. A reader encountering a
`.apply.json` file with no `id` field yet is looking at an in-progress
attempt, not a corrupt one; a crash mid-attempt leaves exactly this
half-written state on disk, which is expected and handled (see the
adversarial program, docs/executor-adversarial.md), never silently
resumed by guessing.

### `Proposal.status` is never rewritten — "applied"/"partially_applied" are reported, not stored

`docs/schema.md`'s own draft Proposal shape has always listed `applied` as
a legal `status` value (`"status": "draft | refined | accepted | applied |
stale | rejected"`), and this session adds `partially_applied` alongside
it. But `core.Ledger.Append` enforces — structurally, not just by
convention — that **ledger entries are immutable once written**
(`ErrDuplicateProposal`; there is no update path anywhere in this codebase
for a proposal already on disk). Those two facts would conflict if
"status may move to applied" meant rewriting the stored `.prop.json`
file's own `status` field after the fact.

It doesn't. The stored proposal file's `status` is fixed forever at
`Accept`-time (`accepted`, for everything this codebase generates today)
and is **never** rewritten to `applied`/`partially_applied` in place —
doing so would mean mutating a hash-chained ledger entry, which nothing
else in this system ever does. Instead, `applied`/`partially_applied` are
**derived, reported values**: any consumer wanting a proposal's effective
status (`ubx why`, `ubx status`, `ubx ship` itself) computes it by walking
`ledger/applies/` for that proposal's `id`, taking the most recent sealed
apply record's `summary.outcome`, and folding it over the stored
`accepted` status — the same "immutable history, current truth computed by
folding over it" posture `core.FoldState` and `core.Ledger.Chain` already
use elsewhere in this codebase, applied one level up. **The evidence lives
in the apply record; the proposal file's own `status` field is not the
evidence and is never asked to be.**

### Redaction applies here too

`provider_result` (the attributes `ApplyResourceChange` returns) is exactly
as capable of carrying a live secret as `ReadResource`'s own observed state
— it comes from the same provider, over the same wire protocol, describing
the same resource. It MUST be passed through `provider.Redact` (the same
schema-`Sensitive`-flags-plus-override-table union UBI-23/24 already built)
before ever being written into an apply record, using the same per-ledger
salt (`.ubx/salt`). No new redaction mechanism is needed or introduced —
this is a reuse, not an amendment to how `$redacted` itself works.

### No `schema_version` bump on `Proposal`

Everything above is either an entirely new object family (`ApplyRecord`,
own `schema_version`) or a purely additive `status` enum value
(`partially_applied` — `draft`/`refined`/`accepted`/`applied`/`stale`/
`rejected` were already legal values in the schema's own draft; adding one
more to the documented set changes no existing proposal's meaning, exactly
the same reasoning as every additive amendment above). Nothing about
`Proposal`'s own hashed-content shape changes.

### Amendment: intent files and resolved `change` proposals (2026-07-17, UBI-27)

`kind: "change"` has been a legal `Proposal.Kind` enum value since this
document's very first draft, never produced by anything until now
(docs/resolver.md — Resolver v1). This amendment pins two things: the
hand-authored input format the resolver consumes, and the exact shape of
the resolved output it produces (closing real gaps the original IR-node
draft, at the top of this document, left open).

#### The intent file: `ubx:intent/v1`

Deliberately machine-shaped — the pretty frontends (diagram/markdown/SDK/
LLM-authored intent) are explicit future phases (docs/architecture.md's
component map #7/#10); this format exists to be emitted by a resolver
session's own tests today and by a real frontend later, not hand-typed by
an end user in production.

```json
{
  "schema_version": 1,
  "kind": "ubx:intent/v1",
  "stack": "payments",
  "intent": {
    "summary": "provision a read replica for the payments database",
    "sources": [{ "kind": "manual_edit", "ref": "PR #412" }]
  },
  "resources": [
    {
      "type": "aws_db_instance",
      "name": "payments-db-replica",
      "op": "create",
      "config": {
        "instance_class": "db.t3.medium",
        "replicate_source_db": { "$ref": { "to": "payments.aws_db_instance.payments-db.id" } },
        "master_password": { "$secret": { "backend": "aws_secrets_manager", "path": "payments/replica-password" } }
      }
    },
    {
      "type": "aws_db_instance",
      "name": "payments-db",
      "op": "modify",
      "config": { "instance_class": "db.t3.large" }
    }
  ]
}
```

- **`intent`** reuses `Proposal.Intent`'s own shape exactly (`summary`,
  `sources[]`) — no new intent-evidence convention.
- **`resources[].op`** is `"create"` or `"modify"`, always explicit, never
  inferred from ledger presence — a real design choice, see
  docs/resolver.md's own "`op`: explicit, not inferred" section for why
  (inferring it would make "modify intent whose target isn't in the
  ledger," docs/resolver-adversarial.md's own required row, uncatchable —
  the resolver would just silently treat it as a create instead).
  Validated at resolve time: `create` requires the address to be absent
  from the ledger's `FoldState`; `modify` requires it to be present.
- **`resources[].config`** is the resource's full desired end-state
  (never a hand-computed before/after diff) — for `modify`, the resolver
  diffs this against `FoldState` via the existing `diffAttributes`
  (already shared by `GenerateProposal`/`GenerateRevertProposal`), the
  same mechanism drift detection already uses, now a third caller of it
  rather than a new one.
- **`config` values** may be plain JSON scalars/objects/arrays (concrete),
  or one of two new **input-only** markers, resolved away and never
  appearing in the output proposal:
  - **`$ref`** — `{ "$ref": { "to": "<address>.<path>" } }`, an intra-stack
    reference (docs/resolver.md's own resolution rules: substituted with a
    concrete literal, or a `$computed` marker, depending on whether the
    referenced attribute is schema-`Computed`).
  - **`$cross`** — `{ "$cross": { "ledger_dir": "...", "to": "<address>.<path>" } }`,
    a cross-stack reference, resolved against the neighbor ledger's own
    `FoldState` (docs/resolver.md's own cross-stack section). `ledger_dir`
    is an explicit filesystem path — this does not resolve
    docs/schema.md's own still-open "cross-stack workspace index format"
    question (see "Open questions," below); it's v1's own simple, explicit,
    sufficient answer for now, same posture v1 XCL's own sibling-directory
    convention already had. **Corrected during implementation** (UBI-27
    session 2, found by actually writing the resolver, not assumed correct
    from the design doc alone): the session-1 draft of this shape had a
    separate `"stack"` field alongside `"path"`, which never actually named
    the target resource's own `type`/`name` at all — structurally
    incomplete. Fixed to reuse `$ref`'s own `to` shape exactly
    (`<stack>.<type>.<name>.<path>`), with `ledger_dir` as the one
    genuinely new field — consistent with `$ref`, not a second convention.
  - Existing `$secret`/`$ephemeral` markers (already drafted in this
    document's own founding "IR — resource node" section) are used at the
    **envelope** level exactly as originally drafted — no shape change
    there. **Correction (2026-07-28, UBI-33/34):** this bullet originally
    also claimed no change to `$secret`'s own *inner* shape, which was
    false — the founding draft's inner shape (`{"ref": "..."}`) was never
    actually what any real worked example used; `{"backend", "path"}` was,
    starting with this same UBI-27 amendment's own intent-file example
    above. `core/resolver`'s real code was, and still is, fully opaque to
    the inner object either way (see the founding draft's own corrected
    note, above) — the inconsistency was between two prose passages in
    this document, not a behavior bug, found while implementing
    `@ubx/sdk`'s `secret()` constructor against this document rather than
    against the real resolver code, and reconciled here rather than left
    for the next reader to independently rediscover.

#### `Delta.Creates`' full node shape, pinned for real

The original IR-node draft (top of this document) sketched a much richer
shape (`schema_version`, `kind`, `provider`, `refs`, `lifecycle`) than what
`adoption`/`drift_adopt` proposals have ever actually produced
(`core.GenerateProposal`: `{stack, type, name, state}` — record-only,
never needed dependency info). A `change` proposal's own creates genuinely
need dependency information `adoption` never did, but not the full
original sketch either — `lifecycle` is superseded by apply records
(UBI-26: a proposal's own status is never rewritten; evidence lives in the
apply record, not in a per-node lifecycle field), and `schema_version`/
`kind`/`provider` are redundant with information the outer `Proposal`
already carries. The pinned shape, additive alongside (never replacing)
adoption's own `state`-keyed one:

```json
{
  "stack": "payments",
  "type": "aws_db_instance",
  "name": "payments-db-replica",
  "config": { "...": "resolved: concrete/$computed/$secret/$ephemeral values, never $ref/$cross" },
  "depends_on": ["payments.aws_db_instance.payments-db"]
}
```

- **`config`** replaces `state` for a resolver-produced create (`state`
  describes what a resource *already, concretely* has — adoption's whole
  point; `config` describes what's being *submitted* to create it, which
  may include `$computed` placeholders `state` never needed to represent).
  Adoption's own `state`-keyed shape is completely unchanged.
- **`depends_on`** is an explicit list of canonical addresses (`Address.String()`
  form) — not inferred from array position, even though the *stored* array
  order also reflects dependency order (docs/resolver.md's own "dependency
  graph" section: array order is what the executor actually walks;
  `depends_on` is the authoritative, explicit, position-independent record
  of why). A `Modification` entry (`delta.modifies`) MAY also carry
  `depends_on`, for the same reason — an existing resource's own update
  can depend on a sibling create in the same batch (e.g. referencing a
  newly created resource's computed ID). This is a purely additive field
  on the already-pinned `Modification` shape (docs/schema.md's own
  "Delta element shapes — PINNED" section) — no re-pin, no version bump.

#### Cross-stack pin evidence: a new `resolution.inputs[]` kind

`resolution.inputs[]` (already a flexible, extensible list of "what this
proposal was resolved against") gains a new `kind`: `"cross_stack_pin"`,
alongside the existing `"live_state"`:

```json
{
  "kind": "cross_stack_pin",
  "resource": "networking.aws_vpc.main",
  "observed_hash": "sha256:<hex, of the resolved value pulled from the neighbor's FoldState>",
  "pinned_head": "<the neighbor ledger's Head() at resolve time>",
  "ledger_dir": "<the neighbor's own ledger directory, from $cross.ledger_dir>"
}
```

`pinned_head` and `ledger_dir` are the two genuinely new fields
(`ResolutionInput` gains both, optional, populated only for
`cross_stack_pin` entries) — purely additive, no `schema_version` bump,
same reasoning as every prior amendment to this struct (`lookup`,
`provider_checksum`). `ledger_dir` was found missing from the original
draft of this amendment while actually implementing it (`core/resolver`,
UBI-27 session 2): re-verifying a pin needs to know *where* to re-derive
the neighbor's current head from, and nothing else in a resolved proposal
records that. This is what activates neighbor-advance staleness for real:
re-deriving the neighbor ledger's current `Head()` (via `ledger_dir`) and
comparing against `pinned_head` catches "the neighbor moved since this was
resolved" the same way `VerifyFreshness` already catches "live cloud state
moved since this was resolved," one level up (a ledger, not a cloud
resource). `core/resolver.VerifyPins` implements exactly this re-check,
hermetically tested; wiring it into `ubx accept` is later CLI-session
work, not this one's.

#### ~~Validation: `change` proposals never carry destroys~~ — superseded, UBI-30

~~New propose-time structural rule (`core.Validate`, alongside the existing
per-kind switch): a `KindChange` proposal MUST have `len(delta.destroys) ==
0` and `blast_radius.destroys == 0` — unconditionally, not just "zero for
now" — matching docs/resolver.md's own v1 scope line (destroys are out of
scope entirely, not merely unproduced by today's resolver).~~ This rule
held from UBI-27 until this session; see "Amendment: destroys" below for
the rule that replaces it. `blast_radius.creates`/`.modifies` MUST equal
`len(delta.creates)`/`len(delta.modifies)` exactly — a `change` proposal's
blast radius is real (same posture `drift_revert` already established:
accepting one is a decision to actually change cloud, not a record of
something that already happened) — this half is unchanged and still
enforced.

#### No `schema_version` bump

Everything above is either a new, self-contained object family (the intent
file, its own `ubx:intent/v1` `kind` tag, never itself hashed or stored in
the ledger — it's the resolver's *input*, not ledger content) or purely
additive fields on already-pinned shapes (`Modification.depends_on`,
`ResolutionInput.pinned_head`, `Delta.Creates`' new but parallel `config`
key). Nothing about `Proposal`'s own ratified hashed-content shape, domain
prefix, or canonicalization rules changes.

### Amendment: apply-record lookup key + Fleet discovery (2026-07-17, UBI-29)

UBI-27 closed with one named, unfixed gap (STATE.md, docs/resolver.md and
docs/executor.md's own "Out of scope" entries): a shipped `change`
proposal's created resources are correctly applied and durably recorded
in their own apply record, but invisible afterward to `ubx status`/`ubx
why <address>`/a future `ubx scan`. `core.Ledger.Fleet` (what `status`
walks), `ProposalsForAddress`/`LastObservedHash`/`LastObservationTime`
(what `why <address>` and CloudTrail attribution key off), and
`FoldState` (what `scan`/`status --drift` diff live reality against) all
discover a resource's existence exclusively via a
`resolution.inputs[].resource` entry or `Delta.Creates`' adoption-shaped
`state` key — and a `change` proposal's own create populates neither: it
was never *observed*, and its real identity isn't known until `ship`
applies it, well after the proposal's content hash is sealed, so nothing
could retroactively add either one.

#### `ResourceApply` gains `lookup`

```json
{
  "address": { "stack": "payments", "type": "aws_sqs_queue", "name": "chain-a" },
  "transitions": [ "...": "unchanged" ],
  "provider_result": { "id": "https://sqs.../ubx-ubi27-chain-a", "url": "...", "...": "..." },
  "lookup": { "id": "https://sqs.../ubx-ubi27-chain-a" }
}
```

Recorded explicitly, at ship time, the moment a create's `ApplyResourceChange`
call succeeds — never derived on demand by a later reader. This is a
deliberate bias, not the only option considered: Fleet/why/status could
instead re-derive a lookup key from `provider_result` every time they read
one, with no new field at all. The **Slice 3 lookup-key lesson**
(docs/schema.md's own "Amendment: persist resource lookup key," UBI-7
follow-up — the same reasoning that put `resolution.inputs[].lookup` on
the ledger in the first place, rather than re-deriving a scan's lookup key
from the resource's own state every time it was needed) applies again
here unchanged: re-reading a resource must never depend on derivation at
need-time. `lookup` is `{"id": "<value>"}` — every real provider schema
this codebase has touched declares an `id` attribute as the resource's own
primary identifier (`core/lookuphints`' own stored table is about a
*misleading alternative* key a user might reach for instead of `id`, never
about `id` itself being insufficient — see `lookupHintText`'s own doc
comment). If `provider_result` has no non-empty `id` at all, `lookup` is
left unset — an honest gap (the same "unreadable: no lookup key
recorded" status `ubx status --drift` already reports for any
lookup-less resource), never a guessed key.

#### Fleet/why/status/scan: apply records as a second discovery source

`core.Ledger.Fleet`, `ProposalsForAddress`, `LastObservedHash`,
`LastObservationTime`, and `FoldState` are all extended, identically: for
a `KindChange` proposal's own `Delta.Creates` entries (recognized by their
`config` key, `Delta.Creates`' change-proposal shape — never confused with
adoption's `state`-keyed one), fold that proposal's own apply records
(`Ledger.ApplyAttempts`) for the resource's **own** most recent transition.
Discoverable if and only if that resource's own last transition is
`applied` — **independent of whether the enclosing multi-resource
`ApplyRecord` itself has been sealed**. A resource's own completion and its
attempt's overall summary are different things: `core/executor`'s own
`foldResourceHistory` already established (UBI-27) that a resource can be
genuinely, durably `applied` — real `provider_result`, real identity —
while sibling resources in the very same unsealed attempt are still
pending, in-flight, or failed after a `kill -9`. Gating on "attempt
sealed" would incorrectly hide a resource that is, in the real world,
already fully created; gating on "this resource's own last transition is
`applied`" is the correct and sufficient check, and is exactly what
prevents a half-created resource (docs/resolver-adversarial.md-style row:
`kill -9` mid-create) from being surfaced as watchable before it's
actually done — it simply never reaches `applied` in the first place, no
special-casing needed.

An apply record predating this amendment (no `lookup` recorded on its
`ResourceApply` entries — every real apply record shipped before this
session) is handled gracefully, not as an error: the same fold falls back
to deriving `{"id": ...}` from `provider_result` directly, exactly the
logic `shipCreate` itself now runs at ship time. This is not a
contradiction of "never depend on derivation at need-time" above — that
principle governs how *new* ship runs record data going forward; tolerating
an old, already-sealed record via a best-effort read-time derivation is an
ordinary migration/compatibility concern, the same posture `ResourceApply`
itself already takes toward any struct field a truly ancient record
predates (absent, zero-valued, never a hard error). If `provider_result`
itself has no derivable `id` either (a genuinely old or malformed record),
the resource is honestly reported as lookup-less, same as above.

#### No `schema_version` bump

`ResourceApply.lookup` is a purely additive, `omitempty` field — the same
posture every prior additive amendment to this document has taken
(`ResolutionInput.lookup`/`provider_checksum`/`pinned_head`/`ledger_dir`,
`Modification.depends_on`). Nothing about `ApplyRecord`'s own hash-relevant
shape, domain prefix, or canonicalization changes; `canonicalApplyRecordBytes`
already canonicalizes generically (no fixed field enumeration to update).

### Amendment: destroys (2026-07-17, UBI-30)

Phase 2 continues: destroys, the executor's last verb. Design only, this
session — docs/resolver.md's own "Amendment (2026-07-17, UBI-30)" pins the
intent-file/orphan-protection half; this amendment pins the ratification
half (the wire shape, its validation, and the tombstone posture); docs/
executor.md's own amendment pins execution; docs/destroys-adversarial.md
pins the required-outcome program. No code lands with this session; every
`core.Validate`/struct change named below is session 2+ implementation
work of the same ticket.

#### `Delta.Destroys`' element shape, re-pinned — a `schema_version` bump

The original "Delta element shapes — PINNED (2026-07-10)" section fixed
`delta.destroys`' element as a bare `Address` (`{stack, type, name}`). That
shape is superseded — docs/resolver.md's own amendment explains why a
destroy needs to carry more than an address (a human signing away a
resource needs to see what's being lost, inline, not a hash to separately
chase down) and why ordering needs to be explicit, the same way
`Modification.DependsOn` already is:

```json
{
  "address": { "stack": "payments", "type": "aws_db_instance", "name": "old-payments-db" },
  "state": { "...": "the resource's full FoldState-folded config at resolve time -- what will be lost" },
  "depends_on": ["payments.aws_db_instance.replica-of-old"]
}
```

- **`address`** — unchanged in shape (`Address`), now nested rather than
  being the whole element.
- **`state`** — the resource's complete folded state, the same shape
  `adoption`/`drift_adopt`'s own `Delta.Creates[].state` already carries
  (record-only, concrete, no `$computed`/`$ref` markers — a destroy target
  is by definition an already-ledgered, already-concrete resource,
  `FoldState`'s own postcondition). Deliberately the *whole* state, not a
  changed-attributes-only diff the way `Modification.Before`/`.After` are —
  see docs/resolver.md's own reasoning for why that economy doesn't apply
  here.
- **`depends_on`** — reuses `Modification.DependsOn`'s exact field name and
  meaning ("this element's own operation must not execute before every
  named address's own operation, in this same proposal, has completed") —
  populated by docs/resolver.md's own orphan-protection walk with the
  **reverse**-edge set (which surviving resources currently depend on this
  destroy target), not the forward set a create/modify's own `depends_on`
  would carry. The meaning of the field never changes across creates,
  modifies, and destroys — only which edge set populates it does, and that
  difference is exactly what makes "destroys execute in reversed order"
  fall out of one topological walk instead of needing a second mechanism.
  See docs/executor.md's own amendment for the walk itself.

**This is a hashed-content shape change** (`Delta.Destroys`' own element
type), and per this document's own hashing ratification below ("Any
further change to hashed-content shape... requires a `schema_version` bump
and an explicit migration path"), `core.SchemaVersion` bumps from `1` to
`2` the moment destroy support ships (session 2+ code, not this session).
**The migration cost is genuinely unusual — close to zero, checked, not
assumed:** `core.Validate` has forbidden a non-empty `delta.destroys` for
*every* proposal kind this codebase has ever produced, unconditionally,
since before this pinned shape even existed (`validateKind`,
`core/validate.go`) — there is no real ledger entry anywhere, in this
project's own history or in any deployment it's ever had, with a populated
`delta.destroys` under the old bare-`Address` shape to migrate. The
version bump exists on principle (a hashed array-element shape changed,
full stop — the rule doesn't carve out an exception for "but nothing used
it yet") and to protect any external tooling that might have been built
against the original 2026-07-10 draft shape, not because a real migration
script is needed for this codebase's own ledgers.

#### New `resolution.inputs[]` kinds: `destroy_target`, `cross_stack_orphan_check`

Mirroring `delta.modifies`' own existing rule (every modify needs a
corresponding `resolution.inputs` entry proving its "before" was actually
observed): every `delta.destroys` entry requires a matching
`resolution.inputs` entry, a new `kind`:

```json
{
  "kind": "destroy_target",
  "resource": "payments.aws_db_instance.old-payments-db",
  "observed_hash": "sha256:<hex, of the same full state recorded in delta.destroys[].state>",
  "lookup": { "id": "old-payments-db" }
}
```

`observed_hash` gives the same "provable against what was actually
observed, not merely asserted" guarantee `delta.modifies` already has;
`lookup` is required (not merely `omitempty` the way `ResolutionInput.Lookup`
is for `live_state` entries) because the executor's freshness recheck and
reconcile-by-query — both mandatory for every destroy attempt, docs/
executor.md's own amendment — have no other way to find the resource
again. **Enforced as propose-time validation**, extending
`validateModifiesHaveResolutionInputs` (renamed in code to reflect it now
covers both arrays, or given a sibling function — an implementation
decision for session 2+, not fixed here) the same way: a `delta.destroys`
entry with no matching `destroy_target` resolution input, or one with an
empty `observed_hash` or `lookup`, is rejected before it can be hashed.

The second new kind, `cross_stack_orphan_check`, is **not** required —
it's evidence, not a claim of correctness the resolver can't actually back:

```json
{
  "kind": "cross_stack_orphan_check",
  "resource": "payments.aws_db_instance.old-payments-db",
  "status": "not_performed | checked_clear",
  "checked_ledger_dirs": ["../networking/ledger"]
}
```

`status: "checked_clear"` means every `ledger_dir` in docs/resolver.md's
own `known_dependents` input was walked and none pinned this address;
`"not_performed"` means `known_dependents` was empty or omitted — the
resolve still succeeds (cross-stack orphan protection is best-effort by
design, docs/resolver.md's own reasoning), but the gap is recorded as
honest evidence a human reviewing the proposal can see, never silently
absent. If a named neighbor's ledger *does* pin this address, resolve
fails hard instead (docs/resolver.md's "Orphan protection" section) — no
`cross_stack_orphan_check` entry is ever recorded for a destroy that didn't
happen; there is nothing to record evidence about.

#### Validation: destroys are now legal for `change` proposals

Supersedes the struck-through section above. A `KindChange` proposal MAY
now carry `delta.destroys`; `blast_radius.destroys` MUST equal
`len(delta.destroys)` exactly — the same "a change proposal's blast radius
is real" posture already governing `.creates`/`.modifies`. Every
`delta.destroys` entry's `address` MUST be present in `FoldState` at
resolve time (docs/resolver.md's own resolve-time validation) — this is a
resolver-side check, not a `core.Validate` one (`core.Validate` has no
`StateReader`/ledger access; it validates proposal-internal consistency
only, the same boundary every other kind-specific rule in this file
already respects).

#### Accept-time friction: `--confirm-destroys`

The first real invariant with teeth this codebase gives an operator,
distinct from every other check in this document (which are all either
structural validation or freshness/staleness detection — things the
system itself verifies): **`ubx accept` refuses to accept any proposal
whose `blast_radius.destroys > 0` unless invoked with an explicit
`--confirm-destroys` flag** — hardcoded in v1, not policy-engine-driven
(docs/resolver.md's own policy-stub hook stays an empty slice for
everything named in this amendment too; a real policy engine, component
map #9, generalizes this into a configurable rule later, but v1 ships the
narrow, hardcoded version rather than waiting on a policy engine that
doesn't exist yet). This is deliberately **friction**, not validation —
the proposal is already fully valid, resolved, orphan-checked, and
fresh; `--confirm-destroys`'s only job is making sure a human actually
meant to accept something with teeth, the same spirit as a cloud
console's own "type the resource name to confirm deletion" pattern,
adapted to a CLI's own idiom (a flag, not an interactive prompt — `ubx`'s
other commands are already scriptable/non-interactive by convention, and
this shouldn't be the one exception). Missing the flag is a hard refusal,
exit code in the same "actionable finding" tier `resolver.ErrCrossStackPinStale`
already occupies — never a warning that lets acceptance proceed anyway.

#### Reconciliation, reused: the pre-attempt freshness check disambiguates a post-timeout read

No new field on `ResourceApply`/`ApplyRecord` is needed for this — a
genuine reuse, not an amendment to either struct's shape. `ResourceApply.Reconciliation`
(docs/schema.md's own "Amendment: apply records," UBI-26) has, until now,
only ever been populated *after* an `unknown_post_timeout`. For a
`delta.destroys` resource specifically, docs/executor.md's own amendment
extends its use one step earlier: the mandatory pre-attempt freshness
recheck (every resource gets one before `in_flight`, docs/executor.md's
existing "Freshness" section, unchanged) is itself recorded as a
`ReconciliationAttempt` for a destroy target, with `Outcome` one of three
new legal values — `present_matches` (proceed to `in_flight`),
`present_drifted` (refuse, terminal for this attempt — docs/executor.md's
amendment), or `absent` (short-circuit straight to a terminal
`already_absent` outcome, described below, never reaching `in_flight` at
all, since there's nothing to call `ApplyResourceChange` against). This
pre-check entry is what later disambiguates an otherwise-ambiguous
not-found read from post-timeout reconciliation: a `destroyed` outcome is
only ever recorded when the *immediately preceding* reconciliation entry
for the same resource was `present_matches` — proving the resource
existed, matching its signed state, right before this attempt, so its
absence now is attributable to this attempt and not to some earlier,
unrelated disappearance. `Outcome`'s existing legal values (`applied` |
`failed` | `inconclusive`) gain `destroyed` | `already_absent` alongside
them — purely additive to a free-form string field, no Go struct change,
same posture as every other additive amendment in this document.

#### Tombstone posture: permanent history, terminal record, nothing erased

A destroyed address's own proposal chain — genesis (adoption or a
change-proposal create) through every drift/modify in between, ending at
the accepted destroy proposal — is never rewritten, never removed, and
never collapsed. The destroy proposal is that chain's **terminal record**:
`ubx why <address>` continues to render the complete biography, oldest to
newest, exactly as it does today for any other address (docs/schema.md's
own "`Proposal.status` is never rewritten" section already established
this posture for a proposal's own *status*; this extends the same
"immutable history, current truth computed by folding over it" discipline
to a resource's entire existence, not just one proposal's derived state).
Nothing in `core.Ledger.Append`'s own append-only contract changes to make
this true — a destroy proposal, and the apply record that ships it, are
ledger entries exactly like any other, subject to the exact same
immutability `ErrDuplicateProposal` already enforces.

**`FoldState` folds a fully-destroyed address back to absent** — this is
the one real behavioral extension this posture requires, named explicitly
rather than left ambiguous: once a `delta.destroys` entry's own apply
record reaches a sealed, terminal `destroyed` or `already_absent` outcome
(and that is the address's own *most recent* transition — the same
"per-resource, not per-attempt" gating principle docs/schema.md's UBI-29
amendment already established for shipped creates, reused unchanged, not
reinvented for a third time), `FoldState(addr)` reports the resource does
not exist. This is what a "tombstone" means here, the same sense a
tombstone carries in any append-only/log-structured store (Cassandra's
own usage is the direct analogy): a permanent marker recording that a
deletion happened, retained forever in history, while the *live* view
built by folding over that history correctly reports "gone." This is also
what makes docs/resolver.md's own `op: "create"` validation
(`FoldState`-absent required) behave correctly for a re-created resource
under the same `(stack, type, name)` address after a genuine destroy —
without this fold, a destroyed address would incorrectly refuse every
future create against it forever, which is not what "destroyed" should
mean. Whether `ubx why <address>` renders a second genesis-through-tombstone
lifecycle, if one is later created under the same address, as one
continuous chain or as two visually distinct lifecycles sharing one
address is a real, open presentation question — named here rather than
silently assumed either way, left for the session that actually implements
`ubx why`'s rendering of this case (not blocking `FoldState`'s own
correctness, which doesn't depend on the answer).

#### `schema_version` bump: exactly what changes

`Delta.Destroys`' element shape (`Address` → `{address, state, depends_on}`)
is the one change requiring `core.SchemaVersion`'s bump to `2`. Everything
else in this amendment is additive by the same reasoning every prior
amendment in this document has used: two new `resolution.inputs[].kind`
values (`destroy_target`, `cross_stack_orphan_check`), two new
`ReconciliationAttempt.Outcome` string values, and a CLI-layer acceptance
gate (`--confirm-destroys`) that touches no hashed-content shape at all.
None of the canonical hashing rules themselves change (domain prefix,
exclusion list, number encoding) — only the ratified array-sort rule's own
target shape does, which is exactly the class of change the ratification
below already anticipates needing a version bump for.

### Amendment: the `provider` field returns — no longer redundant (2026-07-18, UBI-43)

The founding IR-node draft (top of this document) sketched a `provider:
{source, version}` field on every resource node. `Delta.Creates`' own
pinning (UBI-27, above) dropped it as "redundant with information the
outer `Proposal` already carries" — true at the time, since every verb
launched exactly one provider per invocation, so which binary executed a
given node was never in question; it was whichever one the CLI was told
to use. **Multi-provider stacks (docs/architecture.md §Multi-provider
stacks) break that invariant**: a single `change` proposal can now name
resources whose types are owned by different provider binaries entirely
(`aws_db_instance` + `helm_release` in one proposal, one signed unit).
Which binary executes which node is real, resolver-decided information
again — the same category of fact `depends_on` already is: computed, not
authored, and worth a human reviewing and signing off on, because a wrong
inference (the resolver picking the wrong provider for an ambiguous type)
is exactly the kind of mistake this project's whole thesis exists to catch
before it reaches `ubx ship`.

Reinstated, unchanged from the founding draft's own shape, on all three
delta element kinds — `Delta.Creates`, `Modification` (`delta.modifies`),
and `Delta.Destroys`' element (symmetry: a destroy needs to know which
provider to call exactly as much as a create does):

```json
{
  "stack": "payments",
  "type": "aws_db_instance",
  "name": "payments-db-replica",
  "provider": {"source": "registry.terraform.io/hashicorp/aws", "version": "6.60.0"},
  "config": { "...": "unchanged" },
  "depends_on": ["payments.aws_db_instance.payments-db"]
}
```

**Resolver-populated, never hand-authored** — the intent file's own
`resources[]`/`destroys[]` entries never carry a `provider` field
themselves, the same "computed, not authored" posture `depends_on` already
has. The one narrow exception: an intent file MAY set a same-shaped
`"provider": {"source": "..."}` hint directly on an individual `resources[]`
entry, consulted *only* to break a genuine type-ownership ambiguity
between two or more declared providers that both claim the same type —
ordinarily absent, and refused at resolve time if the named source isn't
one of the stack's own declared `providers` (docs/architecture.md's own
config-map). See docs/resolver.md's own amendment for the full
type→provider inference algorithm this field is the recorded output of.

**No `schema_version` bump.** Purely additive, the same reasoning as every
prior additive amendment in this document (`lookup`, `provider_checksum`,
`Modification.depends_on`): every proposal recorded before this amendment
was resolved against exactly one provider per the single-provider
invariant that held at the time, so an absent `provider` field on an old
proposal is never ambiguous — it unambiguously means "the one provider
that CLI invocation was given," recoverable from context even though it
was never written down. A reader doesn't need to migrate anything to keep
interpreting old proposals correctly; the field is simply absent where it
was always implied. Hashing: `provider` participates in the canonical hash
like any other content field — no exclusion, no special treatment — which
means altering a signed proposal's own provider assignment after the fact
(without a fresh resolve/accept) is caught exactly like altering any other
field would be.

### Amendment: intent-provider drafts — ambiguity content + two new `intent.sources[].kind` values (2026-07-27, UBI-41)

> **Producer removed, wire shape still real (UBI-224, 2026-09-01).** The
> `intentprovider` package that used to WRITE the fields below is gone,
> along with markdown as an authoring medium. `assumptions`/`defaults`/
> `questions` are not drafting-only, though: any intent/v1 producer,
> hand-written or SDK, can still populate them, and `ubx plan`'s own
> show_defaults rendering still reads them regardless of source. The two
> `intent.sources[].kind` values stay real, read-only, for the same
> reason `docs/intent-provider.md`'s own superseded notice gives.

Design only, session 1 of UBI-41 — no code lands with this amendment (see
docs/intent-provider.md, docs/plan.md's own wedge subsection for the
session breakdown). Pins the wire-format half of docs/intent-provider.md's
own "ambiguity as visible content" design center — the intent provider's
LLM-authored draft is exactly `ubx:intent/v1` (docs/schema.md's UBI-27
amendment, above) plus the additive fields below, riding the identical
`Proposal.Intent` struct a hand-written intent file's own `intent` object
already occupies, so this content survives unchanged through
`resolve`/`accept` into the final hashed, signed proposal — never a
separate, unsigned side-channel.

#### `Proposal.Intent` gains three new, optional, array fields

```json
{
  "intent": {
    "summary": "...",
    "sources": [ "...": "unchanged shape, plus two new kind values below" ],
    "assumptions": [
      { "text": "...", "affects": ["<address>.<path>", "..."] }
    ],
    "defaults": [
      { "text": "...", "affects": ["<address>.<path>", "..."] }
    ],
    "questions": [
      { "text": "...", "affects": ["<address>.<path>", "..."], "blocking": true }
    ]
  }
}
```

- **`assumptions[]`** — an explicit interpretive choice the intent
  provider made where the source document was genuinely ambiguous.
- **`defaults[]`** — a gap the source document left unaddressed
  entirely, filled from context rather than invented from nothing. A
  distinct field from `assumptions[]`, not a synonym — docs/intent-provider.md's
  own "The mechanism" section states the review-posture difference this
  split exists to preserve.
- **`questions[]`** — an unresolved tension (a genuine contradiction, or
  an ambiguity too open-ended to responsibly guess at) the draft still
  had to produce *some* concrete resolution for. `blocking` is a
  **review-affordance field only** — it carries zero resolver-side
  enforcement; `core.Validate`/`core/resolver` never inspect it, never
  refuse a proposal because of it. See docs/intent-provider.md's own
  "Component 3" section for why an auto-refusing design was considered
  and rejected.
- **`affects`** on all three is a list of canonical address+path strings
  (`<stack>.<type>.<name>.<path>` — the identical dot-path convention
  `Modification.Before`/`.After` and `$ref`'s own `to` field already use),
  never a free-text pointer — so a review surface can highlight the
  exact config value an assumption/default/question is about.
- **Origin-agnostic by construction.** Nothing about this shape is
  specific to an LLM — a hand-written intent file MAY populate these
  fields too (an author noting their own assumption explicitly), and a
  resolved proposal produced by any resolver session before this
  amendment simply has all three fields empty/absent, exactly the same
  "absent means it was never applicable, not that something is missing"
  posture the `provider` field amendment (UBI-43, above) already
  established for the identical reason.

#### Two new `intent.sources[].kind` values

Alongside the existing `dialogue`/`manual_edit`/`issue`/`cloudtrail`/
`gcp_audit` kinds (docs/schema.md's own founding draft and UBI-10/UBI-21
amendments):

- **`document`** — `{ "kind": "document", "ref": "<repo-relative path>",
  "content_hash": "sha256:<hex>" }`. The authoring markdown file itself —
  docs/architecture.md's own "Authoring mediums... always live in git as
  repo assets... proposals pin them by content_hash" rule, made concrete
  for md for the first time. `content_hash` is computed over the **raw,
  unredacted** file exactly as committed — never the redacted copy
  actually transmitted to the intent provider (docs/intent-provider.md's
  own "Secret material in a doc" section states why these are two
  deliberately distinct byte sequences, never conflated).
- **`intent_provider`** — `{ "kind": "intent_provider", "ref":
  "<adapter>:<model>", "content_hash": "sha256:<hex>" }`. Records which
  adapter and model produced the draft, and pins the adapter's own raw
  structured-output response as tamper-evident audit content — evidence
  of provenance, exactly like `dialogue`/`manual_edit` already are, never
  an enforced binding (a human editing the draft file before `ubx
  resolve` is legitimate and expected; this source's own `content_hash`
  simply continues to name what the AI actually said, unchanged by a
  later human edit, the same way a `manual_edit` source's `content_hash`
  doesn't move if the underlying PR is later amended).

No `schema_version` bump — purely additive, the same reasoning as every
prior additive amendment in this document (`lookup`, `provider_checksum`,
`Modification.depends_on`, the `provider` field's own return above): a
proposal recorded before this amendment simply has none of these fields,
never ambiguously.

### Amendment: the chat medium — dialogue capture (2026-07-28, UBI-46)

> **Producer removed, format still read (UBI-224, 2026-09-01).** `ubx
> chat` is gone; nothing writes a new `dialogues/<hash>.dlg.json` file
> anymore. The format below stays real because `ubx why` still reads a
> dialogue captured before this change (`resolver.Dialogue`/`Turn`,
> `core/resolver/dialogue.go`) -- a proposal accepted under the old medium
> must still be explainable.

Real code, live-verified the same session (see docs/intent-provider.md's
own "Amendment: the chat medium" for the full design account and
docs/plan.md for the session narrative). Pins the wire format this
document's own founding session (2026-07-10) left as an open question
("Dialogue format & privacy tiering") and gives `IntentSource.Kind ==
"dialogue"` — a legal enum value in this schema since its very first
draft, never actually produced by anything until now — its first real
producer.

#### `dialogues/<hash>.dlg.json`

Content-addressed, matching this schema's own proposal-ID convention:
the filename is the hex digest of the file's own full JSON content
(hashed once, at the moment of writing — a dialogue is captured entirely
in memory during an `ubx chat` session and written to disk exactly once,
atomically, only at explicit finalization; see docs/intent-provider.md
for why this is what makes "no orphan file from an abandoned session"
true by construction).

```json
{
  "schema_version": 1,
  "stack": "payments",
  "adapter": "claude",
  "model": "claude-sonnet-5",
  "started_at": "2026-07-28T00:00:00Z",
  "turns": [
    { "text": "We need a Postgres database for payments, like staging but smaller.", "at": "2026-07-28T00:00:01Z" },
    { "text": "Make it multi-az.", "at": "2026-07-28T00:01:00Z" }
  ],
  "draft": { "...": "the final ubx:intent/v1 draft this dialogue produced -- see below" }
}
```

- **`turns[].text` is always the REDACTED text**, per turn, at the moment
  of capture — never post-hoc, and there is no separate "raw" copy kept
  anywhere on disk for a chat turn to have its own tamper-evidence hash
  against (a real, deliberate divergence from `ubx propose --from-doc`'s
  own document/redacted-copy split, where the raw file already exists on
  disk independently before `ubx` ever touches it — a typed turn has no
  such independent original). The redacted text IS the authoritative
  captured record.
- **`draft`** embeds the final `ubx:intent/v1` draft this dialogue
  produced — but deliberately the PRE-provenance version, with an empty
  `intent.sources`. This is not an oversight: the draft `ubx chat` hands
  back to the caller (stdout or `--out`) is a *separate* copy whose own
  `intent.sources` names THIS file's own content hash — embedding that
  same provenance-bearing copy inside the file being hashed would be
  circular (the file's hash would depend on its own hash). Two distinct
  objects for two distinct purposes, never conflated.

#### `dialogues/` lives at the top level, a sibling of `ledger/` — never nested inside it

See this document's own "Ledger layout" section, above, for the full
correction: the founding draft nested dialogues under `ledger/`; the
real, later-ratified "authoring mediums always live in git as repo
assets, only the ledger's own JSON gets a configurable store" split
(docs/architecture.md, 2026-07-17) means a dialogue can never sit inside
the one directory that gets swapped to a remote `LedgerStore`. Built
exactly this way: `ubx chat --ledger-dir <dir>` writes to
`<dir>/dialogues/`, a plain sibling of `<dir>/ledger/`, regardless of
whether `.ubx/config`'s own `[ledger].store` points at git or a remote
store for that same stack.

#### The `intent.sources` entry — the existing `dialogue` kind, no schema change needed

```json
{ "kind": "dialogue", "ref": "dialogues/bcb5b373....dlg.json", "content_hash": "sha256:bcb5b373..." }
```

Exactly the shape this document's own founding draft already sketched
for a `dialogue` source (`{"kind": "dialogue", "ref": "d-99f2",
"content_hash": "sha256:9f2a..."}`) — `ref` is now a real relative path
instead of a placeholder short ID, `content_hash` is now a real hash
instead of a placeholder value, and this is the first proposal kind that
ever actually populates it. No new `IntentSource` field, no
`schema_version` bump. A `change` proposal drafted via `ubx chat` also
gets an `intent_provider` source alongside it, identical in shape to
`ubx propose --from-doc`'s own (UBI-41) — the same two-source pattern,
generalized over which authoring-medium kind (`document` or `dialogue`)
names the first entry.

#### Contradictory turns: later wins, recorded as an assumption, not silently resolved

Not a new schema construct — the existing `intent.assumptions[]` (UBI-41)
is exactly where this lives. When a later turn in a captured dialogue
changes or contradicts an earlier one, the resolved draft's own
`instance_class`/whichever attribute reflects the LATER turn's value,
and an `assumptions[]` entry names both turns and states which one won.
Live-verified, not assumed: a real two-turn conversation ("instance
class db.t3.large", then "actually, use db.t3.micro instead, not large")
produced a resolved `config.instance_class` of `db.t3.micro` and an
assumption reading "Turn 1 requested instance class db.t3.large; Turn 2
overrode it with db.t3.micro... Following the later turn." See
docs/intent-provider-adversarial.md's own "contradictory turns" row for
the required-outcome program this is checked against.

### Amendment: `ResourceIntent.DependsOn` — a topology-only dependency signal (2026-07-28, UBI-47)

Design only this session (docs/diagram-medium.md has the full account);
no code yet. A real, additive gap found while designing the diagram
medium, not a diagram-specific hack: the intent file format
(`resolver.IntentFile`'s own `resources[]`) has had no way, until now,
for a producer to say "this resource depends on that one" **without**
also inventing a concrete config attribute to hold a `$ref`/`$cross`
marker — `core/resolver`'s own dependency-graph construction has only
ever derived `depends_on` by scanning a create's resolved `config` for
those markers (confirmed by reading the real code, not assumed). A
diagram's own edges are pure topology, naming no attribute at all; the
lossy-medium rule (docs/diagram-medium.md) forbids inventing one just to
carry a reference the diagram never actually specified.

**New, optional, additive field**: `ResourceIntent.DependsOn []string`
— canonical addresses (`Address.String()` form, identical convention
`Modification.DependsOn`/a resolved create's own output-side
`depends_on` already use). At resolve time, every address named here is
unioned into the same dependency graph `$ref`/`$cross` scanning already
builds for that resource — not a second, parallel graph — and appears
in the resolved output's own `depends_on` alongside whatever config-
attribute-derived dependencies were also found, indistinguishable once
resolved (the existing field's own doc comment already frames
`depends_on` as "the authoritative, explicit, position-independent
record of why," agnostic to which mechanism contributed an edge — this
amendment adds a second contributing mechanism, not a second field).

```json
{
  "type": "aws_ecs_service", "name": "api", "op": "create",
  "config": {},
  "depends_on": ["payments.aws_db_instance.primary-db"]
}
```

Cycle detection needs no new code as a direct consequence of routing
through the existing graph: `core/resolver`'s own cycle detection
already covers every edge in that graph regardless of which mechanism
added it.

#### No `schema_version` bump

`ResourceIntent` has never been part of the ratified, hashed-content
Proposal shape — it's resolver *input*, the same status `ubx:intent/v1`'s
whole document already has (see this document's own UBI-27 amendment:
"never itself hashed or stored in the ledger — it's the resolver's
input"). A new, optional (`omitempty`), additive field on an
already-unhashed input struct changes nothing about `Proposal`'s own
canonical hashing rules, domain prefix, or excluded-field list — the
identical reasoning every prior additive input-side amendment in this
document already relied on.

**Real code landed 2026-07-28, UBI-47 session 2** (`core/resolver/
resolver.go`'s own `ResourceIntent.DependsOn` field, `core/resolver/
refs.go`'s new `unionDependsOn`) — exactly as designed above, no
corrections needed. Eight hermetic tests
(`core/resolver/dependson_test.go`) plus two end-to-end tests
(`diagram/integration_test.go`) confirming real `diagram.Parse` output,
resolved through the real, unmodified `resolver.Resolve`, actually
triggers `ErrCycleDetected`/`ErrDuplicateResource` via this one shared
dependency graph — not merely asserted at the unit level. See
docs/diagram-medium.md's own "Slices 1–2: built" section for the full
account.

### Amendment: `ResolutionInput.From` — cross-stack pin attribution (2026-07-28, UBI-47 session 4)

A real, load-bearing gap found while building `ubx render`'s own
`$cross`-annotation feature (docs/diagram-medium.md's "render
direction": a reference node "annotated with the pinned neighbor head"),
not assumed correct from the original UBI-27 amendment's own text —
verified by reading the real `resolveCross`/`resolveOnce` code first.
A `cross_stack_pin` entry's own `resource` field has always named the
**neighbor's** address (what got pinned), never the **local** resource
whose config actually held the `$cross` marker; `resolveOnce` flattens
every resource's own `resolveValue` output into one `resolution.inputs`
slice with no back-reference at all. The practical consequence: given a
resolved proposal, there was no way to answer "which of my own resources
references this neighbor pin" — exactly the question a diagram renderer
needs answered to draw a `$cross` edge from the right node.

**New, optional, additive field**: `ResolutionInput.From string` —
populated only for `kind: "cross_stack_pin"` entries, the referencing
resource's own canonical address (`Address.String()` form, same
convention every other address-shaped field in this struct already
uses):

```json
{
  "kind": "cross_stack_pin",
  "resource": "networking.aws_vpc.main",
  "from": "payments.aws_db_instance.payments-db",
  "observed_hash": "sha256:<hex>",
  "pinned_head": "<the neighbor ledger's Head() at resolve time>",
  "ledger_dir": "<the neighbor's own ledger directory>"
}
```

Purely additive — same "no `schema_version` bump" reasoning as every
prior amendment to this struct (`lookup`, `provider_checksum`,
`pinned_head`, `ledger_dir`, `status`, `checked_ledger_dirs`): a new,
optional (`omitempty`) field changes nothing about `Proposal`'s own
canonical hashing rules, domain prefix, or excluded-field list.

**Real code landed 2026-07-28, UBI-47 session 4** (`core/proposal.go`'s
own new field; `core/resolver/refs.go`'s `resolveValue`/`resolveCross`
both gained a `from string` parameter, threaded from `resolveOnce`'s own
per-resource loop, where it's always the containing resource's own
`e.addr.String()` — constant across that resource's whole config walk,
never re-derived per sub-value). One hermetic regression test
(`core/resolver/resolver_test.go`'s
`TestResolve_CrossStack_ResolutionInputRecordsReferencingResource`):
two resources in the same batch, only one of which cross-references,
proves the attribution is genuinely per-resource, not merely "a
cross-stack pin happened somewhere in this proposal." See
docs/diagram-medium.md's own "Slice 4: built" section for how `ubx
render` actually uses this to draw a `$cross` edge from the correct
node.

### Amendment: promotion evidence — a new `intent.sources[].kind` value + `.base` field (2026-07-30, UBI-55)

> **Promotable source set narrowed (UBI-224, 2026-09-01).** The wire
> shape below (the `promotion` kind, `Base` field) is unchanged and still
> current. What actually re-resolves is not: `draftFromDoc`/
> `draftFromDiagram` are gone along with markdown/diagram as authoring
> mediums, so `ubx promote` no longer has a `.md`/`.d2` case at all.
> `promoteSDKSource` (below) is unaffected and still re-resolves an
> SDK-authored source. `promoteDialogueSource` (below) is gone --
> `ubx promote` now refuses a dialogue-sourced proposal outright, by
> name, rather than re-resolving `Dialogue.Draft`; the rest of this
> section's account of how dialogue promotion USED to work is left as
> historical record of a real, closed design decision, not current
> behavior.

Resolves the "Environment/promotion model" open question below, per the
design ratified in docs/architecture.md's "Environments & promotion"
(2026-07-30, UBI-14): promotion is re-resolution, never copying, and the
link between a target proposal and the source proposal it was modeled on
is evidence, not a pin.

**New `intent.sources[].kind` value: `"promotion"`**:

```json
{
  "kind": "promotion",
  "ref": "<source proposal id>",
  "base": "<source stack base>"
}
```

- `ref` is the source proposal's own id, in whatever ledger `ubx promote`
  read it from — never copied content, a pointer only.
- `base` names the source's own stack base: `core.Ledger.BaseStore()` for
  a remote `LedgerStore`, or the source's own `--ledger-dir` for the
  default git-local store (which carries no separate base-store concept
  of its own) — the "staging" half of `ubx why`'s own "promoted from
  staging/8f3c…" rendering (docs/architecture.md's own example, rendered
  verbatim by `cli/why.go`'s `renderIntentSource`).
- No `content_hash` — a promotion source names a proposal id, not a
  file; nothing to hash. `ContentHash` is left empty, `omitempty`.
- **Additive to whatever the fresh re-resolution already produced**,
  never replacing it: `ubx promote` re-derives the target proposal from
  the SAME authoring document (`document`/`intent_provider` sources,
  freshly stamped by the identical `draftFromDoc`/`draftFromDiagram`
  pipeline every other entry point already uses) and then appends one
  `promotion` entry on top. A proposal promoted twice (promoted from a
  proposal that was itself promoted) gets exactly one new `promotion`
  entry per hop — the full chain is reconstructed by following `ref`
  through successive ledgers, the same way a git commit's parent chain
  is walked one hop at a time, not flattened into one proposal's own
  `intent.sources`.
- **A provenance claim, never an equality claim** (docs/architecture.md's
  own explicit ratification): `core.Validate`/`core/resolver` never
  read this field, never compare the target's values against the
  source's. A reviewer sees both proposals and signs the difference
  knowingly.
- **Evidence, not a pin — the source chain advancing later never stales
  the promoted proposal.** Unlike a `cross_stack_pin` resolution input
  (which DOES activate staleness detection against the neighbor's
  advancing head, docs/architecture.md — Amendment above), a `promotion`
  source names a fixed, historical fact ("this proposal was modeled on
  that one") that stays true forever regardless of what the source stack
  does next. `core/resolver` never reads a `promotion` source at
  resolve time — there is no "is this promotion source stale" check to
  even omit; the property holds by construction, not by a check that
  was considered and skipped.

**New `IntentSource.Base string` field**, `omitempty`, populated only for
`Kind == "promotion"`.

**Both gaps below were closed 2026-08-12, UBI-60** -- recorded here in
their original, historical form first (what UBI-55 found and correctly
declined to work around), then how each was actually resolved.

**The "document ref isn't always relocatable" gap (UBI-55, closed
UBI-60).** `ubx propose --from-doc`/`--from-diagram` always stamped a
`document` source's `ref` as whatever path string the caller typed --
not normalized to repo-root- or ledger-relative -- but `ubx resolve
--from-code`'s own `document` source (`goeval`/`tseval`/`pyeval`'s
`stampDocumentSource`) stamped only `filepath.Base(entryFile)`,
discarding the directory entirely. `ubx promote` needs to re-read that
same file from disk to re-resolve it, so an SDK-authored (`.ts`/`.go`/
`.py`) `document` ref could never be relocated at all, even from the
original working directory -- `ubx promote` refused cleanly, by name,
through UBI-55. **UBI-60 fix**: `stampDocumentSource` (all three
languages) now stores `entryFile` verbatim, the identical "whatever the
caller typed" convention a `.md`/`.d2` ref already used -- no new
convention invented, the existing one simply applied consistently
across all three `document` shapes. The pre-existing "resolvable from
the same working directory" limitation (true of `.md`/`.d2` refs since
UBI-55, never itself the thing this fix addresses) still applies
identically to SDK refs now.

**With relocation solved, `ubx promote` re-runs the pinned SDK program
through the real evaluator, against the target's own real context --
never a frozen intent blob** (`cli/promote.go`'s `promoteSDKSource`).
The real reasoning, confirmed 2026-08-12: UBI-81 (context-aware
drafting) established that a document can legitimately produce
different, correct results depending on which stack it's evaluated
against, reading the target's own name/config. Promoting a frozen,
already-evaluated intent blob would silently carry the ORIGINAL stack's
own context-derived assumptions into a target where they might be
wrong; re-running the real program against the target's real context
(the identical `evaluateSDKProgram` mechanism `ubx resolve --from-code`/
`ubx plan --from-code` already use, never a second implementation) is
what stays consistent with that design. `content_hash` is checked
FIRST, before any evaluation -- an unchanged program (hash still matches
what the source proposal recorded) is an ordinary, safe re-run; a
CHANGED program is refused outright, by name, naming both hashes: that's
new intent, never silently promoted as if it were the same document.

**Dialogue-kind sources were not promotable either, for a different
reason (UBI-55, closed UBI-60).** A `dialogue` source's own `ref` is
relative to the SOURCE ledger directory (`dialogues/<hash>.dlg.json`,
docs/schema.md's own "Amendment: the chat medium," below), never
portable to an arbitrary `--to` target directory the way a `.md`/`.d2`
ref (read straight off the current working directory) already is --
`ubx promote` refused cleanly, by name, through UBI-55. **UBI-60 fix**:
unlike an SDK program, a dialogue is deliberately NOT re-run through the
LLM a second time -- there is no clean way to replay a multi-turn
conversation deterministically, and doing so could change the drafted
STRUCTURE itself, not just a context-derived value within it, defeating
the point of promoting a reviewed result. Instead, `ubx promote`
(`promoteDialogueSource`) re-reads the `.dlg.json` relative to the
SOURCE proposal's own `--ledger-dir` (which it already has, having just
opened that ledger) and takes the FINAL, converged intent/v1 draft
already captured inside it (`Dialogue.Draft`, embedded at `/save` time)
-- re-resolving THAT against the target, the same "re-resolve the
intent, don't copy the proposal" shape every other promotion path
already has, just skipping the re-drafting step since there's nothing
left to draft. The dialogue capture itself (and the `intent_provider`
entry naming which model produced it) is carried forward from the
ORIGINAL accepted proposal's own `intent.sources` onto the new intent --
pinned evidence of how the draft was produced, never treated as
something promote could re-run.

**Real code landed 2026-07-30, UBI-55, extended 2026-08-12, UBI-60**
(`core/proposal.go`'s new `Base` field; `cli/promote.go`, new in UBI-55,
`promoteSDKSource`/`promoteDialogueSource` added in UBI-60; `cli/why.go`'s
`renderIntentSource` gains a `case "promotion":` rendering "promoted
from `<base>/<short id>`", matching docs/architecture.md's own example
verbatim). Purely additive -- same "no `schema_version` bump" reasoning
as every prior amendment to this struct: a proposal recorded before this
amendment simply has no `promotion`-kind source, never ambiguously.

### Amendment: JSON-embedded `$ref`/`$cross`/etc. markers (2026-07-31, UBI-63)

Found live: a config attribute whose value is itself a JSON-encoded
**string** (an IAM policy document, a trust policy — any attribute a
provider schema types as a plain string but that the resource actually
treats as nested JSON) previously had no defined way to carry a
`$ref`/`$cross` reference inside it. `intentprovider/claude`'s own
system prompt papered over the gap by instructing the model to
transcribe an `@<address>` mention as the literal string
`"$ref:<address>.<path>"` wherever it appeared, including inside such a
string — actively wrong: the real wire shape is an object
(`{"$ref": {"to": "..."}}`), never a string prefixed with `$ref:`, and
this exact literal shipped, unresolved, to a real `CreatePolicy` call
(`MalformedPolicyDocument: Partition "playground-3.aws_ecr_repository...`
is not valid`). Two fixes, both load-bearing:

- **The system prompt is corrected** (no longer instructs the broken
  shape) — but this alone isn't sufficient, since anything else that
  ever produces an intent file (a future adapter, a hand-written file, a
  bug in some other producer) is equally capable of the same mistake.
- **`core/resolver` now hard-refuses any config string that looks like a
  mis-encoded marker** — a plain string prefixed with `$ref:`/`$cross:`/
  `$secret:`/`$computed:`/`$ephemeral:` is a resolve-time error
  (`ErrMarkerStringLiteral`), never silently passed through. This is the
  actual defense: correct regardless of which upstream producer emitted
  the broken shape.

**The new, defined convention**: a config string value is checked for
JSON-embedded markers *before* being treated as an opaque literal — if
the string parses as JSON **and** the decoded structure contains a real
`{"$ref": {...}}`/`{"$cross": {...}}`/etc. marker object at any depth,
the resolver decodes it, resolves the marker(s) exactly as it would at
the top level (same dependency-edge computation, same topo-sort — a
JSON-embedded ref contributes to the resource's dependency edges
identically to a top-level one), then re-encodes the resolved structure
back to a JSON string (Go's `encoding/json` already sorts map keys on
marshal, so this re-encoding is canonical/deterministic with no new
serialization convention needed). An ordinary string that merely
happens to parse as JSON but contains no marker anywhere is left
**completely untouched, byte-for-byte** — this mechanism only ever
activates in the presence of an actual marker, never reformats or
touches unrelated JSON-shaped string content.

```json
{
  "policy": "{\"Statement\":[{\"Effect\":\"Allow\",\"Action\":\"sqs:SendMessage\",\"Resource\":{\"$ref\":{\"to\":\"platform.aws_sqs_queue.ci-notifications.arn\"}}}]}"
}
```

**Hard-refused for `$secret`; deferred-materialized for `$computed`
(revised 2026-07-31, UBI-63 session 2 — see the amendment immediately
below for the full reasoning)**: a resolved `$secret` value is never
allowed to end up embedded inside a re-serialized JSON string this way —
no redaction path exists for a marker buried inside an opaque string
attribute the provider schema doesn't itself flag `Sensitive`
(redaction operates on whole attribute values, docs/schema.md's own
`$redacted` amendment above, not on substrings inside one) — this
remains a hard resolve-time error. A resolved `$computed` value is, as
of this revision, **allowed** to persist into the signed proposal as a
template — the original design (below) refused it too, on the reasoning
that there was no real value yet to write in its place; that turned out
to make an extremely common, load-bearing AWS pattern unusable (see the
amendment below).

**No `schema_version` bump** — this changes only resolver-internal
handling of an existing type (`config` values were always allowed to be
arbitrary JSON strings; the wire shape of the proposal itself is
unchanged), and adds a resolve-time error path, never a new stored
field.

Real code: `core/resolver/refs.go` (`containsMarker`,
`resolveStringValue`, `unsafeToEmbedSecret`), `core/resolver/resolver.go`
(`ErrMarkerStringLiteral`, `ErrSecretEmbeddedInString`),
`intentprovider/claude/adapter.go` (system prompt correction),
`intentprovider/schema.go` (`config` field description extended),
`intentprovider/conformance/fixtures/platform.md` (new fixture
exercising both a direct and a JSON-embedded ref).

### Amendment: deferred materialization — a JSON-embedded `$computed` template, filled in at ship time (2026-07-31, UBI-63 session 2)

The amendment immediately above originally hard-refused a JSON-embedded
`$computed` value the same way it refuses `$secret` — reasoning that
there was no real value yet to write in its place, so resolving it at
all would be premature. Found live, the same session: this refusal made
the **flagship** same-batch AWS pattern impossible to express in one
proposal — an IAM role's own inline policy naming a sibling resource's
ARN (a queue, a bucket) created in the very same batch, before that
sibling has ever actually applied and so before its real ARN exists.
The only workaround was two separate proposals (create the queue, ship
it, THEN author the policy against its now-real ARN) — real, avoidable
ceremony for something `ubx`'s own dependency-edge machinery (this same
document's "Intra-stack refs" section, docs/resolver.md's own dependency
graph) already computes correctly for the exact top-level `$computed`
case; refusing the JSON-embedded case outright meant that machinery
never got to do its job there.

**The fix**: a JSON-embedded `$computed` marker is no longer refused —
it persists into the signed proposal exactly as a top-level one already
does, still nested inside its own re-serialized string. The signed
content is genuinely a **template**: the string round-trips through
`resolveStringValue` (decode → resolve → re-encode) with the
`{"$computed": {"from": "..."}}` marker intact inside it, contributing
the identical real dependency edge a top-level marker would (unchanged
— `scanRefEdges`'s own JSON-embedded walk already handled this
correctly; only the *value-resolution* half was refusing). At ship
time, `core/executor`'s own existing "applied outputs feed into
dependents' PlannedState, mid-walk" mechanism
(`substituteComputed`, docs/executor.md) — which already replaces a
top-level `$computed` marker with the dependency's real applied output
once it has shipped — now also decodes a string leaf, recurses into it
if (and only if) it still carries a `$computed` marker, substitutes,
and re-encodes. An ordinary string that merely happens to parse as JSON
but carries no marker is returned untouched, exactly like the
resolve-time round trip's own discipline.

```json
{
  "config": {
    "policy": "{\"Statement\":[{\"Effect\":\"Allow\",\"Action\":\"sqs:SendMessage\",\"Resource\":{\"$computed\":{\"from\":\"platform.aws_sqs_queue.ci-notifications.arn\"}}}]}"
  }
}
```

is exactly what the **signed** proposal carries when the queue hasn't
applied yet at resolve time — a template, not an error. By the time
`ubx ship` reaches the policy resource (never before the queue, per the
existing dependency edge), the queue's own real ARN is available and
gets substituted into the string in place, producing the concrete
policy document `ApplyResourceChange` actually receives.

**Why this is safe, unlike `$secret`**: `$computed`'s own value is
never secret material — it's an ordinary attribute of a resource this
same proposal is creating, always destined to become fully concrete the
moment that resource ships; the ONLY thing being deferred is *when* the
literal value gets written, never *whether* it will be, and the
dependency edge guarantees the "when" is always before the template's
own consumer is attempted. `$secret`, by contrast, names material that
must NEVER appear in cleartext in the ledger at all — deferring it
changes nothing about that risk, so it stays refused unconditionally.

**No `schema_version` bump** — a signed proposal already permissibly
carried a `$computed` marker (at the top level); this only extends
where, structurally, that marker is allowed to sit.

Real code: `core/resolver/refs.go` (`unsafeToEmbedSecret`, renamed from
`unsafeToEmbedMarker` — now checks only `$secret`), `core/resolver/
resolver.go` (`ErrSecretEmbeddedInString`, replacing the JSON-embedded
half of `ErrComputedWhereConcreteRequired`'s old dual-purpose use — the
non-embedded `$ref`-to-a-`$computed`-sibling-field check, refs.go's
`resolveRef`, is untouched and still uses
`ErrComputedWhereConcreteRequired`), `core/executor/ship.go`
(`containsComputedMarker`, `substituteComputed`'s new `case string:`).

### Amendment: data sources — `data_sources[]`, a new `ResolutionInput.Kind`, and a naming correction (2026-08-25, UBI-178)

Every `ubx:intent/v1` document so far only ever declares things to be
created or modified (`resources[]`) — there was no way to declare "look
this up," a genuinely different intent (a read, never submitted to a
provider as desired state) that the existing `resources[].op` enum
(`"create"`/`"modify"`) cannot represent without lying about what it
means. This amendment adds the missing half: a sibling top-level array,
not a third `op` value on the existing one.

```json
{
  "schema_version": 1,
  "kind": "ubx:intent/v1",
  "stack": "payments",
  "intent": { "summary": "...", "sources": [] },
  "resources": [
    {
      "type": "aws_iam_role_policy",
      "name": "read-primary",
      "op": "create",
      "config": { "role": { "$ref": { "to": "payments.data_aws_ec2_instance.primary.id" } } }
    }
  ],
  "data_sources": [
    {
      "type": "data_aws_ec2_instance",
      "name": "primary",
      "lookup": { "id": "i-0123456789abcdef0" },
      "sources": [{ "kind": "blueprint", "ref": "..." }]
    }
  ]
}
```

- **`data_sources[]`** is a new top-level array, a sibling of
  `resources[]`, never a variant of it. `resources[].op` exists because
  one array holds two different intents (`create`/`modify`) that must
  be disambiguated per entry. `data_sources[]` never holds anything but
  a read — the array itself is the discriminator, so entries carry no
  `op` field at all. Adding one (e.g. `"op": "read"`) would be a field
  that can never say anything else.
- **`data_sources[].type`** is the data source's own wire type, `data_`
  prefixed onto the flat, already-established provider type
  (`data_aws_ec2_instance`) — **underscore, never a literal dot**. A
  dotted form (`"data.aws_ec2_instance"`, what `core/scan.go`'s own
  `VerifyDataSourceFreshness` doc comment said when that function was
  added, UBI-178 session 1) does not actually round-trip through
  `Address.String()`/`ParseAddress()`: `ParseAddress` splits on the
  first two dots only (`strings.SplitN(s, ".", 3)`), so a dotted `Type`
  gets truncated at its own first dot and the remainder bleeds into
  `Name`. Confirmed directly (not assumed) with a real round-trip test
  before this amendment was written: `Address{Type:
  "data.aws_ec2_instance", Name: "primary"}.String()` parses back as
  `Type: "data"`, `Name: "aws_ec2_instance.primary"` — wrong. The
  underscore form round-trips exactly, and matches every other wire
  type in this codebase, none of which have ever contained a dot.
  Nothing in the merged code actually constructs a dotted address yet
  (the bug lived only in that function's own doc comment, corrected
  alongside this amendment), so this is a documentation fix, not a
  behavior revert.
- **`data_sources[].lookup`** plays `config`'s own role — the thing
  `resources[].config` is for resource intent — but is named
  differently because a data source has no desired end-state to
  submit, only query parameters to read with; reusing `config`'s own
  name for a fundamentally different meaning would be actively
  misleading. Same legal values as `config`: plain JSON scalars/
  objects/arrays, or `$ref`/`$secret`/`$cross` markers, resolved by the
  identical `resolveValue`/`scanRefEdges`/`unionDependsOn` machinery
  `config` already uses (those functions are generic over
  `interface{}`, never resource-specific) — a lookup legitimately
  referencing a sibling resource's own computed output (e.g. looking
  an instance up by an ID a same-batch create just produced) resolves
  exactly the way a resource's `config` referencing the same thing
  would.
- **`data_sources[].sources`** is the identical, optional
  blueprint-provenance mechanism `resources[].sources` already has —
  unchanged shape, reused as-is.

**A new `resolution.inputs[].kind`: `"data_source"`.** This part of the
wire shape already shipped (UBI-178 session 1, `core/scan.go`'s
`VerifyDataSourceFreshness`) ahead of this amendment documenting it —
recorded here now, not a new decision:

```json
{
  "kind": "data_source",
  "resource": "payments.data_aws_ec2_instance.primary",
  "observed_hash": "sha256:<hex, of the real read result>",
  "lookup": { "id": "i-0123456789abcdef0" }
}
```

Reuses `ObservedHash`/`Lookup` exactly as `"live_state"` entries already
do (docs/schema.md's own "Amendment: persist resource lookup key",
above) — no new fields on `ResolutionInput`. `lookup` here is the fully
*resolved* value of `data_sources[].lookup` (markers substituted away,
same as `Delta.Creates[].config` is the resolved form of
`resources[].config`) — persisted so a proposal can be independently
re-verified later (`VerifyDataSourceFreshness`) without the caller
re-supplying what was used to look the resource up the first time, the
identical real reason `Lookup` was added to `"live_state"` entries in
the first place.

A `data_sources[]` entry resolves into a `resolution.inputs[]` entry
only — it produces no `Delta.Creates`/`Delta.Modifies` node of its own
(there is nothing to create or modify), but its own resolved result
DOES become referenceable: the resolver's own per-address batch entry
(`resolvedConfig`) gets populated from the real read result exactly the
way a create's gets populated from submitted config, so `$ref`
resolution (`refs.go`'s `resolveRef`) treats a data source's resolved
attributes identically to a sibling resource's — the same "references
stay uniform" property the SDK's own `Computed` handle already
guarantees at the authoring layer, carried through resolution rather
than only promised at the API surface.

**No `schema_version` bump.** `data_sources[]` is a new, self-contained
array in the intent file (the resolver's own input, never itself
hashed or stored in the ledger — same posture `resources[]` already
has); `"data_source"` is a new, purely additive `ResolutionInput.Kind`
value, the same "extensible list, new kind, no re-pin" discipline
`"cross_stack_pin"`/`"cross_stack_orphan_check"`/`"destroy_target"`
each already established. Nothing about `Proposal`'s own ratified
hashed-content shape, domain prefix, or canonicalization rules changes.

### Amendment: restore -- a new `intent.sources[].kind` value, no new proposal kind (2026-09-01, UBI-227)

A restore (`ubx restore <head>`) is a normal proposal, never a rewind: the
ledger stays append-only, and the proposal reuses `KindChange` exactly
like any hand-authored or SDK-authored change -- `KindRevert` (declared in
`core.ProposalKind`, never implemented, no `validateKind` case) stays
untouched; restore does not become its first user. What makes a restore
recognizable is a new `intent.sources[].kind` value, additive evidence in
exactly the shape `"promotion"` already established above:

```json
{
  "kind": "restore",
  "ref": "<target head proposal id>"
}
```

- `ref` is the target head's own proposal id -- the ledger head `ubx
  restore` was asked to reproduce, in this same stack's own chain. No
  `base` field (unlike `"promotion"`): a restore is always same-stack,
  so there is no separate stack base to name.
- No `content_hash` -- same reasoning as `"promotion"`: this names a
  proposal id, not a file.
- **A provenance claim, never an equality claim**, the identical posture
  `"promotion"` already has: `core.Validate`/`core/resolver` never read
  this field, never compare the restored proposal's values against the
  target head's. `cli/why.go`'s `renderIntentSource` gains a `case
  "restore":` rendering "restored ledger head `<short id>`" so a reviewer
  -- or a session reading `ubx why` months later -- sees which head a
  change actually restored, without inferring it from a gap in history.
- **Evidence, not a pin.** Exactly like `"promotion"`, `core/resolver`
  never reads a `restore` source at resolve time and it never activates
  staleness detection -- the target head is a fixed historical fact, not
  something that can go stale.

**Exact-state semantics.** `ubx restore <head>` diffs the target head's
own resource shape against the CURRENT live ledger state, both folded by
the same real mechanism (see below), for the same stack:

- An address present in the target head and present now, with a
  different config: **modify**, back to the target head's own historical
  value.
- An address present in the target head and present now, with an
  IDENTICAL config: left alone. No `Delta.Modifies` entry at all -- a
  restore never emits a no-op modify.
- An address present in the target head but absent now (destroyed since):
  **create**, from the target head's own historical config.
- An address present now but absent from the target head: **destroy**.
  Blast radius names every one of these, and nothing ships without a
  signature -- `--confirm-destroys` at `ubx accept` time, the exact same
  standing safety mechanism every other destructive proposal already
  requires (docs/schema.md's own "Amendment: destroys," above). Restore
  gets no exemption and needed no new mechanism here.

Both foldable state and the live address set have to be computable AS OF
an arbitrary earlier head, not just the current one -- `core.Ledger`
gains `ChainFrom(headID)`, `FoldStateAt(headID, addr)`, and
`AddressesAt(headID, stack, includeTombstoned)`, generalizing the
existing `Chain()`/`FoldState()`/`Addresses()`, which become thin
wrappers around the new, head-parameterized versions
(`head, _ := l.Head(); return l.ChainFrom(head)`, and likewise for the
other two) rather than a second, hand-kept walk. One real fold each,
never two implementations that can silently diverge -- the shape UBI-197
and UBI-233 both hit.

**Cross-stack pins replay frozen literals, never re-resolved.** A
`$cross` reference is already resolved to a literal value by the time
it's recorded in a historical proposal's own applied state (the marker
itself is gone, docs/architecture.md's own "pinned imports, never live
pointers"). `FoldStateAt` returns that already-resolved literal exactly
as recorded; restore replays it unchanged. A neighbor stack's head having
moved on since the target head was originally shipped has no bearing --
restore never re-resolves a `$cross`, so there is nothing to go stale.

**Restore of a restore needs no special handling.** The ledger ends up
holding two proposals that each claim to restore a shape (or more, if
restored again); `ChainFrom`/`AddressesAt`/`FoldStateAt` walk however many
proposals are actually in the chain, restore-sourced or not -- there is no
"is this head itself a restore" branch anywhere in the fold. Proven live,
not just reasoned about: restoring to a head, then restoring forward to a
LATER head that predates the first restore's own shipped head, lands on
the exact same shape a direct restore to that later head would (a third,
unshipped restore to the same later head after the fact resolves to a
genuinely empty delta).

**`drift_revert` does not generalize to this.** `KindDriftRevert` is
resource-scoped (one address per proposal), modify-only (never creates or
destroys), and its target is always "whatever the ledger currently
believes," never an arbitrary earlier head -- a fundamentally narrower
shape built for a different job (reverting one resource's observed drift
back to recorded truth), not a smaller version of restore.

**Two commands, not one -- inspecting history and shipping an earlier
state are different things and only one of them changes infrastructure.**
`ubx history` is read-only: `Chain()`, newest head first, one line per
proposal (kind, blast-radius summary, who accepted it) -- the same UBI-20
read-only contract every other projection command already has, 0 on any
successful listing including an empty one. `ubx restore <head>` is the
write side: resolves and writes a plan exactly like `ubx propose`/`ubx
plan` do, changing nothing until it is itself accepted and shipped.

**No `schema_version` bump.** `"restore"` is a new, purely additive
`intent.sources[].kind` value -- the same "extensible list, no re-pin"
discipline `"promotion"`/`"intent_provider"`/`"cloudtrail"` etc. each
already established. Nothing about `Proposal`'s own ratified hashed-
content shape, domain prefix, or canonicalization rules changes. A
proposal recorded before this amendment simply has no `restore`-kind
source, never ambiguously.

**Real code**: `core/state.go` (`ChainFrom`, `FoldStateAt`,
`foldStateOverChain`), `core/addresses.go` (`AddressesAt`,
`addressesOverChain`), `cli/restore.go` (new), `cli/history.go` (new),
`cli/why.go`'s `renderIntentSource` gains the `case "restore":` above.

### Amendment: blueprint output addresses -- one new optional intent field, additive (2026-09-12, UBI-261)

An evaluated intent document may now carry **`blueprint_outputs`**, an
object mapping an output name to the resolved
`"<stack>.<type>.<name>.<attr>"` address that output refers to.

```json
"blueprint_outputs": {
  "queue_url": "payments.aws_sqs_queue.orders.url",
  "queue_arn": "payments.aws_sqs_queue.orders.arn"
}
```

**Why it has to exist at all.** Under the Ubxfile, a blueprint declared
each output as a literal `"<resource-slug>.<attribute>"` target, which
could be read without running anything, and `resolveCallOutputs` built
the real address from it. Under blueprints-as-code a blueprint returns a
`Computed` instead, and which attribute of which resource that points at
can depend on the blueprint's own branching. Nothing outside the
evaluation can derive it: reading it from source would mean interpreting
the function body, which is exactly what the derived schema exists to
avoid. So the evaluation reports it.

**Who writes it.** Only the synthesized caller program `ubx` builds to
invoke a blueprint (`blueprint/invokeschema.go`), via each runtime's own
`BlueprintOutputs`/`blueprintOutputs`/`blueprint_outputs`. No
hand-written program has a reason to, and none of the three runtimes
calls it on a program's behalf.

**Additive, and omitted rather than empty.** A document produced by
anything other than a blueprint caller does not carry the key at all, so
every intent document written or produced before this amendment
serializes byte-identically. It is ordinary hashed content and follows
the same canonical-serialization rules as every other field: a map, so
key order is canonicalized like any other object.

**An output that is declared but never set** is not recorded, rather
than recorded with an empty address. The caller refuses the call with a
named error saying which output was never set, which is a better place
to fail than at whatever config happened to reference it.

### Amendment: human-readable aliases for ledger heads -- workspace-local, not ledger content, no schema change (2026-09-01, UBI-228)

This section's own founding text ("Notes," above) already anticipated this:
"`id` is a content hash... human-friendly aliases allowed as labels." UBI-228
builds that mechanism. Naming a head rather than pasting a hash is exactly
the interaction `ubx restore <head>` (the amendment directly above) needs
most, but this is genuinely general: any command accepting a proposal id
can accept an alias in its place.

**An alias is not part of the hashed proposal shape, and this amendment
touches no `Proposal` field at all.** The constraint that matters, from
the ticket itself: an alias must never become an alternative identity for
a proposal. The hash is what gets signed and what the ledger chains on;
an alias is a lookup pointing at a hash, stored completely outside
hashed content, the same posture `acceptance`/`status` already have
(docs/schema.md's own hash-exclusion list, above) except aliases are not
even part of the `Proposal` struct to begin with. Renaming or repointing
an alias can never change what a proposal means, and two aliases can
never disagree about which one is "real" -- there is exactly one file
recording the mapping, described below.

**Where aliases live: workspace-local `.ubx/aliases.json`, never inside
`core.LedgerStore`.** Confirmed, not assumed, by reading `core.Ledger`'s
own construction: a remote-store-backed ledger (`OpenStore`/
`OpenStoreForStack`, s3://, gs://, azblob://) carries no local directory
at all -- only the git-directory `Open` sets one. Addressing an alias
file through `LedgerStore` would mean new interface methods implemented
across every store backend, for what is fundamentally a human-managed,
git-shared artifact, not machine-written ledger content. The workspace
directory (`--ledger-dir`, wherever `.ubx/config.hcl` lives) always
exists locally regardless of which store backs the ledger's own
proposals, so that is where aliases live too: `.ubx/aliases.json`,
alongside `.ubx/plans/` (a draft plan is likewise workspace-local
metadata about a proposal, never ledger content itself, docs/plan.md's
own two-step-fusion amendment) and `.ubx/config.hcl`. One mechanism,
uniform for a git-local or a remote-store-backed stack alike.

```json
{
  "schema_version": 1,
  "aliases": {
    "<stack>": {
      "<alias-name>": {
        "head": "<proposal id>",
        "created_at": "<RFC3339>",
        "updated_at": "<RFC3339, omitted until first repoint>"
      }
    }
  }
}
```

Aliases are namespaced per stack, since a single ledger directory can
legitimately hold an interleaved chain spanning multiple stacks
(core/addresses.go's own `Addresses` doc comment). An alias name is
validated against `^[A-Za-z][A-Za-z0-9_-]*$`: no dots, so it can never be
mistaken for a `<stack>.<type>.<name>` resource address, and it must not
itself match the 64-hex-char hash shape, so it can never be mistaken for
a real proposal id and can never become unreachable by shadowing one.

**Uniqueness and repointing.** An alias name is unique within its own
stack's namespace. `ubx alias set <name> <head>` refuses to repoint a
name that already points somewhere else unless `--force` is given --
silently repointing something a human uses as a name is exactly the
failure mode the ticket named as worth fearing, so moving an alias is an
explicit act, not an incidental side effect of typing the same name
twice. Assigning, repointing, or removing an alias never touches, never
invalidates, and is never checked against the proposal it names --
`core/resolver` has no concept of an alias at all; resolution only ever
sees the real hash `resolveHeadOrAlias` (`cli/alias.go`) already resolved
it to before any ledger-facing code runs.

**Whether aliases are shared: yes, via git, exactly like `.ubx/config.hcl`
already is -- no new conflict-resolution mechanism built.** Two people
adding conflicting aliases on separate branches produce an ordinary git
merge conflict on a JSON file, the same experience `.ubx/config.hcl`
already has today; inventing a custom merge tool for this one file would
be solving a problem git already solves adequately. Keys are sorted
(`encoding/json`'s own map-key ordering), specifically so most single-
alias edits stay a small, cleanly mergeable diff rather than reordering
the whole file.

**Scope, both built**: `ubx alias set|resolve|list|remove` (assign,
inspect, enumerate, and remove an alias -- removal only ever touches the
alias mapping, never the proposal it pointed at), and
`resolveHeadOrAlias` wired into the two commands the ticket named:
`ubx why <proposal-id-or-alias>` and `ubx restore <head-or-alias>`
(UBI-227, the amendment directly above). Both keep accepting a raw hash
completely unchanged -- alias resolution only ever runs when an argument
matches neither the hash shape nor (for `ubx why`) the resource-address
shape.

**No `schema_version` bump, no `Proposal` field added.** This amendment
is pure addition to a workspace-local file the resolver never reads and
the ledger never stores -- there is nothing here for a `schema_version`
to version.

**Real code**: `cli/alias.go` (new: `aliasFile`, `loadAliasFile`,
`saveAliasFile`, `resolveHeadOrAlias`, `ubx alias` and its four
subcommands), `cli/why.go` and `cli/restore.go` (both route their own
head argument through `resolveHeadOrAlias` before anything else).

## Canonical hashing — RATIFIED v1

> See "Ratification — Hashing (2026-07-10)" below. This section is no longer
> draft; changes require a `schema_version` bump and a migration, not an edit
> in place.

- Hash function: SHA-256.
- Domain separation: the literal prefix bytes `ubx:proposal:v1\n` (UTF-8) are
  prepended to the canonical serialization before hashing. This scopes the hash
  to "ubx proposal, schema v1" so it can never collide with a hash of the same
  bytes computed for a different purpose (a different object kind, a future
  incompatible v2 encoding, another tool's use of the same canonical-JSON bytes,
  etc.) — the classic cross-protocol hash confusion this guards against.
- Hashed content: the proposal object EXCLUDING exactly these fields:
  `id`, `acceptance`, `status`. Nothing else is excluded — in particular
  `resolved_at` and every other `resolution.*` field ARE included, since they
  are part of what was reviewed at acceptance time. (`id` is excluded because
  it IS the hash — a self-reference would be circular. `acceptance` and
  `status` are excluded because they are recorded after the hash exists, and
  must not perturb it.)
- Serialization: canonical JSON — RFC 8785 (JCS) style: UTF-8, sorted object
  keys, no insignificant whitespace.
- Number encoding (resolves the prior open question — no generic float
  canonicalization is needed): every number in hashed content MUST be either
  a JSON integer representable exactly as a signed 64-bit integer (int64), or
  a decimal value encoded as a JSON **string** (e.g. `cost_delta.monthly_usd`
  becomes `"59.00"`, not `59.00`), never a JSON float literal. A resolver that
  produces a float for a hashed field is a hard failure at propose time
  (reject before hashing, not a silent coercion) — this sidesteps float
  serialization ambiguity (trailing zeros, exponent form, -0, NaN/Inf)
  entirely rather than trying to canonicalize it away.
- Array ordering: `delta.creates`, `delta.modifies`, `delta.destroys` are
  sorted **lexicographically by `(stack, type, name)`** of each element, not by
  dependency/topological order. (Supersedes the draft's "dependency order for
  delta lists" — dependency order is a resolver/executor concern for planning
  apply sequence, not a hashing concern; deriving it from a topo sort would
  make the hash sensitive to resolver internals and graph algorithm choice,
  which is exactly the nondeterminism this section exists to rule out.) See
  §Proposal's "Delta element shapes — PINNED" for exactly where `stack`/
  `type`/`name` come from on each array's element shape — for
  `delta.destroys` specifically, from its own nested `address` field since
  the "Amendment: destroys" (UBI-30) re-pin, not from the element's
  top level (`schema_version` 2 only; `deltaSortKey`'s own destroy-element
  branch reads `element.address.{stack,type,name}`, not
  `element.{stack,type,name}`). Any other array with
  hash-significant order must have its own explicit, documented sort key —
  no array may rely on insertion/map-iteration order.
- Determinism rules feeding the hash: no map-iteration ordering anywhere
  upstream; no environment or clock leakage except explicit recorded fields.
- The double-run rule: any evaluator producing hashed content runs twice; byte
  mismatch = hard failure at propose time.

### Ratification — Hashing (2026-07-10)

`§Canonical hashing` above is **RATIFIED** as of 2026-07-10, incorporating the
amendments agreed in that day's design session:

1. Numbers restricted to int64 or decimal strings; floats rejected at propose
   time (no float canonicalization).
2. Hash-excluded fields are exactly `id`, `acceptance`, `status` — no broader
   "anything that changes after refinement" carve-out.
3. Domain-separation prefix `ubx:proposal:v1\n` prepended to canonical bytes
   before hashing.
4. `intent.sources[].content_hash` added for dialogue/PR/issue tamper-evidence.
5. `delta` arrays sorted lexicographically by `(stack, type, name)`, not
   dependency order.

Any further change to hashed-content shape, exclusion list, domain prefix,
number encoding, or array ordering after this point requires a
`schema_version` bump and an explicit migration path for existing ledger
entries — not an in-place edit of this section.

## Ledger layout (draft)

```
<ledger-dir>/
  ledger/
    proposals/<id>.prop.json
    applies/<id>.attempt-<n>.apply.json
  dialogues/<hash>.dlg.json        (intent evidence -- UBI-46, see the amendment below
                                     for why this moved out from under ledger/)
  rendered/                        (projections; regenerated, byte-checked in CI)
  .ubx/ledger.lock                 (current head hash)
```

- `rendered/` is never read by the executor. Humans and diffs only.
- `render --check`: ledger → render → byte-compare; CI-blocking and pre-commit.
- **A real correction, caught while implementing UBI-46, not left as a stale
  sketch**: this section's own original draft (2026-07-10, this project's
  founding session) nested `dialogues/<id>.dlg.json` *inside* `ledger/`,
  alongside `proposals/`. That was never carried into the real
  implementation (`core/gitledgerstore.go`'s own doc comment: `ledger/`
  holds exactly `proposals/` and `applies/`, nothing else) — and, more
  importantly, it contradicts a later, more authoritative decision this
  document's own founding sketch simply predates: docs/architecture.md's
  "Ledger stores" section (2026-07-17, UBI-32 Arc B) ratifies "Authoring
  mediums (md intents, diagrams, SDK code, dialogues) always live in git
  as repo assets... proposals pin them by content_hash... The ledger's
  own JSON (proposals/, applies/) gets a configurable store." A dialogue
  is explicitly named as an authoring medium in that sentence — meaning
  it must never sit *inside* `ledger/`, the one directory that gets
  swapped to a remote `LedgerStore` (S3/GCS/Azure) per stack. `dialogues/`
  is promoted to a sibling of `ledger/` instead (UBI-46, "Amendment: the
  chat medium," below) — not a new decision, the correct application of
  one already made.

## Open questions (tracked, not blocking Slice 1)

- Dialogue format: **resolved, UBI-46** (see "Amendment: the chat
  medium," below). Privacy tiering (moving dialogue content to a
  different retention/access tier, the founding sketch's own "tierable
  to object store later" note) stays open — `dialogues/` is git-local
  only in UBI-46's own build, unlike `ledger/`'s own real `LedgerStore`
  abstraction; a remote-tierable dialogues store is a real, named,
  unbuilt follow-up, not assumed covered by this resolution.
- Cross-stack workspace index format.
- Environment/promotion model (same proposal re-resolved per env) —
  **resolved, UBI-14 (design) + UBI-55 (build)** (see "Amendment:
  promotion evidence," above). Two real gaps found during the build,
  not assumed away: an SDK-authored (`.ts`/`.go`/`.py`) proposal's own
  `document` source ref can't be relocated (only the entry file's
  basename is stamped, directory discarded), and a `dialogue`-kind
  source's ref is ledger-dir-relative, not portable to a different
  target ledger. `ubx promote` refuses both cases cleanly rather than
  silently mishandling them; a follow-up to give every medium's
  `document`/`dialogue` ref a portable convention is recommended, not
  built this session.

### Amendment: modify provenance (2026-09-15, UBI-281)

**New, optional, additive field**: `Modification.sources []IntentSource`,
the same shape and the same `IntentSource` family a create already
records.

Until this, provenance lived only on creates. `Delta.Creates`' own IR
resource nodes carry `sources`; `Modification` had no such field, and the
resolver populated it only when building a create node. So a resource
created by a blueprint at v1 and modified by the same blueprint at v2
carried exactly one recorded reference, on the create, naming v1. Every
later change was anonymous, and nothing in the ledger said the v2 change
came from a blueprint at all.

The resolver populates it from the same `e.ri.Sources` the create branch
reads, in the same `resolveOnce` loop. Nothing new is computed: the
source was already in hand at that point and was simply not recorded.

#### No `schema_version` bump

Purely additive, on an already-pinned shape, exactly as
`Modification.depends_on` and `Modification.provider` were before it. A
`Modification` carrying no sources marshals to byte-identical canonical
content, so every proposal resolved before this field existed hashes
exactly as it did. Verified against real ledgers written by the previous
binary: `chain: intact`.

Nothing about `Proposal`'s ratified hashed-content shape, domain prefix,
or canonicalization rules changes.

#### Forward compatibility, stated rather than assumed

This field is hashed content on a **typed** shape, and that has a
consequence worth writing down here because the last two additive fields
had it and did not.

`ubx verify` recomputes the chain by re-hashing the *deserialised*
proposal. `encoding/json` silently drops any field the reading structs do
not know. `Delta.Creates` is `[]json.RawMessage` and is therefore immune;
`Modification` is typed and is not.

So a binary predating this field, reading a ledger containing one, drops
it, recomputes a different hash, and reports the chain as **broken**.
`Modification.provider` (UBI-43) already had this property and it was
never recorded. It is recorded now, and tracked as UBI-285.

A `schema_version` gate would not detect this, since an additive field
deliberately does not bump the version. A strict decode
(`json.Decoder.DisallowUnknownFields`) names the real condition exactly:
`unknown field "sources"`. Whether to warn, decline to verify, or refuse
to read on that signal is UBI-285's own decision, not taken here.

#### Not in this amendment

`DestroyEntry` is unchanged and still records no provenance. A destroy is
built from the ledger's folded state rather than from an intent, so there
is no source in hand to record, and recovering one means a chain walk
plus a decision about which of several references produced a resource.
That is UBI-284, and it is the amendment immediately below.

### Amendment: destroy provenance (2026-09-15, UBI-284)

**New, optional, additive field**: `DestroyEntry.sources []IntentSource`,
the same shape creates have recorded since 2026-08-05 and modifies since
the amendment above. It completes the set: every delta shape now records
what declared the resource it touches.

It matters most here. After a destroy ships the resource is gone, and this
entry is the ledger's last word on it.

#### Recovered, not carried

Unlike a create or a modify, a destroy has no intent to copy from. `ubx
resolve` is handed an address string and nothing else, and
`core/resolver/destroys.go` builds the entry from `Ledger.FoldState`
alone. So the provenance comes back out of the chain, via
`Ledger.FoldSources`.

That is the same fold, not a second walk. A resource's state and its
provenance are two readings of one traversal, which is what makes the
recorded pair checkable: the sources on a destroy entry are the sources of
the operation that produced the state on that same entry.

#### Which version, decided

For a resource created by a blueprint at v1 and re-declared by the same
blueprint at v2, this records **v2**.

Not a preference between candidates. `DestroyEntry.state` is the folded
*final* state rather than the state the resource was created with, and
`sources` is folded the same way for the same reason. What is being
destroyed is what v2 described. The earlier references remain in the
chain, which is where a history belongs; this field is not one.

#### An observation is not a re-declaration

Folding provenance from whichever operation last changed state would be
wrong, and the case that shows it is ordinary rather than exotic.

`core/scan.go` builds a `drift_adopt` saying the cloud changed and the
ledger should record it. It folds into state immediately on acceptance.
It says nothing about what declares the resource, and a fold that took
provenance from it would silently record "nothing declares this any more"
every time a blueprint-managed resource drifted and was adopted.

A hand-written modify is the opposite and must clear provenance:
re-stating a declaration to nothing is a decision, re-stating nothing at
all is not.

So the fold replaces provenance only for an entry that re-states the
declaration, and passes it through otherwise.

#### That distinction is an inference, recorded here because it is one

Nothing in this schema says "this entry re-states a declaration". The
alternatives were a second hashed-content field on the heels of the one
above, or reading `Proposal.kind`, which puts the signal on the proposal
rather than the entry and quietly mis-sorts any kind added later.

`Modification.provider` is read instead. That is not a coincidence: a
record-only modify has nothing to apply and therefore no provider to apply
it with, so `core/scan.go` leaves it nil at both its construction sites
while `core/resolver` sets it unconditionally. A test enumerates every
construction site so a new producer that sets neither fails rather than
folding on the wrong side.

The gap this seems to leave is empty rather than merely unlikely, and the
argument is load-bearing enough to state here. `provider` is itself
additive (UBI-43, 2026-07-18), so a modify resolved before it existed
reads as record-only. That would matter only if such a modify could appear
where provenance exists to clear. It cannot: resource-level `sources`
arrived 2026-08-05, eighteen days later, so a create can only carry
provenance if it was written after that date; the fold ignores every
modify preceding the create that seeds it; and the ledger is append-only,
so chain order is write order. Any modify whose classification could
change an answer sits after a create written after 2026-08-05, hence after
2026-07-18, hence carries `provider`.

If `sources` is ever back-filled onto older creates, that argument lapses
and this needs a real field.

#### No `schema_version` bump

Purely additive, on an already-pinned shape, by the same rule the
amendment above sets out. A `DestroyEntry` carrying no sources marshals to
byte-identical canonical content, and `deltaSortKey`'s own ordering of the
destroys array reads only the fields it read before, so two proposals
differing solely in provenance still canonicalize identically.

The forward-compatibility consequence is the same one stated above, and is
no longer silent: UBI-285 makes a binary that cannot fully read a ledger
say so before `ubx verify`'s result is believed.

### Amendment: blueprint declarations (2026-09-16, UBI-282)

**Four new, optional, additive fields** on `IntentSource`, populated only
for `kind: "blueprint"`: `declaration`, `declared_source`,
`declared_rev`, `declared_path`.

`ref` has always answered *which bytes* produced a resource
(`"<name>:sha256:<hex>"`). Nothing answered *what asked for those bytes*,
and a content hash is not reversible into a tag, a URL or a path.

The two places that knew were both outside the ledger. `~/.ubx/
blueprints/index.json` is a machine-local cache that accumulates every
source ever observed to produce a given hash, so it is not even a
function of it. `.ubx/blueprints.lock` holds only the *current* mapping,
which makes the declaration behind an older head a git-history question
and unanswerable at all for a ledger read without its repository.

So the declaration is recorded in the ledger beside the ref: permanent,
hashed, and signed with the proposal that used it. The lock keeps its own
job as the input pin for a fresh clone. These are not alternatives. One
records what was asked for at the time; the other pins what a future
resolution should fetch.

#### Both the verbatim form and the parse

`declaration` is the declared source exactly as written. The other three
are what `blueprint.Pull` derived from it.

Both, rather than either. `.ubx/config`'s own blueprints table is
`map[name]string`, so the verbatim string *is* the table's own unit and
is what any reconciliation of that table writes back. The derived triple
pins how ubx **understood** that string at the time: a later revision of
the URL parsing would otherwise silently change what an old declaration
means. That is the same reasoning that puts `resolved_at` inside hashed
content rather than recomputing it on read.

`declared_rev`, not `declared_ref`, because `ref` already means the
content-hash reference on this struct. Two fields named `ref` on one
struct, one meaning a content hash and the other a git branch, is a trap
rather than a shorthand.

#### Declared and called directly are different, and stay different

`declaration` is populated only when the blueprints table declared the
blueprint. A call that names its source inline has no table entry, so it
records the derived triple and leaves `declaration` empty.

Echoing the call's own source into `declaration` would be the easy
mistake and would make a future table reconciliation believe an entry
existed where none ever did.

#### No `schema_version` bump, and one correction to how that was justified

Purely additive with `omitempty`, so a source carrying none produces
byte-identical canonical content and nothing stored is revalued.

The forward-compatibility consequence needs stating precisely, because
this ticket's own original cost analysis got it wrong. It reasoned that
`Delta.Creates` is `[]json.RawMessage` and preserves bytes verbatim, so a
field added inside `sources` could not break a chain. That was true when
creates were the only carrier. Three typed fields now hold
`[]IntentSource`: `Intent.Sources`, `Modification.Sources` (UBI-281) and
`DestroyEntry.Sources` (UBI-284). Creates remain immune; the other two
are not.

So a binary predating these fields, reading a ledger whose modify or
destroy carries a blueprint declaration, drops them and reports the chain
as broken. Verified against the real binary, which now names the field it
could not read before the verdict rather than leaving a bare `BROKEN`.
That is UBI-285, and it is why that one landed first.

#### Rendered, not merely recorded

`ubx why` prints the declaration beneath the ref, including an explicit
line for a proposal resolved before these fields existed. A declaration
recorded and never shown would be a record for a machine rather than for
a person, and `ubx why` is the command whose entire purpose is answering
where a resource came from.

The parsed rev and path are suppressed where the verbatim declaration
already states them literally, and shown where it does not. The
redundancy is worth a line only where a reader could not otherwise check
the parse themselves.

#### Out of scope, deliberately

Reconciling the whole blueprints table against an earlier head. That is
a consumer of this data and is separate work: a stack declares several
blueprints, and restoring to an earlier head has to reconcile entries
that moved, entries the head used and the table no longer has, and
entries the table has that the head never used.

Arguments are also out of scope, and not because they were forgotten.
`ExpandCalls` expands calls into resources and clears `blueprint_calls`,
so a resolved proposal records the expanded result and never the argument
that produced it. Recovering an argument from the ledger is unavailable
in either language, which is a separate finding and not one more
declaration field can address.

### Amendment: a renderer for a pending proposal (2026-11-15, UBI-296)

**New code, no schema change.** When an agent authors a proposal, the
proposal hash proves the applied change matches the accepted one, but not
what the human who accepted it was looking at, and the agent writes
`intent.summary` itself. Recording the hash of the exact bytes shown to
the approver closes that gap, and needs those bytes to be stable. Nothing
rendered a pending proposal: `ubx render`
renders a stack's current state, and the receipt `ubx plan` prints is
terminal presentation code that nothing holds to byte stability. This
amendment adds the renderer. Recording its hash is the next amendment's
job.

`core.RenderProposal` renders a proposal's **hashed content**, exactly
what `Hash` covers, decoded from canonical JSON. It is a pure function of
that content and runs under `DoubleRun`. Its first line is
`core.RendererVersion` (`ubx-render proposal/v1`), so stored bytes name
the renderer that produced them. The format is fixed by
`core/testdata/render/proposal.golden`. Any change to the output is a
golden diff, plus a version bump in the same change.

It renders every value the proposal holds. Nothing is redacted, because
secrets are references by construction (`$secret` envelopes, "IR —
resource node" above), and a `$secret` renders whole, as the reference.
Fields it has no layout for still render, in a final section, so a field
added later cannot silently go missing from what an approver saw. The
delta comes first; `intent` follows, labelled as the author's account
and unchecked. Every value is JSON-quoted and non-printable runes are
escaped, so a value cannot forge a line of the render.

Nothing here touches hashed content, the ledger, or any stored shape. The
renderer reads a proposal and returns bytes.

#### Not in this amendment

Recording the hash of the render on an acceptance, storing the bytes, and
the acceptance method that uses them. That is UBI-294.

### Amendment: rendered_hash and loopback acceptance (2026-11-15, UBI-294)

**New, optional, additive field**: `Acceptance.rendered_hash`, a new
`Acceptance.method` value, `loopback`, and a place in the ledger store to
keep what the renderer (amendment above) produced.

With an agent as a proposal's author, the proposal hash proves the
applied change matches the accepted one. It does not prove what the
human who accepted it was looking at, and the agent writes
`intent.summary` itself. `rendered_hash` records that: the SHA-256 of the
exact bytes shown to the approver.

#### Storage: content-addressed, beside proposals

`core.LedgerStore` gains `ReadRendered` and `WriteRenderedIfAbsent`. The
git-directory store keeps renders at `ledger/rendered/<hash>.render`; the
blob store at `rendered/<hash>.render`. Writes are create-only, and the
git store writes via temp file plus hard link, so a crash never leaves a
partial render under a real name. Nothing deletes them:
`ledgerstore.OrphanedProposals` only ever lists `proposals/`.

Rejected: inside the proposal JSON (every chain walk would pay for it);
re-render on demand (relies on the renderer never changing, which is exactly what
would make a stored hash unverifiable); beside `.ubx/plans/` (pruned
working state).

#### Write order, enforced rather than described

`Ledger.StageRender` renders, hashes, stores if absent, reads back, and
returns the **stored** bytes for display. `AcceptFromLoopback` then
refuses unless the bytes are stored and verify against `rendered_hash`
(`ErrRenderNotStored`, `ErrRenderedHashMismatch`), **and** the proposal
being accepted re-renders to those same bytes (`ErrRenderMismatch`). A
crash between the two leaves an orphan render, never an acceptance
pointing at nothing. An approval given while looking at one proposal
cannot be attached to another.

#### `loopback`, and what `approvers` says

A loopback acceptance's `approvers` is always exactly
`["loopback:presence"]`. The channel attests that someone at the machine
clicked, and nothing about who, so it records no OS username. `local`
is unchanged: it still records the OS user, since a human typing `ubx
accept` in their own shell is at least weak evidence, and records
already written keep their meaning.

`rendered_hash` is plain SHA-256 of the bytes, not domain-prefixed like
proposal hashes. Renders live in their own namespace, and a plain hash
lets anyone holding the bytes check a record with `sha256sum` alone.

#### No `schema_version` bump, and no forward-compatibility hazard

`Acceptance` is excluded from hashed content (§Canonical hashing), so the
new field cannot move any proposal's hash, and an absent field reads as
before (tested against a hand-written pre-change entry). Unlike
`Modification.sources` (UBI-285), a binary predating this field that
drops it on read still verifies the chain, because nothing it drops is
hashed.

#### Not in this amendment

`ubx verify` re-checking a `loopback` acceptance is UBI-298. Nothing calls
`AcceptFromLoopback` yet; the loopback page that will is UBI-295.

### Amendment: `pr_merge` and `pr_review` removed; their fields kept read-only (2026-11-15, UBI-300)

**No shape change.** `pr_merge` and `pr_review` are no longer written: the
pull-request workflow that produced them, `ubx accept --from-merge` and
`ubx server`, is gone. `Acceptance.method` takes `local` or `loopback` going
forward.

The fields only those methods wrote stay on `Acceptance`, read-only:
`platform`, `merge_sha`, `pr_number`, `proposal_file` and `review_comment`.
Acceptance is excluded from hashed content, so removing them would move no
hash. It would, however, make every existing record silently lose its
merge commit, pull request and approvers on read, and a record that reads
but no longer says what happened is the failure this change must not
cause. `core.RemovedAcceptanceMethod` identifies the two methods, and
`ubx verify` reports such records as from a removed method, without
re-deriving, failing or changing the exit code.

No `schema_version` bump: nothing written changes shape, and nothing
already written is reinterpreted.

### Amendment: apply verifies before it ships (2026-12-20, UBI-324, ADR 0009)

**One new, optional, additive field**, `ApplyRecord.acceptance_tier`, and
two read-time refusals. No `schema_version` bump on either object family.

#### Reads verify addressing

`Ledger.Read` recomputes a proposal's content hash and refuses unless it
equals both the id the entry is filed under and the entry's own `id`
field. Two sentinels:

- `ErrLedgerEntryAltered`: the content no longer hashes to its id. The
  message names the file, says nothing depending on it was used or
  applied, and says to run `ubx verify` and restore the file from version
  control, or to plan an intended change rather than edit the ledger.
- `ErrLedgerEntryNewerFormat`: the content does not hash to its id **and**
  the entry carries fields this binary does not declare, so the mismatch
  may be this binary's. Refused all the same, with "upgrade ubx".

That second case is a change to forward compatibility. Before this
amendment an older binary reading a newer ledger warned once and read on
(`warnIfNewerLedgerFormat`); the hazard was confined to `ubx verify`
mis-reporting. Now every reader of such an entry refuses until the binary
is upgraded, because an entry that cannot be checked looks exactly like an
altered one. `ubx verify` alone reads unverified and keeps its behaviour.

#### What executes

| `acceptance.method` | apply | checked first |
|---|---|---|
| `loopback` | executes | `ledger/rendered/<rendered_hash>.render` exists and its bytes hash to `rendered_hash`; not re-rendered |
| `local` | executes, convenience tier | nothing beyond the chain: there is no record of what was shown |
| `pr_merge`, `pr_review` | refused, naming the removal | — |
| anything else, `""` included | refused | — |

These are checked by `core.Ledger.CheckExecutable`, called through
`ReadForExecution`, which also walks the chain first so that an altered
ancestor is refused before a provider starts, not when the fold reaches
it.

#### `ApplyRecord.acceptance_tier`

`"loopback_render_checked"` or `"convenience"`, set before the first
provider call and sealed into the record's hash like every field but
`id`. Absent only on records written before this amendment. Additive and
`omitempty`, so a record without it hashes exactly as before; a binary
predating the field drops it on read and recomputes a different hash for
records that carry it, the same additive-field hazard `Modification.sources`
documents (UBI-285).

#### Not in this amendment

ADR 0009 part 4. `acceptance` stays outside the content hash, so a
fabricated acceptance leaves `ubx verify` reporting the chain intact, and
a fabricated `loopback` acceptance passes apply if it names some other
genuine, intact stored render. Covering the acceptance with something
append-only changes the ledger format and gets its own ADR.

