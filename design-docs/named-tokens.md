# Several named tokens per role

Card `sweatshop-xw53.9`. King, 2026-12-24: `sweatshop mcp` over ssh should use
its own dedicated, revocable king token, not the owner token. HTTP/S transport
is dropped; stdio over ssh is enough.

## Where tokens live today

- A token is a station's credential. `line.toml` `[[stations]]` lists
  `name`, `role`, `agent_id`; the token is the file
  `<Dir>/stations/<name>/token` (`linedir.Station.TokenFile`), beside the
  witness key. (`lines.toml` on the king's machine only points at a token with
  `keychain:` or `file:`; it is the client side, not the line's store.)
- `station.New` (`line/station/server.go`) reads every station's token, rejects
  an empty or shared one, and `Server.authenticate` matches the bearer token
  against all stations in constant time. The matching `*Station` fixes role,
  agent ID and witness key.
- `linedir.AddStation` (`sweatshop line station add --name N --role R`) mints
  one: token, key, `line.toml` entry, and a trusted key in the constitution.
- The event log already records `Station: st.Name` on each action.
- The king's role is `owner` (`ownerRole`, `constitution.Roles`): "the king's
  laptop". Authority is by role, in `cardActions` and the handlers.

## Finding

The line already holds several tokens per role: a station is one named token,
and any number of stations may share a role. Acceptance items 1 (named, several
per role), 3 (a token of the owner role is the king) and 4 (event log records
the name) hold today. `station add --name king-mcp --role owner` mints the
dedicated MCP token with no server change.

The gap is revocation: there is no `station remove`, so a token can only be
revoked by hand-editing `line.toml`, the constitution trust list and deleting
the station directory, then restarting serve.

## Proposed change (minimal)

Keep the model; do not add a second token store. Add only:

1. **`linedir.RemoveStation` and `sweatshop line station remove --dir D --name N`.**
   It drops the `line.toml` entry, removes the station's `[[trust.keys]]` from
   the constitution (committed to `refs/line/constitution` as the owner path,
   like `addTrust`), and deletes `<Dir>/stations/<name>`. Serve picks it up on
   restart, as for add. It refuses to remove the last station of a role the
   line needs (the last `owner` is allowed only with `--force`), so a typo
   cannot lock the king out. Test: add two owner stations, remove one, the other
   still loads and authenticates; the removed token gets 401 from a server
   rebuilt on the line.
2. **Serve reload without restart** (optional, only if restart proves too
   disruptive): re-read the stations on SIGHUP. Not needed for the king's
   request; separate card if wanted.
3. **Docs**: `design-docs/mcp-server.md` says to use `station add --role owner
   --name king-mcp` for the ssh MCP token and `station remove` to revoke it.

## Implementation cards

- A: `line station remove` (item 1 above) with tests for revoke-one-keeps-others.
- B: document the dedicated king MCP token flow in `mcp-server.md` and
  `operator-access.md` (depends on A).
- C (optional): reload stations on SIGHUP.

Not proposed: a token table in `line.toml`, token expiry, or per-token scopes.
A token narrower than its role is a new role, added in `constitution.Roles`.
