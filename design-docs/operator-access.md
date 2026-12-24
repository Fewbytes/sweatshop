# Operator access and multi-machine lines

Status: draft for the owner's review, 2026-12-21.

Three problems, one design:

1. The operator (the owner, working from a laptop) needs to land code the line
   did not write, without going through GitHub and without weakening the
   witness.
2. Cards filed or changed on the laptop take hours to reach the line, and line
   writes take as long to come back (telemetry-nerd, 2026-11-16 and again
   2026-12-20).
3. A line runs on one host. Makers should be able to run on several.

## What exists

- **Submissions are bundles over HTTP.** `POST /v1/merge` takes a git bundle
  and a station token; the witness runs the required checks and the guard lands
  the commit if its first parent is master. Nobody pushes to `remote.git`; its
  pre-receive hook rejects every ref but `refs/line/candidates/*`, and serve
  writes refs directly.
- **Reading master is a bundle too, for the viceroy.** `GET /v1/sync?have=C`
  returns master as a bundle.
- **Everyone else reads `remote.git` by host path.** Makers, kaizen and the
  viceroy bind-mount `<line dir>/remote.git` read-only. The path is fixed by
  `line/linedir`; `/root` is mode 700, so no non-root host user can read it.
- **Cards go through serve for stations** (`/v1/cards`, the maker's API cards),
  but the card store is a Dolt database on the host whose upstream is
  `refs/dolt/data` on GitHub. Nothing pulls or pushes it on a timer
  (`sweatshop-13r`, `sweatshop-uiwi`); the viceroy can trigger a sync by hand
  (`sweatshop-yy4e`).
- **Approval is the `line` label.** `/approve` adds it; the station refuses it
  to the viceroy. Any `bd` with write access to the Dolt upstream can add it.
- **GitHub is a storage mirror.** `line mirror` pushes master fast-forward and
  fast-forwards the line from GitHub only when a push is refused because
  GitHub is ahead. A diverged mirror is a gauge, not a repair.
- **One controller per host** runs workload requests
  ([line-controller.md](line-controller.md)); scheduling across hosts is out of
  that design.

## Principles

- **serve stays the only writer** of the line's master, its refs and its card
  store. Every other path is a request to serve, or a mirror serve reads from
  and checks.
- **Trust keys, not hosts.** GitHub, the laptop and the network are
  transports. What the line accepts from the operator it accepts because of a
  signature or a token it can check itself.
- **No new write path skips the witness** except the ones listed here, each
  recorded as an event naming the key that used it.

## 1. Operator code changes

### Identity

The constitution gains an owner section, changed only by owner amendment like
the rest of it:

```toml
[owner]
# ssh public keys (git's ssh signing, gpg.format = ssh) whose signatures the
# line accepts as the owner's. One per machine the owner works from.
signers = ["ssh-ed25519 AAAA… avishai@laptop"]
```

The owner signs commits with the same ssh key they already use
(`git config gpg.format ssh; git config user.signingkey …; commit.gpgsign
true`). The guard verifies signatures itself with `ssh-keygen -Y verify`
semantics against `owner.signers`, never against a host's or GitHub's view of
the key.

An **owner commit** is a commit signed by one of `owner.signers`. Owner commits
may touch gemba-gated paths (`station/**`, `justfile`, `acceptance/**`): the
owner outranks gemba.

### Route A: `sweatshop land` (the normal path)

```
sweatshop land [--line L] [REV]     # default REV = HEAD
```

1. Fetch the line's master (as a bundle, see Read access below).
2. Refuse locally if any commit in `master..REV` is unsigned or signed by a
   key outside `owner.signers`, so the operator learns before the round trip.
3. If master moved and `REV` is not on top of it: with `--rebase`, rebase,
   re-sign and continue; otherwise stop and say so.
4. If `master..REV` is more than one commit, submit them as one merge commit
   whose first parent is master, made and signed on the laptop, so the guard's
   first-parent rule holds and each commit keeps its own signature.
5. `POST /v1/merge` with the bundle and the owner token (`sweatshop-d6db.1`).
6. Print the witness's result and the landed commit.

The witness runs the required checks as for any candidate. The guard
additionally verifies every new commit's signature when the submitting station
is the owner. A rejected signature is a 403 naming the commit.

**Unchecked landing.** When the line itself is broken (CI cannot pass, andon
pulled), `sweatshop land --unchecked` lands an owner commit without running the
checks. The attestation records `checks: skipped (owner)` and the event names
the key, so it shows in the run log and in kaizen's review. Open question:
whether this needs a second factor (a confirming `/approve` on the channel).

### Route B: import from GitHub

GitHub stays a storage mirror, but serve also reads it on a timer, so the
owner can push to GitHub from anywhere and the line picks it up:

1. Every 5 minutes (configurable, `[[remotes]] import = "5m"`), fetch the
   mirror's master into `refs/line/import/<mirror>`. No webhook, no reliance
   on GitHub features.
2. If the fetched tip is already in master, stop.
3. Verify that every commit in `master..import` is an owner commit. If any is
   not, import nothing, raise andon naming the commit and the mirror, and set
   the divergence gauge. GitHub's own permissions never decide what lands.
4. Build `merge(master, import)`, first parent master, signed with the line's
   witness key, and submit it as a candidate. This one form covers both a
   fast-forward and a diverged mirror. A merge conflict imports nothing and
   opens a card for the owner ("merge line master into GitHub master and push
   again") with andon.
5. The witness checks it and the guard lands it like any candidate. The next
   publish pushes master to GitHub as a fast-forward again.

Importing replaces the current pull-on-refused-push in `line/mirror`.

Policy change: the beads memory "never commit to or merge into origin; if a
push is rejected, investigate, do not merge" becomes "the owner may push
signed commits to the GitHub mirror; the line imports them". Update the memory
when route B lands, not before.

### Read access

Nobody needs write access to `remote.git` any more: submissions are bundles
over the API. So read access is the only host-level change.

- Move the repository to `/var/lib/sweatshop/git/<line>.git`, set by a new
  `remote` key in `line.toml` (default: the old path, so nothing moves until
  the owner moves it). Owned by root, mode 755/644 as today, readable by all.
- A `git` system user with `git-shell` as its login shell, one key per person
  in its `authorized_keys`, can clone and fetch
  `git@host:/var/lib/sweatshop/git/<line>.git`. It cannot push: the hook
  already rejects everything a non-serve writer could send, and the `git`
  user has no write permission on the files.
- The `sweatshop` client fetches through the station API instead
  (`GET /v1/sync` opened to the owner role), so a laptop needs no ssh account
  on the line host at all. Both work; the API one is what multi-machine
  stations use too (section 3).

Because nothing but serve writes, the group-writable-repository problem
(`gitx` forcing 0644, `core.sharedRepository`) never arises.

## 2. Cards

### One writer, two ways to reach it

- **Through serve** (preferred): `sweatshop cards …` with the owner token
  (`sweatshop-d6db`). The write is on the line the moment it returns.
- **Through Dolt** (for tools that speak only `bd`, e.g. the beads plugin on
  the laptop): the laptop writes its local store and `bd dolt push`es; the line
  pulls within a minute and pushes its own writes back within 30 seconds of
  making them (`sweatshop-13r`, `sweatshop-uiwi`). Dolt merges cell by cell; a
  real conflict raises andon with the card ID and never forces.

The laptop side of the Dolt route needs one more piece: push after each write.
`sweatshop cards sync` runs `bd dolt pull && bd dolt push` against the laptop
store; a beads hook (or the client's wrapper around `bd`) calls it after
writes. Until then the owner runs it by hand.

### A token per client

Each owner-side client gets its own named owner token, so one can be revoked
without touching the others. The king's MCP over ssh uses a dedicated one:
`sweatshop line station add --dir D --role owner --name king-mcp` mints it and
`sweatshop line station remove --dir D --name king-mcp` revokes it (restart
serve to apply). Removing the last owner token needs `--force`. Details in
`design-docs/mcp-server.md` and `design-docs/named-tokens.md`.

### Approval is a ledger entry, not a label

Once cards can arrive over Dolt from anywhere that can write the Dolt
upstream, the `line` label stops proving anything. So:

- serve records every approval (the king's `/approve`, an owner `approve` or
  `create --approve`, a delegation, an approved or pre-approved epic) as an
  approval entry keyed by card ID, with its source. The label stays, as a
  view of the ledger.
- After every pull, serve compares: a card carrying `line` without an approval
  entry is treated as proposed, gets `line-proposed`, loses `line`, and the
  channel gets one line naming the card and that its approval came over Dolt.
  The owner approves it with one command or one reaction.
- `sweatshop cards show/list` print the approval state from the ledger
  (`sweatshop-d6db.3`).

This also closes today's gap where any `bd` user with GitHub write access can
put a card on the line.

## 3. Multi-machine lines

### Shape

One **control host** per line runs serve, the line's git repository, the card
store, `line.db`, the witness, the channel, the mirror and the viceroy. Any
number of **worker hosts** run a `line controller` each and the stations it
starts: makers, kaizen, gemba, and the witness's check runs. This is
scale-out of stations, not high availability: when the control host is down,
the line is down.

### What has to change

| Today | Multi-machine |
|---|---|
| Stations bind-mount `remote.git` read-only | Stations fetch master as a bundle from `GET /v1/sync` (opened to every station role, rate-limited) into their own clone; submissions are already bundles |
| Stations reach serve at `host.containers.internal:PORT` or the line network | serve listens on a private network between hosts (WireGuard), `line.toml` `url` is that address; station tokens already authenticate every call; TLS on that listener |
| One controller per host, serve assumes it | Controllers register with serve (host name, capacity, labels). Each workload request gets a placement (any host, or a label). Controllers poll serve for the requests placed on them, so workers need no inbound port |
| Images are `localhost/…` built on the host | Images are pushed by digest to a registry the workers can pull (a registry on the control host, or the GitHub registry); workload requests already require pinned digests |
| Station tokens are files on the host, mounted into units | Delivered by the controller as workload secrets (the `secrets` request kind, not yet implemented) |
| Witness check runs on serve's engine | Check runs are workload requests placed on a worker (line-controller phase 5) |
| A dead station holds its claim until someone notices | Claims carry a lease renewed by station heartbeats; a worker that stops reporting loses its claims after the lease, and its cards go back to ready |

Cards need no change: stations already use the API.

### Order

1. Stations read master through `/v1/sync` instead of the mount (removes the
   last host path a station needs).
2. serve on a private listener with TLS; `url` per worker.
3. Controller registration and placement; claim leases.
4. Registry and the `secrets` kind.
5. Check runs as workloads.

Steps 1 and 2 already let a maker on a second host work, with its controller
and units installed by hand; 3 to 5 make it routine.

## Cards to file

| Piece | Depends on |
|---|---|
| `[owner] signers` in the constitution; guard verifies owner signatures on owner submissions | `sweatshop-d6db.1` |
| `sweatshop land` client (bundle, local signature check, `--rebase`, merge for several commits) | the above |
| `--unchecked` owner landing, recorded in the attestation | the above |
| GitHub import on a timer: signature check, merge candidate, conflicts to andon; replaces pull-on-refused-push | owner signers |
| `remote` key in `line.toml`; move to `/var/lib/sweatshop/git`; read-only `git` user | — |
| `GET /v1/sync` for the owner and every station role | — |
| Approval ledger for every approval source; strip unrecorded `line` labels after a pull | `sweatshop-13r` |
| `sweatshop cards sync` and the laptop push-after-write hook | `sweatshop-uiwi` |
| Stations clone from `/v1/sync`, not the mount | `/v1/sync` for stations |
| serve private listener with TLS | — |
| Controller registration, placement and polling; claim leases | `sweatshop-75ch` |
| Registry for line images; controller-delivered secrets | `sweatshop-75ch` |

Existing cards this builds on: `sweatshop-d6db` (owner role and client),
`sweatshop-13r` and `sweatshop-uiwi` (two-way Dolt sync), `sweatshop-75ch`
(controller).

## Open questions

- Does `--unchecked` need a second factor on the channel, or is the owner
  signature enough?
- Route B signs the import merge with the witness key. Should the guard
  instead require the owner to sign the merge too, which means the owner
  merges on the laptop and the line only ever fast-forwards?
- One `[owner]` per line, or a host-wide owner keyring that every line's
  constitution names?
- For multi-machine: WireGuard between hosts by hand, or a tailnet?
