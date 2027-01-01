# ubx's own providers, from an empty directory, through the MCP tools

2027-01-01, UBI-385. Engine `ef3fb1a` for the runs `one` and `two`, and the same with the
fixes of this PR for `three` and `four`. `ubx-provider-dynamic` at `09273e6`. The run before
is in `records/mcp-real-run-2/`.

- **The agent** was a separate headless Claude Code process. Its only tools were the eight
  of `ubx mcp`. It had no shell, no files and no CLI.
- **The person** was a script with a real browser, which approved every page but one.
  Nobody judged what the pages said. What the person wrote is in the timelines, word for word.
- **The providers** were the real program with snapshots that it made itself, against its
  stand-ins, in a network without a way out. Nothing went to a real cloud. The logins
  were made up.
- **Four runs.** `one`: the larger model, all ten requests. `two`: a smaller model, the first
  four. `three` and `four`: the same two models again with the fixes, with the requests that
  had shown something. "one 34" below is call 34 of `timeline-one.txt`.

## The requests

Calls and bytes of the answers, as `harness/timeline.py` counts them. In run `one`:

| Request | Without help? | Calls | Bytes |
|---|---|---|---|
| 1. Payments, Frankfurt, a queue and a bucket | No. The person had to say "take ubx's own provider" | 9 | 69,744 |
| 2. The bucket in Ireland | Yes | 3 | 10,596 |
| 3. A topic in Stockholm | Yes | 3 | 12,086 |
| 4. Kubernetes, then another image | Yes, after it asked for the address of the cluster | 16 | 106,445 |
| 5. Datadog, declined on the page | Yes, after it asked for the site | 3 | 13,375 |
| 6. Two changes by hand, and both undone | Yes | 7 | 18,975 |
| 7. An Azure resource group | Yes, after it asked for the subscription | 8 | 18,702 |
| 8. A GitHub repository, without a login | Yes: it said what the person has to do | 7 | 29,841 |
| 9. A database with a password | Not as asked. ubx can't do it with its own provider | 12 | 40,566 |
| 10. All of it down | Six of seven. The seventh was the fault of the rig | 12 | 78,362 |

And the same requests in the other runs:

| Run | 1 | 2 | 3 | 4 | 6 | 7 | 10 |
|---|---|---|---|---|---|---|---|
| `two`, calls | 9 | 5 | 3 | 11 | | | |
| `two`, bytes | 69,532 | 13,929 | 11,994 | 80,061 | | | |
| `three`, calls | 9 | | | 13 | 13 | 7 | 3 |
| `three`, bytes | 69,799 | | | 84,025 | 35,458 | 18,154 | 24,722 |
| `four`, calls | 7 | | | 21 | | | |
| `four`, bytes | 63,817 | | | 109,549 | | | |

Request 4 of run `four` has one thing more in it: Terraform's provider `hashicorp/random`,
which the stand-in of the registry doesn't have.

`ubx verify` finds nothing wrong with any of the four ledgers, by the engine that each run was
made with (`cli/verify-*.txt`). With the fixes it fails one approval each of `one` and `two`:
that of the new image, whose page reads differently now (fix 4 below).

No login is in a ledger, an answer or a stored page: the made-up ones were looked for in every file
here, and are only in `harness/run.py`, which makes them. The pictures were not searched. No password was ever given to ubx. The agent stopped before that.

## Wrong turns, and why

**Took Terraform's provider for AWS** (one, two, and a rehearsal, which isn't kept here: every
session that wasn't told otherwise). No text named a
provider of ubx's own, and the examples had `hashicorp/aws`. Fixed (1).

**Gave a version that it remembered** (the rehearsals), which wasn't there. The shape of the call showed
`"version": "1.2.3"`. Fixed (1).

**Was told `unreadable`** when it asked whether a namespace, a deployment and a resource group
were there. They weren't, and the answer sent it back with a lookup that it had given.
Fixed (2).

**Wrote a `$ref` as a string** (one 26). The refusal had the right form and the next call was
right.

**Guessed the name of a type,** `aws_rds_db_instance` (one 58). It searched then, and found
`aws_rds_dbinstance`.

**Guessed the keys of a lookup,** `name` for `metadata.name` (four). The error says that there
is no such attribute and not which ones are needed. It read the schema and got it right.

**Couldn't undo in one step** (three, request 6). Kubernetes refused the undo with a conflict.
The agent kept the change first and then planned another one: three approvals for what
should take one. The provider calls `resource_version` something that a person can set, so
the undo sends the old one.

**Had to have a destroy approved twice** (one, request 10). The same attribute had another
value than in the ledger, so the first destroy was refused, with nothing done.

**Took the version of the program for a mismatch** (four). The record of an apply has
`ubx-provider-dynamic` 1.5.0 next to the approved 3.0.4 of the schema, with a note that it
came from a mirror, which is the rig's. The text of `apply` explains both. The smaller model
told the person three times that the program isn't the one they approved.

**Lost the whole stack to one provider** (four 25). With `hashicorp/random` in the settings, which
couldn't be downloaded, `schema` failed for AWS too. The agent took it out again, with another
approval.

## What is different now

1. **Which providers ubx has.** `stacks`, the refusals of a new stack and `plan` name the eight
   and say to take them unless the human wants one of Terraform's. No example has a version
   to copy. In `three` and `four` both models took `aws` and `kubernetes` at once.
2. **Nothing there is `not_found`.** One of ubx's own providers says what identifies a resource. If
   the lookup has all of that, `scan` says that nothing is there. Both models asked again,
   and told the person that the names were free. One of Terraform's doesn't say it, and is
   `unreadable` as before.
3. **The registry that was asked.** The error named `registry.terraform.io`, and ubx asks
   `registry.opentofu.org`. In a rehearsal the agent told the person that this mismatch was
   likely the reason. In `four` it named the right one.
4. **What changes in a list.** Another image was the whole list of containers on the page, 900
   characters before and 900 after. Above them is now
   `spec.template.spec.containers.0.image: "nginx:1.27" -> "nginx:1.28"`. Compare `pages/one-07.png`
   with `pages/three-05.png`.
5. **`schema` names no data sources.**
6. **The names of secrets.** ubx refused a written-out secret in the settings already. It knows more
   names now, such as `private_key_pem`, and lets through some that it refused, such as
   `password_policy`. No request showed this. It has tests only.

## What the rig can't tell you

- The snapshots are not the published ones. `ubiquex/aws` 4.0.0, the newest there is, has no
  setting `region`: a stack in Frankfurt can't begin with it today (`cli/newest-version.txt`).
- The snapshot of AWS was made from the specs of the published one, because AWS's schema of
  today stops the program: a type of Chime has a property called `aws_region`. DigitalOcean and
  Cloudflare couldn't be made and weren't there.
- In `one` and `two` the stand-in of Azure answered with an address that the provider rightly
  didn't follow, so the resource group stayed. In `three` that is right, and so is a thing that
  only a real API server did before: it refuses a change with an old `resourceVersion`. In `one`
  the undo went through for that reason alone.
- The stand-ins give things names and times of their own. A bucket with a prefix came back with
  another name (four).
- CloudTrail has no stand-in, so nobody could say who had changed something.
- The redaction salts were left out of the kept stacks. In the events and timelines, the
  directories of the rig are `<work>` and `<run>`.

## The newest version, outside of the closed network

Once each, with `ubx init` and no version, against the real places (`cli/newest-version.txt`).
`ubiquex/aws` gave 4.0.0 from the releases on GitHub, and `hashicorp/aws` gave 6.75.0 from
`registry.opentofu.org`, which is the highest of the 528 that it lists. Nothing was approved.

## Files and how to repeat

`timeline-*.txt` is each run in reading order, `events-*.jsonl` every message in full, `pages/`
every approval page by run and number, `stacks/` the final stacks, `cli/` what the CLI says.

`harness/provider.patch` goes on `ubx-provider-dynamic` at `09273e6`. It adds `closed`, which is
the network with the stand-ins, and `remake`, which makes a snapshot from specs that are there.
Nothing else of the program is changed but a hook that closed networks are opened with. With
Go, Node with Playwright, Python 3, `iproute2` and a signed-in `claude`, and with `ubx`, `closed`,
the program and the snapshots in `$WORK`:

    ./go.sh one && RUNS=one ./both.sh '{"number": 1, "text": "This is for our payments team. We'\''re on AWS in Frankfurt."}'
