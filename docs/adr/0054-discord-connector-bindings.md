---
status: accepted
date: '2026-12-21'
supersedes: []
amends:
  - ./0029-webhook-inbound-binding.md
  - ./0030-navi-ingress-two-listeners.md
tags:
  - adr
  - connector
  - discord
  - inbound
  - webhook
  - conversation
---

# 0054 — Discord: an ordinary connector, not a new binding

## Implementation status

Decisions 1, 2, 3 and 5 ship in NAVI-560 (the transport half): the `discord_*`
egress tools over `connector.SendTool`, the Ed25519 interactions webhook with its
five-minute replay window, and the connector-owned gateway loop with
subscriptions, the seen-set and the `MESSAGE_CREATE` enqueue path. Decisions 4
and 6 (the conversation wiring — the thread-to-thought mapping, `Queue.Respond`
and `/end`) ship in NAVI-726, which also lands decision 4's mapping row keyed on
`(subscription, guild, channel, thread)`. Only decision 7's `ConnectorHealth`
clause is still open, and that clause alone keeps NAVI-560 open. The resume half
of decision 7 is open question 1 and is not implemented; the interaction-kind
mapping of a webhook delivery stays deferred.

The status stays `accepted`: the decision (Discord is an ordinary connector, no
new seam, ADR 0030 decision 3 withdrawn, the replay window settling ADR 0029 open
question 1) is settled and is what the shipping code obeys. This note records the
implementation schedule only — decisions 1 to 6 have shipped, decision 7's health
clause has not, and the open questions stand — and does not reopen the decision.

## Context

NAVI-560 was written against [ADR 0029](./0029-webhook-inbound-binding.md) and
[ADR 0030](./0030-navi-ingress-two-listeners.md) before the seams it was meant
to exercise existed, and its framing has aged. It calls Discord "the first
provider that exercises **both** new seams — Ed25519 verification and the
**outbound** websocket binding — so it validates them against a real service."
Two things have changed since:

1. **The whole of the webhook seam landed.** `connector.WebhookRouter`, the
   navi's one webhook listener (`navi.WithWebhooks`, `navi/webhook.go`), the
   typed credential binding, raw-body-first verification, the persisted seen-set
   and the provider-correct ack table are implemented in
   `connector/github/webhook.go`. The first real provider was **HMAC-SHA256**
   (GitHub), not Ed25519; Ed25519 is a one-function swap in the same skeleton,
   not a new seam.
2. **The "outbound websocket binding" is the wrong abstraction.** ADR 0030
   decision 3 added a websocket binding to ADR 0023's transport set and split it
   into an *inbound* shape (the websockets listener) and an *outbound* shape
   (the connector dials a service's gateway). The inbound shape was never built:
   the real-time ingress is the peer network (ADR 0031/0041), not a websockets
   listener. The outbound shape named exactly one consumer — Discord's gateway —
   and it is not a *binding* at all: speaking the gateway (identify, heartbeat,
   resume, intents, shards) is Discord-specific protocol work that lives inside
   the connector's `Start` loop, beside the connector's own HTTP client, exactly
   as `connector/github/inbound.go`'s poll loop does. A transport in
   `connector/` for which no second provider is queued is a seam invented from
   one sample.
3. **The conversation primitive now exists.** ADR 0050 added `awaiting_input`,
   `Queue.Respond`, and `CloseAwaiting` — the shape a Discord thread needs
   (message → answer → wait → message) is now the schedule's own concept, and
   the connector does not need a per-provider "session" of its own.

So the record this amends — 0029's credential typing and 0030's transport
split — mostly already says the right thing. What it does **not** say is what a
connector with a long-lived outbound socket declares, how its provider identity
maps to a conversation, and who closes a conversation from Discord. That is
this record's job, and it is deliberately narrow: no new seam in `connector/`
or `navi/`.

## Decision

1. **Discord is an ordinary connector, `connector/discord`, with two inbound
   bindings and one egress half, and nothing new in `connector/` or `navi/`.**
   - **Egress** — ADR 0014/0020 unchanged: a bot token as an ADR 0008 reference
     and `connector.SendTool` over `Live[C]`, exactly the GitHub/Huly shape.
     Tools: `discord_send`, `discord_reply`, `discord_react`.
   - **Interactions webhook** — registered on the shared router at `Start` via
     `Deps.Webhooks`, Ed25519 over `X-Signature-Ed25519` + `X-Signature-Timestamp`
     (`timestamp + body`), PING/PONG verification, ack table per ADR 0029
     decision 9. It is `connector/github/webhook.go`'s skeleton with a different
     verifier.
   - **Gateway events** — a connector-owned loop through the same
     `Subscription`/seen-set/`Intent` enqueue path as `github/inbound.go` and
     `huly/inbound.go`. The connector dials out, identifies, heartbeats,
     does not resume across a reconnect (see open question 1); the navi hosts nothing.

   There is **no `connector`-level websocket transport** and **no new navi
   listener**. ADR 0030 decision 3's "outbound websocket binding" is withdrawn:
   it was a transport classification for one provider, and the classification is
   not needed to describe what is implemented. The **inbound** websockets
   listener is untouched — ADR 0031 replaced its consumer, not its story.

2. **The Ed25519 material is a public key, not a secret — and the credential
   typing ADR 0029 decision 5 already allows is now exercised.** A public key is
   not secret (ADR 0029 decision 5), so the binding may pin it **inline** in the
   declaration or resolve it as an ADR 0008 reference; either way it is *not*
   the redacted shape a shared secret takes, and the binding must not treat it
   as one. The verifier is a pure function of `(public key, timestamp, body)`
   with constant-time comparison; a missing key refuses every request (fail
   closed, ADR 0020 decision 7) and the navi still runs.

3. **The replay window for a timestamped scheme is a settlement of ADR 0029
   open question 1 — as a stated default with a clock-scope note, not a new
   mechanism.** The window is **five minutes**, applied to
   `X-Signature-Timestamp` relative to the navi's clock, and it is runtime
   configuration with a named default; the window is the *replay* bound in
   addition to the dedupe (ADR 0029 decision 6). A tighter default refuses
   valid deliveries under clock skew and is operationally painful; a looser one
   widens what the dedupe must cover. Five minutes is the middle the two
   constraints meet.

4. **A Discord thread is a conversation: one durable mapping, one thought.**
   The first event that starts a conversation (a mention, or a thread the
   connector opens) **enqueues one thought** with `Foreground: true` and
   `Metadata[MetadataRole] = RoleConversation` (ADR 0050 decision 9). The
   connector keeps **one row** in the datastore mapping
   `(subscription, guild, channel, thread) → thought id`; the subscription is
   part of the key because the reach that makes a thread a conversation is
   declared per subscription (decision 5), so the same guild, channel and thread
   reached under a different declaration is a different conversation.
   Subsequent messages in that thread route through `Queue.Respond(id, msg)`
   (ADR 0050 decision 6) — the `awaiting_input → pending` wake at the thought's
   own priority, ordered by the existing `(priority, created_at)` comparator,
   with `EventMessageRouted` claimed for observers. The connector does **not**
   hold the conversation state itself; the thought is the state, and the
   datastore row is the lookup. `RouteMessage`'s existing paths cover the states
   `Respond` rejects (a message that arrives while the conversation is still
   `running` is the `context-append` / steering path, ADR 0050 decision 5).

5. **The provider identity mapping is a subscription-level property, not a
   prompt instruction.** Which guilds, channels, and mention rules the bot
   listens to is a **build-time declaration** in the connector's config
   (ADR 0023 decision 1), the same shape as GitHub's `Subscription`: declared at
   composition, runtime may narrow, never add. A thread that the bot did not
   start and that does not mention it is **not** a conversation; a mention
   creates one. The navi can be a user in every service (ADR 0031) — its
   Discord bot is one more such identity — but *who may address it* is the
   declaration, not something the model decides.

6. **A Discord thread is a third conversation closer, and it is a portal-
   equivalent gesture, not a timeout.** ADR 0050 decision 10 says only a
   human-facing portal ends a conversation and there is deliberately no
   agent-callable end tool. A Discord thread that is **explicitly** ended
   invokes `Queue.CloseAwaiting(id, "discord")` — the same `complete`
   transition, the same `closed_by` record, the same pipeline — **not**
   `Cancel`. `/end` is recognised as **message content**, not as an application
   command: it is honoured only from a message the subscription's declaration
   already covers, so a channel the connector does not listen to cannot end
   anything, and where `MentionOnly` is set the ending message must mention the
   bot like any other. There is deliberately **no per-conversation owner
   allowlist** — the declared reach *is* the authorisation, and a second gate
   would be a mechanism ADR 0023 decision 1 does not have. The thread being
   archived is the other ending. Silence is not a close: a conversation sits in
   `awaiting_input` indefinitely, as ADR 0050 decided; there is **no idle
   sweep** and **no timeout**. The Discord connector is the *binding* of that
   gesture, so the portal-equivalent clause holds without a new mechanism.

7. **The gateway loop is a connector internal and changes no contract.**
   `Start` dials, identifies, heartbeats, and feeds the existing
   enqueue path; `Stop` closes the socket. The loop's health surfaces through
   the existing connector health path (NAVI-329 / `ConnectorHealth`), not
   through a new listener or port. A refused credential is the existing
   "capability inert, not fatal" outcome (ADR 0020 decision 7): the connector
   starts, reports degraded, and the navi runs.

## Consequences

- **NAVI-560 shrinks to Discord-specific protocol work.** The framework work it
  was scoped around — a new binding, a new listener, a new verification
  mechanism — is already built; what remains is the gateway protocol, the
  interaction ack table, the thread mapping, and a few tools.
- **The navi's ingress story stays two listeners plus the peer host.** No third
  listener, no `connector`-level websocket type, no new `navi/` option. The
  webhook listener's one route for Discord is a Discord concern, not the navi's.
- **`awaiting_input` gets its first real producer outside the TUI.** A connector
  that creates conversations exercises ADR 0050's lifecycle from a second door,
  which is the test the design wanted — and it surfaces the `CloseAwaiting`
  source string (`"discord"`, `"portal"`) as a value with meaning rather than a
  placeholder.
- **A conversation can outlive the Discord thread.** The mapping row is a
  lookup, not ownership: a conversation whose thread is deleted is still an
  `awaiting_input` thought, still visible to a portal, and still closable there.
  Whether the delete event closes it is an open question, not a timeout.
- **The five-minute window is a guess with consequences.** A navi with a badly
  skewed clock fails closed on every interaction, and the failure is silent
  except in the events log. It is configuration for that reason.

## Alternatives considered

- **Keep ADR 0030's outbound websocket binding as a seam and put Discord behind
  it.** Rejected: one consumer, provider-specific protocol, and lifting it into
  `connector/` would ship a contract whose only implementation is Discord's
  framing — the same "invented from one sample" problem ADR 0004's contract
  package exists to avoid.
- **Make Discord a portal rather than a connector.** Rejected: a portal is the
  attached stream surface (ADR 0012/0019), not an external service integration;
  Discord is inbound service traffic and outbound REST — the connector's
  definition.
- **Let the navi decide who may address it from the prompt.** Rejected: the
  subscription is a build-time declaration (ADR 0023 decision 1); a model-chosen
  audience is an injection surface, and the same rule already governs GitHub and
  Huly.
- **Close a conversation on Discord thread archive only.** Rejected: archive is
  a provider action a user can perform for their own reasons. An explicit
  `/end` is the portal-equivalent gesture; archive is a separate question
  (open question 2).
- **Add an idle timeout so `awaiting_input` cannot accumulate.** Rejected: ADR
  0050 decision 10 settled that there is no idle sweep and no auto-close;
  unbounded waiting conversations cost a durable record each, not a slot, and
  that is the intended trade.

## Open questions

1. **The gateway's reconnect and resume shape.** How much of Discord's
   session/resume protocol is binding versus optional (resume across a reconnect
   is the part that matters); whether the first implementation may identify
   fresh after a drop and accept the event gap the seen-set cannot cover.
2. **Thread archive as a close.** Whether an archived thread is an explicit
   close (a `CloseAwaiting` with source `"discord"`) or merely a thread that
   stops receiving messages — the conversation still awaiting, still closeable
   by a portal. The archive event is available; the decision is whether it is a
   gesture.
3. **The thread-to-thought mapping's lifetime.** Whether the datastore row is
   pruned when the conversation completes or kept as a record; whether a
   re-started conversation on the same thread reuses the row or opens a new
   thought.
4. **One bot, many guilds.** Whether one connector instance declares many
   guild/channel audiences (the subscription array shape) or one instance per
   audience; the latter is simpler to reason about and heavier to compose.

## Related

- [ADR 0014](./0014-connectors-are-bidirectional-service-integrations.md) — connectors are bidirectional; the Discord connector's shape
- [ADR 0020](./0020-egress-tools-lifecycle-gated-connector-seam.md) — egress tools, `Live[C]`, and the "missing credential disables the capability, not the navi" rule
- [ADR 0023](./0023-connector-inbound-subscriptions-and-transport.md) — build-time subscriptions and the persisted seen-set the gateway loop reuses
- [ADR 0029](./0029-webhook-inbound-binding.md) — the webhook seam this amends (resolves its open question 1: the replay window; its decision 5 already allows a public key)
- [ADR 0030](./0030-navi-ingress-two-listeners.md) — the transport split this amends (withdraws its decision 3 "outbound websocket binding")
- [ADR 0050](./0050-foreground-thoughts.md) — `awaiting_input`, `Respond`, `CloseAwaiting`; the conversation this connector binds
- [ADR 0031](./0031-navi-peer-network.md) — a navi is a user in every service; the peer network is the real-time ingress, not a websockets listener
