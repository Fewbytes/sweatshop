# MCP server for sweatshop

Status: decided for epic `sweatshop-xw53`, 2026-12-24 (card `sweatshop-xw53.1`).

The king asked for an MCP server so an agent (Claude Code on a laptop, or a
station's agent) can read and act on the line. This document fixes the three
open questions (transport, principal, location), states where authority lives,
and names the tools per group so the child cards need no further design.

## Decision

1. **Authority stays at the station API.** The MCP server holds no policy. It
   translates a tool call into one `station.Client` call; the station
   authenticates the token, applies `cardActions` and the constitution, and
   records the event. A tool the principal may not use returns the station's
   403 text verbatim. The server never checks roles, never filters labels and
   never caches a decision. If a rule is missing, it is added in `line/station`,
   where every other client benefits.
2. **Transport: stdio.** One server process per MCP client, started by the
   client (`sweatshop mcp`). No listener, so no new port, TLS or session
   handling. HTTP is rejected for now (see below).
3. **Principal: the caller's own token, resolved as the CLI resolves it.** The
   server is a client of the line, not a station of its own, and mints nothing.
4. **Location: a `sweatshop mcp` subcommand** in `line/cmd/sweatshop`, with the
   tool code in a new package `line/mcpserver`. No separate binary.

The proposal on the card, "wrap the existing client so the station enforces
authority", is accepted with one refinement: wrap the Go client
(`station.Client`), not the `sweatshop line` command line.

## Wrap `station.Client`, not the CLI

`sweatshop line …` and `sweatshop cards …` are thin shells over
`station.Client`. Shelling out from the MCP server to them would add argument
quoting, stdout parsing and a second process per call, and would lose typed
errors. Calling `station.Client` directly gives the same authority path (the
same HTTP routes and tokens) with typed inputs and outputs. Where a CLI command
has logic of its own that a tool needs (for example `line sync` fetching master
into a checkout), the logic moves into the client or a shared function that both
the command and the tool call; it is not copied.

## Principal and token

The server runs in one of two modes, chosen by what is in the environment:

| Mode | Where | Token source | Role |
|---|---|---|---|
| Owner | the king's or owner's machine | `lines.toml` entry picked by the checkout's git remotes or `--line`, token via `cardsclient.ResolveToken` (`keychain:` or `file:`, never a bare value), ssh tunnel via `cardsclient.OpenTunnel` | `owner` |
| Station | inside a station container | `SWEATSHOP_LINE_URL` and `SWEATSHOP_LINE_TOKEN`, as `sweatshop line` reads them | the station's own role |

`sweatshop mcp` uses the station mode when `SWEATSHOP_LINE_URL` is set and the
owner mode otherwise; it fails with a message naming both when neither works.
`--line NAME` forces owner mode for that line. The connection code is the one
`cardsClient` in `line/cmd/sweatshop/cards.go` already has; the MCP command
reuses it rather than growing a third way to reach a line.

### Dedicated king token

The king's MCP over ssh uses its own owner token, not the one the CLI uses, so
it can be revoked alone. Mint it on the line host:

    sweatshop line station add --dir D --role owner --name king-mcp

Put the printed token in the `lines.toml` entry the MCP client reads (a
`keychain:` or `file:` reference). Revoke it with
`sweatshop line station remove --dir D --name king-mcp`, then restart serve; the
other owner tokens keep working and the removed one gets 401. The event log
names `king-mcp` on every write made through it. See
`design-docs/named-tokens.md`.

Consequences:

- **No new authority.** A station's MCP can do exactly what its token already
  allows with `sweatshop line`. A maker's MCP cannot approve, relabel or
  propose a constitution change, because the station refuses it.
- **Tool lists are static.** Every group registers all its tools whatever the
  role, so the tool names stay literal and searchable. A tool the role may not
  call fails at the station with its 403 message, which tells the agent what to
  do instead. Some tools are therefore unusable by some roles in practice (for example card
  `offer` is for the viceroy and owner only in `cardActions`); each tool's description says which
  roles the station accepts, and a test per tool proves the 403 reaches the
  caller unchanged.
- **Tokens never appear in tool input, tool output, logs or errors.** The
  server logs the line name and tool name only. The agent cannot choose a
  token or a URL: a tool that took one would let a prompt-injected agent send
  the token elsewhere.
- **One principal per server process.** Acting as a second principal means a
  second `sweatshop mcp --line OTHER` entry in the MCP client's config.

## Recording

The station already records every write route as an event naming the calling
station (`recordEvent`), so write tools are recorded under the caller's station
with no work in the MCP server. The server adds no event kinds. Reads are
recorded in the station API log (`station api: station=… route=…`) as for any
client. A child card must not add an MCP-side audit log: a second record of the
same fact can disagree with the first.

## Tools

Names are the literal MCP tool names. Each wraps the `station.Client` method
in the right column; the child card named in the heading implements and tests
the group. Inputs are typed objects (JSON schema from Go structs), outputs are
the station's JSON.

### Skeleton (`sweatshop-xw53.2`)

The `sweatshop mcp` command, the stdio loop, connection and token resolution
as above, tool registration through one literal table, and one tool as a
proof: `line_status`. Every group below adds its tools to that table.

### Cards (`sweatshop-xw53.3`)

| Tool | Client method |
|---|---|
| `cards_list` | `CardsList` (`ListFilter`: status, label, parent, ready) |
| `cards_show` | `CardShow` |
| `cards_create` | `CardCreate` |
| `cards_comment` | `CardComment` |
| `cards_close` | `CardClose` |
| `cards_offer` | `CardOffer` |

The backlog is `cards_list` with `ready` set; there is no separate tool.

### Labels (`sweatshop-xw53.4`)

| Tool | Client method |
|---|---|
| `cards_label_add` | `CardLabels` (`LabelChange` add) |
| `cards_label_remove` | `CardLabels` (`LabelChange` remove) |

The constitution's label allowlist is enforced by the station
(`Viceroy.MayLabel`); the tool passes the label through and returns the refusal.

### Station status, read-only (`sweatshop-xw53.5`)

| Tool | Client method |
|---|---|
| `line_status` | `Status` |
| `line_stations` | `Status` (liveness part) |
| `line_andon` | `Status` (andon part) |
| `line_events` | `Events` (`since`, `card`, `station`) |
| `line_logs` | `Logs` (`since`, `station`) |

`line_stations` and `line_andon` are views of one `Status` call kept as
separate tools so an agent asking one question gets a small answer.

### Reports, read-only (`sweatshop-xw53.6`)

| Tool | Client method |
|---|---|
| `reports_list` | `ListReports` (`prefix`: kaizen, heijunka, gemba, ci) |
| `reports_get` | `GetReport` |
| `reports_presign` | `PresignReport` (TTL capped by the constitution, enforced by the station) |

### Sync (`sweatshop-xw53.7`)

| Tool | Client method |
|---|---|
| `sync_dolt` | `DoltSync` |
| `sync_master` | `SyncMaster` |

The station's once-a-minute limit error is returned verbatim.
`sync_master` fetches into a checkout, so it takes a `repo` path argument that
must be inside the working directory the MCP client started the server in; the
server rejects any other path.

### Config (`sweatshop-xw53.8`)

| Tool | Client method |
|---|---|
| `constitution_get` | `ConstitutionGet` |
| `constitution_log` | `ConstitutionLog` |
| `constitution_propose` | `ConstitutionPropose` |

`constitution_propose` only posts the proposal to the channel; the amendment
needs the king's approval there, as it does from the CLI.

## Out of scope

Andon pull and clear, `merge`, `attest`, workload requests, controller routes,
viceroy succession, deploy and acceptance routes. They need signed envelopes or
bundles, or act as infrastructure roles, and no agent asked for them. Adding a
group later is a new child card against the skeleton, not a change to this
decision.

## Rejected alternatives

- **HTTP transport (streamable HTTP).** Needs a listener, its own
  authentication in front of the station's, and a decision about which
  principal each connection acts as. That is a second authority. If a hosted
  or shared MCP is ever wanted, it is a new design: per-connection tokens
  passed through to the station, never a server-held token.
- **A server-held privileged token** shared by all callers. It would make the
  MCP the place where authority is decided, which is the thing this design
  avoids.
- **Shelling out to `sweatshop line`/`cards`.** Rejected above.
- **Separate binary.** Another thing to build, sign and install, for a command
  that is a few hundred lines over libraries `sweatshop` already links. The
  subcommand ships with every `sweatshop` install, including the station
  image.
- **Role-filtered tool lists.** Needs the server to know the role's grants, a
  copy of `cardActions` that drifts. The station's refusal is the single
  source.

## Open questions

- Station agents (makers, kaizen) already use `sweatshop line` from their
  shell. Whether the station image should register `sweatshop mcp` in
  `station/entrypoint.sh` is a separate decision after the owner mode is in
  use; nothing here requires it.
