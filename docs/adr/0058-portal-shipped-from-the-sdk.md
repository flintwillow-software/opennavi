---
status: proposed
date: '2026-12-23'
supersedes: []
amends:
  - ./0049-the-portal-tui-is-a-tabbed-client.md
  - ./0021-principals-trust-and-policy.md
tags:
  - adr
  - portal
  - tui
  - presentation
  - cli
  - packaging
---

# 0058 — Portals are commands of one SDK binary, not parts of each navi

## Context

Each navi binary today carries the client half of the portal: the `navi/cli`
roles (`portal`, `thought`, `health`) and the `portal/tui` package. A navi
that wants a TUI compiles the Charm stack into its own binary, carries a
`portalDefs()` table naming a `tui` portal, and offers a `portal <name>`
subcommand. `cmd/navi`, `templates/navi-standard`, and `repos/navi-bastilli`'s
`cmd/bastilli` are the same code three times.

The problem is not the duplication as such — it is what the arrangement makes
true:

1. **A navi's binary grows the Charm stack whether or not its author wants a
   TUI.** A navi's capability surface is supposed to be its binary
   (ADR 0014/0006); a TUI is a *viewer* for that surface, not part of it, yet it
   cannot be left out without hand-deleting the CLI roles as well.
2. **A navi cannot choose to have no portal.** `portal.Portal` is a composition
   item, `navi.PortalDefs` is a second declaration of the same thing, and
   `navi/cli/portal.go` hard-codes `tui.RunAttached` as the only transport — so
   "leave the portal out" is not a supported shape.
3. **The client is pinned to the navi that ships it.** Five navis means five
   copies of the client and five places to update when the TUI ships a fix. The
   portal protocol is already versioned (`portal.StreamVersion`), which is the
   point: what a client needs is a compatible *navi*, not a matching *binary*.

Everything the client needs is already SDK-side: `portal/gateway.Client` is an
`object.Surface` + `portal.Stream`, `portal/tui` is a model over one, and
`portal/gateway` is the server half with its `X-Navi-Stream-Version` header.
What is missing is a **home for the clients** — and the portal-name machinery
that already exists in `navi/cli/portal.go` is pointing at it: it reads
`PortalDef`s, resolves an endpoint, and dispatches on a name. It just lives in
the wrong binary.

## Decision

1. **One SDK binary carries the portal commands: `cmd/opennavi`.** It is the
   CLI an operator installs once — no composition root, no queue, datastore,
   provider, or model — and its commands are the portals *and* the client roles:

   ```
   opennavi portal                    list the portals this binary carries
   opennavi portal tui [--url …] [--peer …]   the terminal portal
   opennavi portal gui [--url …]              a graphical portal, when one ships
   opennavi thought …   opennavi health …     the client roles `navi/cli` has
   ```

   A portal is a **command under `portal`**, selected by name
   (`opennavi portal <name>`). It is the only thing that links a real UI; a
   navi is a headless composition and links none of it.

   The names are settled with the move: the example navi that lives in
   `cmd/navi` today becomes the **`navi-standard`** navi
   (`templates/navi-standard`), and the current kitchen-sink `navi-standard`
   is renamed **`navi-full`**. `cmd/navi` as a name is retired; the operator's
   client is `opennavi`.

2. **`navi/cli` becomes the place a portal developer registers a client.** The
   registry is the existing shape, promoted: `cli.PortalDef{Name, Description,
   Run func(ctx, endpoint, creds) error}` (the name/description table is already
   there; `Run` is the new part, replacing the hard-coded `switch name { case
   "tui": … }` in `navi/cli/portal.go`). Adding a portal is adding a `PortalDef`
   in `cmd/opennavi/main.go` and its package; the CLI's listing, endpoint
   resolution, credential flags, and dispatch come for free.

3. **A navi's half is one server, not a client.** The SDK names the contract a
   navi serves as `portal.Server` — the gateway's capability: the unified
   stream (`GET/POST /portal/stream`), the control channel, the object surface
   (`_types`, `/{type}`), and the stream-version header. Composition gets one
   helper (working name `navi.WithPortal(addr, opts…)`) that mounts the gateway
   and a control portal the way a navi does today.

   **A navi declares it serves a portal by importing the portal packages and
   composing `navi.WithPortal`** — the import graph is the capability surface
   (ADR 0014/0006), so a navi that does not import them cannot serve those
   connections, and one that does says so in its composition. The address stays
   a deployment setting (`NAVI_PORTAL_ADDR`), not compiled in.

4. **The in-process TUI and the per-navi portal table are removed.**
   `portal/tui`'s `Portal` type (`Start`/`Stop` over a `tea.Program`),
   `navi.PortalDefs`/`n.PortalDefs.Register`, `cli.PortalDef`-in-the-navi's-
   binary, and every navi's `portal` subcommand go. A portal is a *door a navi
   serves*; the only TUI is the one in `cmd/opennavi`. This is the breaking
   change the design accepts.

5. **The portal command addresses a navi the operator names, from a peer list
   resolved by OS convention.** `opennavi portal tui` takes an endpoint
   (`--url`, positional, `$NAVI_PORTAL`) or a named **peer** from a peer list —
   a YAML file of `{name, endpoint, credential-ref}` entries read from the
   operator's config area, resolved by OS convention
   (`$XDG_CONFIG_HOME/navi` else `~/.config/navi` on Linux/BSD,
   `~/Library/Application Support/navi` on macOS, `%AppData%\navi` on Windows),
   with `$NAVI_CONFIG_DIR` / `$NAVI_PEERS` overriding.

   Each entry is a peer the CLI dials, and the list carries both kinds: a
   **navi** (a gateway endpoint) and a **relay** (a `kind: relay` entry naming
   the scopes to ask about). The CLI dials all of them; a relay answers a
   scope query with the signed presence assertions navis broadcast to it
   (ADR 0042 decisions 1-2), the CLI verifies each against the operator's pinned
   trust store, and the verified navis join the peer list. A relay entry may
   name `*` (or omit `scopes`) to ask for **everything the calling principal may
   see**; the relay decides that listing by validating the principal's access.
   Navis broadcast presence; nothing on a navi writes the operator's peer list.

   **The relay forwards; the navi authenticates.** The relay is a message
   forwarder between principals — never a trust authority (ADR 0024 decision 5).
   The navi validates the requester's identity on the p2p portal binding exactly
   as it does on the HTTP gateway (ADR 0021), with the same credential the CLI
   presents everywhere: the hub's `default_credential` (or a per-peer override).
   A **navi must allow the relay as a peer** — declare and trust the relay's
   principal — before the relay may forward streams for p2p clients; a relay it
   has not allowed cannot transparently become one. Discovery is a hint, never
   permission.

   Compatibility is the stream version, read on the opening stream and refused
   when unknown — no new handshake and no assumption that the navi's SDK
   version matches the CLI's.

6. **What stays on the navi's side.** `navi/cli`'s `thought`, `health`, and
   `enqueue` remain callable from a navi (they build no navi and link no UI), so
   a navi with no terminal still has its admin verbs. They are the same code the
   `opennavi` binary runs as commands — one implementation, two entry points.

## Consequences

- A navi binary no longer contains a terminal UI. The `navi-standard` template
  loses its `NAVI_STANDARD_TUI` opt-in, its in-process `tui.NewPortal()`
  registration, and the TTY/log-routing special cases that existed so a log line
  would not paint over a frame; the template's portal table and `portal`
  subcommand go. The playground runs a navi headless and attaches
  `opennavi portal tui`, which is the same shape a deployment uses.
- **Three names move together**: `cmd/navi`'s example navi becomes the
  `navi-standard` template; the current `templates/navi-standard` becomes
  `navi-full`; and `cmd/opennavi` is the new operator CLI. Every doc that says
  "`cmd/navi` is the reference navi" updates in the same change (README,
  `docs/architecture/overview.md`, the `justfile` targets, the template
  READMEs).
- The `portal/tui` package's tests that assert *portal-component* behaviour (a
  `Portal` started with `Deps`, `Done`, `Stop`) go with the type; the model
  tests stay, because the model is unchanged.
- One binary carries the clients. A navi author never sees the Charm stack, and
  an operator updates one tool to get a TUI fix for every navi they own.
- `portal.Server` is now the contract an out-of-repo portal *server* (a web UI,
  a bot) can implement too — the SDK already has the framing in
  `portal/gateway`; this names the interface it satisfies.
- The navi importing a portal package is a capability decision, visible in the
  binary; a navi with no portal import cannot be driven over the network at all.
- The navi authorizes the relay by declaring it a peer, so a deployment that
  never names a relay cannot have one forward for it.
- Two things become deployment artifacts rather than code: the peer list and
  the credential reference each entry carries. The trust-store document
  (ADR 0021 decision 6) is unchanged; a peer entry holds a *reference* to a key,
  never the key.

## Alternatives considered

- **Keep a per-navi TUI and add a flag to omit it.** Rejected: it leaves the
  Charm stack in the navi's dependency graph (the build-time capability surface
  is the binary), and it does not give the operator one client for many navis.
- **A separate module `opennavi/tui` a navi imports.** Rejected: it still makes
  the navi the distributor of the client, so five navis still mean five clients,
  and the `portal` role survives only to choose among them.
- **A separate `opennavi-tui` binary beside `opennavi`.** Rejected: one binary
  with `opennavi portal tui` / `opennavi portal gui` is the same program with a
  command per portal instead of a program per portal; a second program would
  have to re-learn the peer list, the credential flags, and the client roles.
- **Per-navi portal commands** (`bastilli portal tui`). Rejected: a command in
  the navi's binary defaults to *that* navi, so it cannot be "the portal"; the
  navi still links the UI; and the hub (peer list, client) belongs to the
  operator's machine, not to one of the navis being driven.
- **A portal running in-process inside the navi** (today's `tui.Portal`).
  Rejected: it is the coupling this change removes — the navi owns the screen,
  the log routing, and the terminal.
- **Version negotiation / a capability handshake.** Rejected: the stream
  version header is already the refusal point (ADR 0019 decision 9), and a
  handshake would add a second source of truth to keep in sync.
- **Let the relay authenticate clients on the navi's behalf.** Rejected: the
  relay is a forwarder, not a trust authority; the navi verifies the requester
  itself, and must allow the relay as a peer before it forwards for p2p
  clients.

## Open questions

None at acceptance. Two things are deliberately deferred, not undecided:

1. **Multi-tier relays** (a relay's navis reachable only through another
   relay — ADR 0042 decision 7's cross-relay path). The design leaves room for
   them — relay entries are peers, presence assertions carry multiaddresses, and
   queries are scope-based — and the work is filed separately at low priority.
2. **The hub UX details** live in the companion design note
   ([`docs/design/navi-tui-ux.md`](../design/navi-tui-ux.md)), not in this ADR.

## Related

- [ADR 0017](./0017-navi-state-as-typed-objects.md) — the object surface a remote client renders; unchanged, now addressed through a served portal
- [ADR 0019](./0019-portal-transport-bindings.md) — the unified stream and its version header; the compatibility point this ADR leans on
- [ADR 0021](./0021-principals-trust-and-policy.md) — the trust store a peer entry references, never carries
- [ADR 0049](./0049-the-portal-tui-is-a-tabbed-client.md) — the tabbed client model; unchanged, now hosted by `cmd/opennavi`
- [ADR 0014](./0014-connectors-are-bidirectional-service-integrations.md) — the capability surface is the binary; the reason the TUI leaves it
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — relay discovery, signed presence assertions, and the pinned trust store a relay source verifies against
- [`docs/design/navi-tui-ux.md`](../design/navi-tui-ux.md) — the hub's screens and the peer/settings/trust files
