---
status: accepted
date: '2027-01-01'
supersedes: []
amends:
  - ./0049-the-portal-tui-is-a-tabbed-client.md
  - ./0058-portal-shipped-from-the-sdk.md
tags:
  - adr
  - portal
  - tui
  - hub
---

# 0077 — The TUI is the hub: a fleet transport over N portal streams

## Context

[ADR 0058](./0058-portal-shipped-from-the-sdk.md) decision 5 and
[`docs/design/navi-tui-ux.md`](../design/navi-tui-ux.md) already decide WHAT the
operator's terminal is: one binary (`opennavi`), a peer list
(`~/.config/navi/peers.yaml`), a five-tab shell (`home · navis · chats · queue ·
settings`), and a pushed **navi page** for one navi in full.

The components those decisions name are written and tested, and they are
**unreachable**:

- `portal/tui` has the five tabs, the fleet grid, the navis directory, the
  cross-navi queue and chats tables, the navi page, the settings page, and the
  seams `SetPeers` / `SetHubSettings` / `SetFavouriteToggle` that feed them.
- `hub` has `PeerManager` (peers.yaml/settings.yaml/trust.yaml, dialling every
  peer, tracking state, `PeerRows`, relay discovery) — but since
  [ADR 0074](./0074-the-hub-dials-a-peer-over-two-transports.md) and
  [ADR 0075](./0075-multi-tier-relays.md) it **closes each dialled stream when
  the refresh finishes**, and it exposes no per-peer stream for anything to
  bind to.
- The shipped TUI is still the pre-0058 shape: `opennavi portal tui` →
  `navi/cli/portal.go` resolves ONE endpoint (`--url`, or `--peer` → ONE URL
  from the peer list) → `tui.RunAttached(ctx, endpoint, creds)` →
  `NewRemote(endpoint)` → `NewModel(transport)`, where the model is built over
  **one** `portal.Stream`.

So the model's fleet screens read an empty peer list, and the operator still
drives one navi at a time. Running two navis (bastilli, tutore) and more coming
(swe1/swe2/ppm) is the thing the TUI has to make fast, and it cannot.

## Decision

**The default — and only — TUI in the opennavi repo is the hub: one model over
the operator's peer list, holding one portal stream per navi peer.** The
single-nav attach (`--url` one navi → one `portal.Stream` → `NewRemote`) is
removed, not kept beside it. A single navi is the degenerate one-entry fleet of
the same model.

### 1. The model holds a FLEET of peer streams, one of which is *attached*

`portal/tui` gains a **peer-transport seam** beside the existing `Transport`
(`portal.Stream`):

```go
type PeerStream struct {
    Name   string      // the peer label (the same string every screen prints)
    Status string      // the peer's honest status word when the stream was handed over
    Stream Transport   // one navi's portal.Stream: its object surface, feed, control
}
```

The model is built over the fleet (`NewHubModel`), and the **attached peer** is
the one selected in the fleet table (default: the first reachable navi, else
the first). Everything the model already does — the queue list, the DAG, the
conversation, the writes — is done over the **attached peer's** stream; the
attached peer is switched with `AttachPeer(name)` when the navi page is opened
or a navis row is activated. **A navi page IS "attach to this peer"**: the
drill-down is an app feature over the same model, not a mode of the binary.

Every peer-scoped screen reads through the attached peer's stream; the
**fleet-wide** screens (home boxes, navis table, cross-navi chats, cross-navi
queue) read the **`PeerRows` projection of the hub's `PeerManager`** — the fleet
state the hub owns — and, for the chats/queue tables, the row set the model has
collected from every *attached* peer's page plus its live badges.

### 2. Per-peer streams come from the hub; the hub keeps them open

`hub.PeerManager` already dials every peer and owns the credential + dial-path
rules (ADR 0072/0074). It gains:

- `PeerManager.Attach(name, ctx) (*Stream, error)` — dials one peer using the
  same `dialPeer` the refresh uses (gateway or p2p by endpoint shape, the
  peer's credential else `default_credential`), opens the unified stream, and
  **hands the open stream over**. The manager keeps it open until `Close` or
  until the manager is closed, and re-dials it on `Refresh` (a peer that was
  unreachable is opened then; a peer already open is left alone).
- `PeerManager.Peers() []PeerState` grows a `Stream *Stream` field (nil when
  the peer is a relay, is down, or has not been dialled) so the TUI can bind a
  navi page to a peer's **own** stream without a second dial.

`Stream` is `peerClient` exported: `portal.Stream` plus the lifecycle. Both
bindings (`gateway.Client`, `p2p.Client`) already satisfy it (ADR 0072
decision 5), so this adds no wire vocabulary.

**The refresh no longer closes what the model is reading.** `Refresh` keeps its
current meaning for *stats* (it may open a short stream to read them when none
is open) but when a stream is already attached it reads through that one and
closes nothing the hub does not own. Streams the manager opened are closed by
the manager on `Close`.

### 3. What is peer-scoped and what is fleet-wide

| Surface | Scope | Source |
|---|---|---|
| home fleet grid | fleet | `PeerRows` (favourites, status words, stats, staleness) |
| navis table | fleet | `PeerRows` (all peers, via/through/scopes, favourite pin) |
| navi page (DAG, running, queue, config) | one peer | the peer's own stream (attached when the page opens) |
| chats table | fleet | foreground thoughts collected from every attached peer |
| queue table | fleet | every attached peer's thought page, with a `navi` column |
| settings | hub | `settings.yaml` via `SetHubSettings` |
| writes (enqueue, steer, respond, pause, …) | one peer | the **attached** peer's stream; the enqueue flow carries `enqNavi` |

Aggregation is a **client-side merge**: the hub never owns navi state and
there is no new server or wire protocol. The queue table's `navi` column and
the `navi:` filter axis already exist over the attached peer's rows and are
filled per row from the peer the row came from; global ordering is the existing
client-side key (ADR 0055's derived rank does not compare across navis).

### 4. The runtime: `opennavi portal tui` is the hub

`cmd/opennavi`'s `tui` portal runs the hub:

1. Resolve the peer list (`hub.PeersPath()`), settings (`hub.SettingsPath()`),
   state dir (`hub.StateDir()`), and optional trust store (`hub.TrustPath()`).
2. Build the `hub.PeerManager` over them and, when a trust store + a
   `default_credential` exist, a `hub.Discovery` for the declared relay peers
   (ADR 0042/0074/0075 — the manager already folds verified answers in).
3. `Refresh` once (non-blocking: each unreachable peer records its reason, it
   does not stop the UI), attach the reachable navi peers, and hand the model:
   `SetPeers(manager.PeerRows, manager.Refresh)`,
   `SetFavouriteToggle(manager.ToggleFavourite — settings save)`,
   `SetHubSettings(load, save, openEditor)`.
4. Pump every attached stream's feed into the one program, tagged with the peer
   name, and re-poll the fleet on the settings' `refresh` interval.

**Addressing:** `opennavi portal tui` takes the peer list only. `--peer <name>`
is still accepted as "start with this peer attached" (a convenience over the
degenerate fleet, not a second mode); `--url` is **removed** from the portal
command — that was the single-nav attach this ADR retires. `$NAVI_PORTAL` and
`$NAVI_HOST`/`$NAVI_PORT` stop addressing the TUI. The one-nav client roles
(`thought`, `health`, `enqueue`) keep their `--url`/`--peer`/`$NAVI_PORTAL`
addressing: they are admin verbs, not the TUI.

### 5. Removal is the point

`tui.RunAttached(ctx, endpoint, creds)` (single endpoint) and `tui.NewRemote`
as a *transport* are removed with the last caller; `NewModel(tr)` stays as the
model constructor over the fleet with one peer (the tests' and in-process
shape). The deprecation is recorded in the CHANGELOG and in the docs, and a
test guards that no single-nav attach path remains (`opennavi portal tui` does
not accept `--url`; `portal/tui` exports no `RunAttached`).

## Consequences

- The operator runs one command and sees the fleet; opening a navi is a push,
  not a second command. The two-nav fleet (bastilli, tutore) is the first
  thing the UX is validated on.
- `hub.PeerManager` becomes an **open-stream owner**, not only a poller: a
  peer's stream is one dial the model reads and writes through, and `Refresh`
  stops closing it. That is a small behavioural change in the hub and the
  place most of the risk in this milestone lives; it is covered by the
  multi-peer tests (NAVI-1046).
- The hub remains a pure client: no navi state, no server, no new frame type,
  no new stream version.
- `portal/tui` still does not import `hub` (the plain `PeerRow` struct is the
  seam), so the TUI package stays testable over fake streams and the hub
  package stays the owner of "what is a peer's status and stats".
- A navi that is down keeps its last-known stats (the hub's state-dir cache)
  and its rows are marked stale with an age, never dropped.

## Alternatives considered

- **Keep `--url` as a single-nav mode beside the hub.** Rejected: two
  operating models for the same screen, and the single-nav path is exactly
  what could not see the fleet. A one-entry `peers.yaml` (or `--peer`) is the
  same thing without a second code path.
- **Let the model dial its own peers.** Rejected: the credential references,
  the shape-derived binding choice (ADR 0074) and the p2p host all live in
  `hub`; a second dialer would duplicate them and present a second identity.
- **Have the hub re-read every peer's surface on a timer and push snapshots.**
  Rejected: the streams already push events; the model binds to the peer's
  stream (the same contract an in-process model binds to), so there is one
  event path, not a snapshot dialect.
- **A separate `opennavi-hub` binary.** Rejected in ADR 0058's alternatives;
  nothing here changes that.

## Open questions

None at acceptance. The UX shapes are the design note's; the transport is
ADR 0072/0074's; this ADR only binds the model to the fleet.

## Related

- [ADR 0058](./0058-portal-shipped-from-the-sdk.md) — one binary, peer list,
  portals as commands (decision 5 is the peer list this ADR dials)
- [ADR 0049](./0049-the-portal-tui-is-a-tabbed-client.md) — the tabbed client
  and the chain grid the navi page keeps
- [ADR 0050](./0050-foreground-thoughts.md) — conversations are foreground
  thoughts; the chats table is the cross-navi view of them
- [ADR 0072](./0072-the-p2p-portal-binding.md), [ADR 0074](./0074-the-hub-dials-a-peer-over-two-transports.md),
  [ADR 0075](./0075-multi-tier-relays.md) — the two dial paths and the relay
  tier behind the fleet's `via:`/`through:` provenance
- [`docs/design/navi-tui-ux.md`](../design/navi-tui-ux.md) — the screens
