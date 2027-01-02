---
status: accepted
created: '2026-12-23'
updated: '2027-01-01'
tags:
  - design
  - portal
  - tui
  - ux
---

# The `opennavi` hub — UX design

> Illustrative shapes for the portal hub decided in
> [ADR 0058](../adr/0058-portal-shipped-from-the-sdk.md) and
> [ADR 0077](../adr/0077-the-tui-is-the-hub.md). The ADRs hold the decisions
> (one binary, a command per portal, a peer list, one stream version; the hub
> is the only TUI — a fleet of peer streams with one attached peer); this note
> holds the screens: what the operator sees, how they move, and what each
> screen can do.

## The model in one paragraph

The operator runs one binary — `opennavi` — with a list of **peers** it dials: each
a name, an endpoint, and optionally a stored credential reference. A peer is
either a **navi** (its portal stream carries that navi's observation feed and
typed-object surface) or a **relay** (a p2p discovery source whose answer adds
the navis it lists). The hub dials all of them, renders what the streams say,
and never owns navi state. A screen that names one navi is a **navi page**
(pushed from the hub's lists); a screen that names many is a **hub screen** (a
tab).

## The five tabs

The tab bar is fixed and always visible, in this order, selected by `1`–`5`:

```
 1 home   2 navis   3 chats   4 queue   5 settings
```

Home is index 0, so the number keys are stable and `1` is always "home". A
pushed screen (a navi page, a thought's conversation, a detail) keeps the tab
bar and highlights the tab it was entered from, exactly as ADR 0049 decision 1
established. A digit key still yields to a focused text field (the same rule as
today: while a field has focus a printable rune is data).

The current TUI has `home · current · queue · settings`. `current` becomes
**chats**, and **navis** is new: the four-tab bar becomes five, and nothing else
about the chrome changes.

## 1 · Home — your favourite navis at a glance

**Purpose.** The first question on opening the hub: *what is my fleet doing?*
Answer it with one box per favourite navi, at a glance, without leaving home.

**Shape.** A grid of **navi boxes**, as many as fit the region; boxes flow at
their natural width, one row per urgency band (the same packing rule the chain
grid uses today, ADR 0049 decision 2, so a row never mixes a healthy navi with
a failing one). Each box carries a fixed skeleton:

```
┌────────────────────────────┐
│ bastilli            ● busy │   name + connection/health dot
│ 2 running · 3 pending      │   queue stats
│ mem 41% · 1.2k notes       │   memory stats
└────────────────────────────┘
```

- **name** — the name the peer entry declares, or the navi's own name from its
  surface when the entry is unnamed.
- **status** — one dot and one word: `busy` (stream open, work is running),
  `idle` (connected, nothing running), `degraded` (stream open, a door reported
  failed), `down` (stream refused or closed), `unreachable` (dial failed).
  The word is the honest one; the dot is colour, not the only signal.
- Home shows **status and stats only** — never queue items. The box is a glance
  at the fleet, not a second queue table; the queue tab and the navi page are
  where individual thoughts live.
- **queue stats** — running / pending / awaiting counts, the numbers the navi's
  own `thought` surface can answer. A navi whose stream is down shows its last
  known values greyed, with the age (`down · last seen 4m`), never a blank that
  looks like zero.
- **memory stats** — the short-term budget usage as a percentage and a count of
  long-term notes (or `—` when the surface exposes no memory type).

**Navigation.** Arrow keys (or `hjkl`) walk the boxes; `enter` opens that
**navi page**; `q` quits; `?` opens help. There is no typing on home, so the
digits are always tabs.

**Empty state.** No favourite navis: one line saying so and the hint to pick
some on the **navis** tab, not an empty grid.

## 2 · Navis — every navi you can reach

**Purpose.** The directory: every peer in the list, filterable, searchable,
sortable. Where a navi becomes a favourite, and where its page is opened from.

**Shape.** A **table** — the same grid the queue page uses (header, rule, rows,
a marker gutter, a flags gutter), so a reader who has learned one table has
learned them all. Columns:

```
  peer        kind   status  queue memory mem  via                       endpoint
▸ bastilli    navi   busy    2/3   41%    1.2k local                     10.0.0.51:8090
  tutore      navi   down    —     —      —    local                     10.0.0.52:8090
  keeper      navi   idle    0/0   12%    380  local                     keeper.tail:8090
  alpha       navi   unreach —     —      —    relay:home                alpha.tail:4001
  home-relay  relay  idle    —     —      —    local                     relay.flintwillow.software
  team-relay  relay  idle    —     —      —    local through home-relay  relay.team:7300
```

- **peer**, **status**, **queue**, **memory**, **mem**, **via**, **endpoint** —
  a `navi` row mirrors the home box's facts; a `relay` row has no queue or
  memory (`—`) and shows its scope instead (below).
- **kind** — `navi` or `relay`: every configured peer the hub dials, plus the
  navis a relay answered with. **via** — `local` for a configured peer,
  `relay:<name>` for a discovered navi (verified against the trust store).
  Both are on the `/` filter grammar: `kind: relay`, `via: relay:home`.
  A discovered navi (`via: relay:<name>`) is dialed over the p2p portal binding
  (ADR 0072); it is drawn **unreachable** only when a real dial fails. Being
  listed is still not reachability (ADR 0042 decision 5).
- **through** — the **tier boundary** a row crossed, drawn beside `via` (never
  in place of it, so which relay the hub actually asked stays legible): the
  declared upstream relay's name for a relay the operator reaches through
  another one, or the forwarding relay's PeerID for a navi whose assertion
  reached the answering relay by a forward (ADR 0075 decisions 3 and 4). It is
  empty for a row that crossed no tier, and it has its own `/` filter axis
  (`through: home-relay`), like `via:` a prefix match on a trailing `:`. The
  multi-tier path widens the querier's relay set by a **declaration**, never by
  an answer: the hub asks exactly the relays `peers.yaml` declares, and a relay
  can neither add a relay to that set nor hand the hub a pointer to follow
  (ADR 0075 decision 2). Scope composition across a tier is by **push-up** — the
  downstream relay forwards what it holds to the upstream, which answers for its
  own list plus what was pushed to it (ADR 0075 decision 7).
- **Favourite** is a local pin: a star in the flags gutter, toggled with `f`
  and stored in the hub's own settings (not on the peer entry), not a column of
  its own — home renders exactly the starred rows, in the same order. A pin
  survives a restart and a navi being offline; it is a favourite whether or not
  its peer is currently reachable.
- **Filter and search.** `/` starts a filter, the same component the queue table
  uses (`status: down`, `name: bast`, free text against name and endpoint).
  `enter` opens the selected navi's page; `esc` clears the filter.

**Actions.** `enter` open · `f` toggle favourite · `r` refresh/redial ·
`c` copy the connect command for this peer (the line that would attach another
hub to it) · `/` filter.

**Empty state.** No peers at all: the screen says the peer list is empty and
prints the path to the file it reads (the OS config dir's `peers.yaml`) — the
operator adds a navi or a relay there.

## 2a · Navi page — one navi, in full

**Purpose.** Everything about one navi, in one place, reached from a home box or
a navis row.

**Shape.** A pushed screen with four regions, one above the next, the same four
the navi itself would show if it could: the **queue DAG**, the **running
thought**, the **queue**, and the **config**.

```
  bastilli · busy                                  1/5 navi
  ────────────────────────────────────────────────────────────
  [dag]      the chain grid for this navi's queue            ← ADR 0049 decision 2
  [running]  the running thought's conversation, with the steer box
  [queue]    this navi's thought table, same grid as the queue tab
  [config]   this navi's navi_config (read-only)
```

- The **DAG** is the chain grid the home tab uses today, scoped to one navi —
  the tile tells "what is running and what follows" for this navi, and `enter`
  on a node opens that thought's conversation.
- The **running** region is `current` for this navi: the running thought's
  conversation through the shared chat component, with the steer box only when
  the thought is still active (pending, running, paused, awaiting) — the existing
  rule from ADR 0049 decision 3.
- The **queue** is the same table the queue tab shows, filtered to this navi.
- The **config** is the read-only `navi_config` singleton the settings tab
  renders today (NAVI-705). A down navi draws the region as a dashed box
  saying `not connected` rather than hiding it — the shape is the same whether
  the navi is up or not.

**Navigation.** Regions are focusable (tab/`h`/`l` between them, or the number
keys within the page); `esc` returns to the tab it came from. The page is the
place where "act on this navi" lives: `n` enqueues a thought on it, `a` opens
its action menu, `1`–`5` still switch tabs (and leave the page).

## 3 · Chats — conversations you have open with your navis

**Purpose.** The foreground conversations — the threads the operator is part of
— across all navis, in one table. A chat is a **foreground thought** (ADR 0050)
somewhere, so the table is a cross-navi view of the `thought` type filtered to
conversations.

**Shape.** A **table**, same grid again:

```
  navi       thought             status          last reply      
▸ bastilli   NAVI-741 review     awaiting_input  2m
  tutore     deploy check        running         12s
  keeper     triage batch        done            1h
```

- **navi** — which peer the chat is with (the same string the connector
  `thought` metadata carries).
- **thought** — the conversation's title or id.
- **status** — `awaiting_input` (your turn), `running`, `done`, `paused`.
  The one column that tells you where to look.
- **last reply** — the time since the last event on that thought, from the
  observation stream.

**Navigation.** `enter` opens the conversation (the shared chat component, the
same as the navi page's running region); `n` starts a new chat with the
selected navi (the staged enqueue flow: prompt → priority → defer). `f` pins a
chat; pinned chats sort first.

**While a navi is disconnected** the hub keeps the chat row from its last known
state, marked stale (`last seen 4m`), and updates it when the stream reopens.
A chat is never dropped because its peer went down — the row is the hub's local
record, refreshed by the stream.

**Empty state.** No chats: one line and the hint `n` to start one.

## 4 · Queue — every thought, every navi

**Purpose.** The working set: all thoughts across all connected navis in one
table, the tool for finding a specific piece of work.

**Shape.** A **table**, and here the first column is new — **navi**:

```
  navi       id         title                 status     prio  age
▸ bastilli   t-1042     NAVI-741 review       running    p1    4m
  tutore     t-0031     deploy check          pending    p3    1m
  keeper     t-0007     triage batch          done       p5    1h
```

- Columns beyond `navi` are the queue tab's existing columns (the same
  `thought` type fields, same order, same flags gutter) so the page reads the
  same as the per-navi queue, with the navi column prepended.
- **One global order** across all navis (not per-navi interleaving); filtering
  is how the reader narrows it. The order is a client-side sort key rather than
  the navi's own derived rank (ADR 0055), which does not compare across navis;
  the `navi` column keeps which navi a row came from visible.
- **Filter and search** are the existing ones, extended with `navi:`:
  `navi: bastilli`, `status: pending`, `prio:`, free text.
- `enter` opens the thought's conversation; `n` enqueues on the selected row's
  navi.

## 5 · Settings — the hub's own settings

**Purpose.** Configure the *hub*, not any navi. The navi's own config is on its
page; this screen is the binary's.

**Shape.** A labelled page of hub-owned settings, editable in place (arrow to
the row, `enter` to edit or toggle):

```
  peers         <config>/peers.yaml                  [edit]
  favourites    bastilli, tutore                     [edit]
  default peer  bastilli                             [change]
  theme         auto | dark | light                  [toggle]
  keymap        default | vim-like                   [change]
  refresh       2s                                   [edit]
  telemetry     off                                  [toggle]
```

- **peers** — the path to the peer list (`<config>/peers.yaml`) and an action
  that opens it in `$EDITOR` (the hub does not edit the file itself; the
  operator does).
- **favourites** — the local pin list home renders (the same pins the navis
  table toggles with `f`); stored with the hub's settings, editable here too.
- **default peer** — the peer an `opennavi portal <name>` command uses when no
  `--url` and no `--peer` is given.
- **theme / keymap / refresh / telemetry** — the hub's own, the ones that are
  about the screen rather than any navi. Each is a value on a row, changed in
  place, written back to the hub's settings file.
- What is deliberately NOT here: a navi's provider, model, queue concurrency,
  webhook path. Those are the navi's; its page's config region shows them
  read-only, and changing them is a navi-side action (a restart with a new
  config), not a hub setting.

**Actions.** `enter` edit/toggle · `e` open the peer list in `$EDITOR` ·
`esc` leave. Settings persist across restarts.

## Shared chrome

- **Tab bar**, **header** (screen title + the selected peer's name), **footer**
  (the selected peer's name, the transient status on the right) and the **help**
  overlay keep today's shape; the keymap stays generated from `keys.go`
  (ADR 0049 decision 6) rather than hand-kept.
- **Colour is never the only signal**: every state has a word (`busy`/
  `idle`/`degraded`/`down`), every marker has a glyph, every flag has text in
  the flags gutter. The existing theme's status style applies; the word carries
  meaning without it.
- **Narrow terminals** drop trailing tabs and say how many (today's rule), and
  the tables prune trailing columns in their declared order — the navi column
  is last to be pruned, never first.
- **Empty and error states say why**: an empty table names the filter that
  emptied it (today's rule), a down navi says where it is and when it was last
  seen, an unreachable one says the dial failed rather than rendering zeros.

## The hub's files and where they live

The hub owns two config documents and one optional trust document, all YAML
(the same `snake_case` document style the trust store already uses — ADR 0021
decision 6 — so an operator who has read one has read all of them). They live
in the **operator's config area**, resolved by OS convention rather than a
hard-coded path. The `hub/` package owns this config (dirs, `peers.yaml`,
`settings.yaml`, `trust.yaml`): loaders with validation, defaults, and a
round-trip write for settings.

| OS | config dir | state/cache dir |
|---|---|---|
| Linux/BSD | `$XDG_CONFIG_HOME/navi` else `~/.config/navi` | `$XDG_STATE_HOME/navi` else `~/.local/state/navi` |
| macOS | `~/Library/Application Support/navi` | `~/Library/Application Support/navi` |
| Windows | `%AppData%\navi` | `%LocalAppData%\navi` |

`$NAVI_CONFIG_DIR` overrides the config dir and `$NAVI_STATE_DIR` the state
dir (the same override idea as `$NAVI_PEERS` for the peer list alone). The
config dir holds `peers.yaml`, `settings.yaml`, and (optional) `trust.yaml`; the
state dir holds only non-secret local state — the last-known navi stats and
chat rows the hub keeps while a navi is unreachable. Nothing secret is stored
in either: credentials are REFERENCES, never keys or tokens (ADR 0008).

### Peers — navis and relays, all dialed

`$NAVI_PEERS`, else `$CONFIG_DIR/peers.yaml`:

```yaml
peers:
  - name: bastilli
    url: http://10.0.0.51:8090
    credential:            # optional; a REFERENCE, never a key (ADR 0008)
      principal: service:cli
      key: ~/.config/navi/keys/cli.pem
      key_id: tui-1
  - name: tutore
    url: http://10.0.0.52:8090
    credential:
      token_env: NAVI_TUTORE_TOKEN   # an OIDC bearer, read from the environment
  - name: home-relay
    kind: relay                      # a p2p relay (default kind: navi)
    url: https://relay.flintwillow.software
    scopes: [team/alpha]             # the namespaces to ask about (ADR 0042 decision 6)
    credential:
      principal: user:operator
      key: ~/.config/navi/keys/operator.pem
      key_id: laptop-1
  - name: team-relay
    kind: relay                      # a relay the hub reaches THROUGH home-relay (ADR 0075)
    url: /ip4/203.0.113.9/udp/7300/quic-v1/p2p/<team-relay-id>
    via: home-relay                  # a DECLARED upstream relay entry, by NAME
    scopes: [team/alpha]
```

**Every entry is a configured peer, and the hub dials all of them** — a direct
navi or a relay, the same list. `kind` defaults to `navi`; `relay` is the p2p
relay kind.

**A navi peer** is a navi the operator names directly:

- **name** (required, unique) — what every screen prints; the key `--peer` and
  `favourites` refer to.
- **url** (required) — the navi's gateway endpoint; a bare `host:port` is
  normalised to `http://`, the same rule the CLI applies to `--url` today.
- **credential** (optional) — one of three shapes, mirroring the credential
  flags the client already takes: `principal` + `key` + `key_id` (a signed
  request), or `token_env` (a bearer token read from the environment at attach
  time, never stored in the file). Absent means the client presents nothing —
  a development gateway accepts it, a fail-closed gateway refuses it, as today.

**A relay peer** is the discovery source (ADR 0042): the hub connects, and the
relay answers a query for the `scopes` it declares with the **signed presence
assertions** the navis themselves broadcast to it (ADR 0042 decisions 1-2). The
relay validates access — who may query, and which scopes it lists — and the
hub takes its answer as a **hint**, never as permission (ADR 0042 decisions 5,
6 and 9): the navi's gateway still authorizes the attach.
relay validates access — who may query, and which scopes it lists — and the
hub takes its answer as a **hint**, never as permission (ADR 0042 decisions 5,
6 and 9): the navi's gateway still authorizes the attach.

A relay entry may name `*` (or omit `scopes`) to ask for **everything the
calling principal may see**; the relay decides that listing by validating the
principal's access. (The navi-side `scopes` on a *peer declaration* stay
declared namespaces — `ValidateScope` refuses wildcards there — the wildcard is
a query, not a declaration.)

**The relay's own table decides who may query, and what it withholds.** A
deployed relay may be given a declared table (`navi-relay -presence-table`,
the same YAML file as its `webhooks:` routing table, under a top-level
`presence:` key) naming the callers that may query presence — each by its
libp2p **PeerID**, with the scopes it may be listed — and the publishers whose
assertions are **withheld** from every answer. The relay holds a *label*, not a
rule (ADR 0042 decision 6): it never resolves a principal and never verifies an
assertion, so the table is matched against the transport identity a connection
arrived under and the scope labels the relay already holds. An **undeclared**
table filters nothing (the pre-NAVI-752 behaviour, `*` means everything); a
**declared** one is fail-closed — a caller it does not name is listed to
nobody, and only the scopes it names are answerable to that caller. Withholding
is deliberately not an authorization statement (ADR 0042 decision 9): a
withheld navi is filtered out of every answer, but it is not thereby
unauthorized — a peer that knows its address from its own configuration can
still reach it directly.

**The relay forwards; the navi authenticates.** The relay is a message
forwarder between principals, never a trust authority: the navi validates the
requester's identity on the p2p portal binding exactly as it does on the HTTP
gateway — the same `portal.Authenticator` and the same compiled policy, with
the same credential the hub presents everywhere. On a **direct** dial the navi
additionally requires the credential's principal's PeerID to equal the peer it
is talking to (a check HTTP cannot make); on a **relayed** dial the transport
identity is the relay, so the credential alone names the client. A **navi must
allow the relay as a peer** (declare it with `WithPeerRelays`) before the relay
may forward streams for p2p clients — a relay it has not allowed cannot become
one on its own, and the refusal happens before the navi reads any credential. A
navi that declares no relay runs its peer host with circuit relay disabled, so
no relayed hop can even be attempted (ADR 0073).

- **Navis broadcast, they do not write the hub's file.** A navi publishes its
  presence to the relay (on connect and when its policy changes, ADR 0042
  decision 1); nothing on the navi side ever writes into the operator's
  `peers.yaml`. The hub's file lists *who to dial* (navis and relays); the
  relay holds *who is present*.
- **The hub verifies each assertion** against its own pinned trust store
  (`$CONFIG_DIR/trust.yaml`, the same document format a navi's
  `NewFileTrustStore` reads — public keys only, never a key the relay supplied).
  An assertion that does not verify is not listed, so a hostile relay cannot
  inject a navi; an absent trust store means no discovery results, while a
  hand-listed navi peer still works.
- **Verified navis join the peers table** marked `via: relay:<name>` and can be
  pinned like a hand-listed peer. A discovered navi's assertion carries
  multiaddresses, and the navi's **p2p portal binding** (ADR 0072, ADR 0042
  decision 10) is what the hub dials them with: the hub opens the unified portal
  stream on `/navi/portal/1` over libp2p rather than needing a gateway URL. A
  discovered row is drawn **unreachable** only when a real dial fails — a
  failure names its reason rather than pretending the navi can be opened. Being
  listed is still not reachability (ADR 0042 decision 5): a discovery answer is
  a hint, and the hub dials it as a peer. A discovered navi never overwrites a
  hand-listed peer of the same name: the operator's declaration wins. A relay
  entry's `url` is a libp2p multiaddress (the hub dials it as a peer, not over
  HTTP), so it is not normalised to `http://` the way a navi entry is.
- **A discovered navi's credential** is the `peers:` entry's if one exists for
  that name, else the hub's `default_credential` (below) — the hub's own
  principal, which the fleet's navis trust (ADR 0021 decision 10). The navi
  verifies that credential itself; the relay only forwards the connection.
- **Two dialling paths behind one peer** (ADR 0072). The hub picks the binding
  from the peer's SHAPE: an `http(s)` endpoint is the gateway binding, a libp2p
  multiaddress is the p2p portal binding. A discovered navi is the second case
  by construction (its assertion carries multiaddresses, not a url), and a relay
  entry is never portal-dialed at all — its row's state is whether it answered
  the presence query. The hub dials a p2p peer on the SAME host its discovery
  queries speak on, so it presents ONE PeerID on every transport, and it
  enables the circuit-relay client so a navi that advertises a `/p2p-circuit`
  address is reachable through the relay it named.
- **The peer list is read, not written by the hub.** Adding or editing a peer or
  a relay is an `$EDITOR` job (settings' `peers` row opens the file), so a
  hand-curated list never churns with theme or pin changes.

### Settings — the hub's own

`$CONFIG_DIR/settings.yaml`:

```yaml
favourites: [bastilli, tutore]   # the local pins home renders
default_peer: bastilli           # used when no --url / --peer is given
default_credential:              # used for a navi with no per-peer credential
  principal: user:operator
  key: ~/.config/navi/keys/operator.pem
  key_id: laptop-1
theme: auto                      # auto | dark | light
keymap: default                  # default | vim-like
refresh: 2s
telemetry: off
```

The settings tab shows these rows and edits them in place; the file is the
hub's, not any navi's. `favourites` is the same pin list the navis table
toggles with `f`. The hub **does** write this file (it is its own state).

### Trust — verifying a relay's answers

`$CONFIG_DIR/trust.yaml`, optional: the same principals-and-keys document the
navi's `navi.NewFileTrustStore` reads (ADR 0021 decision 6), holding the public
keys the hub will accept a relay assertion's signature against. Absent, the hub
trusts no discovery assertion and lists no relay navis — a hand-listed peer
still works, because a direct `peers:` entry does not need an assertion.

## Deferred

1. **A chained transport hop** — a relay reached *through* another relay at the
   TRANSPORT layer, rather than the discovery layer. Discovery chaining landed
   (NAVI-754, ADR 0075): a declared chained relay entry, an upstream push, and
   the `through:` provenance. What is still open is the circuit-v2 half a hop
   needs — the upstream relay offering the service, and the downstream relay
   holding a **reservation** at it. Nothing reserves today, so a chained entry
   resolves and is asked, but the hop itself is the separate decision ADR 0075's
   open questions name.
2. **The upstream relay's own presence policy for a forwarded feed** — whether a
   forwarded record should carry the forwarder's expiry policy rather than the
   publisher's TTL. Today the TTL a forward declares is clamped to the relay's
   own bounds, which is enough while the only forwarders are relays the operator
   declared (ADR 0075 open questions).

## Related

- [ADR 0075](../adr/0075-multi-tier-relays.md) — the multi-tier relay path this
  design's navis tab and peers file now describe
- [ADR 0058](../adr/0058-portal-shipped-from-the-sdk.md) — the hub and the
  portal commands this UX is for
- [ADR 0049](../adr/0049-the-portal-tui-is-a-tabbed-client.md) — the tabbed
  client and the chain-grid home this design extends
- [ADR 0050](../adr/0050-foreground-thoughts.md) — conversations are foreground
  thoughts; the chats tab is a view of them
- [ADR 0055](../adr/0055-derived-scheduling-rank.md) — the per-navi queue order
  the queue tab shows
