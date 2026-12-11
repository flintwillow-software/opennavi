---
status: proposed
date: '2026-11-19'
supersedes: []
tags:
  - adr
  - computer-use
  - niri
  - portal
  - tool
  - security
  - packaging
---

# 0048 — Computer control runs against a niri session, and the session owner is a peer

## Context

We want a navi to be able to **drive a computer**: open and arrange windows,
type and click, and see the screen. The motivating shape is not "an agent that
uses a computer" in the abstract — it is a navi whose **output surface is a
display** (talk to the navi on one connector, watch it render on another), and,
separately, a navi that can operate a machine end to end.

Three deployment paths were considered and all three are in scope, because they
share a substrate and differ only in where the session lives:

1. **Device path** — the navi (or a peered navi) drives a real niri session on
   a real machine.
2. **Container path** — for cloud deployments: a container ships a headless
   niri with a virtual output, and the display is streamed out to a viewer.
3. **Output surface** — the navi's rendered output is a display on some other
   machine, reached over the existing peer fabric.

**Why niri.** It is a scrollable-tiling Wayland compositor whose model makes a
window cheap and disposable: spawn, place, focus, resize, close are ordinary
compositor operations, so "what should be on screen right now" is expressible
as a small set of commands rather than a graphics problem. It also exposes a
complete control API over a Unix socket (see below), which is what makes it
programmable at all.

**What the substrate actually offers.** Verified on niri 26.04:

- **IPC** — `$NIRI_SOCKET`, one JSON request per line, one JSON reply. An
  `Action` enum with ~149 variants (`Spawn`, `FocusWindow`, `MoveWindowToWorkspace`,
  `CloseWindow`, `SetWindowWidth`, `ToggleOverview`, `Screenshot*`, …), and
  read requests (`Windows`, `Workspaces`, `Outputs`, `FocusedWindow`). Window
  records carry a stable numeric `id`, `app_id`, `title`, `workspace_id`.
  `niri msg --print-request` emits the exact JSON, and `raw-request` sends it —
  so the protocol is implementable without a Rust binding.
- **Event stream** — one subscription yields full state, then deltas. No
  polling, no desync.
- **Synthetic input** — `zwlr_virtual_pointer_v1` + `zwp_virtual_keyboard_v1`.
  **This is not part of the IPC socket**; it is the Wayland client-facing
  protocol surface, and it was genuinely broken until upstream PR #4548
  (merged 2026-10-13, in 26.04), which reimplemented both as proper input
  devices and fixed keymaps, keybinds, and stuck modifiers. Any advice
  recommending the `wl-uinput-proxy` bridge predates that fix.
- **Capture** — `grim` (wlr-screencopy / ext-image-copy-capture) writes to
  stdout, giving bytes with no file race. niri's own IPC screenshot actions
  return *before* the file is written (upstream issue #2664, non-blocking by
  design) and cannot stream to stdout, so they are unsuitable as a perception
  primitive.
- **Headless** — `NIRI_BACKEND=headless` runs with no physical display and no
  GPU (pixman), auto-creating a virtual output. **Stock niri cannot create a
  virtual output at runtime**; that is upstream PR #3800 (open since
  2026-04, unreviewed). We carry it as a fork (see decision 5).

**What this record must decide.** Where computer control lives in the three-layer
taxonomy (ADR [0010](./0010-three-capability-layers.md)); how the dangerous
capability is bounded (ADR [0006](./0006-compile-time-omission-plus-runtime-ceiling.md));
whether the model layer must learn about images (it currently cannot — see
below); and how the container path's compositor dependency is carried.

**Two facts about the existing architecture decide most of the answer.**

1. **`internal/llm` declares `ImageRef` and drops it.** `types.go` has
   `Message.Images []ImageRef` with a `Ref`/`Data` pair, but **nothing
   constructs it and `buildOpenAIRequest` never reads it** — `openaiMessage` is
   `{Role, Content string, ToolCalls, ToolCallID}`. A tool `Handler` returns
   `(string, error)`, so no tool can hand back bytes either. "The navi can see"
   is therefore a three-layer change (tool result → agent observation → provider
   encoding), not a plumbing detail, and it is out of scope here (Open
   Questions).
2. **A display is a human observation and control surface.** That is ADR 0010's
   definition of a **portal**, and ADR 0019 decided the stream a portal carries
   (one bidirectional stream: a `Surface` call or result, or an observation
   event/delta, never a new dialect). A remote desktop the navi controls is
   structurally a portal, not a new component type.

## Decision

1. **Computer control is split across all three layers, by direction.** niri
   window manipulation is a **tool** (the navi invokes it inside a thought);
   niri's event stream is a **connector** (it creates thoughts — a window
   appeared, a workspace changed); viewing the controlled desktop is a
   **portal** (a human observes and steers). This is not three features — it is
   one capability expressed at the three layers ADR 0010 already defines, and
   each layer is independently omittable.

2. **Two tool namespaces, split by mechanism, not by target.** A `tool/niri`
   package speaks the **IPC socket** (stdlib-only: `net.Dial("unix", …)` +
   `encoding/json`). A separate `tool/desktop` package owns **synthetic input
   and capture** (`wtype`/`dotool`/`grim` as subprocesses, or native protocol
   bindings). They are split because they are different mechanisms with
   different stability stories — IPC is a stable documented JSON protocol;
   virtual input is a Wayland protocol that was broken until 2026-10 and whose
   tooling is in flux. An author must be able to take window control without
   taking input injection.

3. **Tool granularity is curated, not a passthrough.** The 149-variant `Action`
   enum is not exposed as one `niri_action(action, args)` tool. The shipped set
   is the small vocabulary the use case needs — spawn, place, focus, close,
   list — with each tool carrying its own JSON Schema, `Access` level, and
   `PromptGuidelines`. A 149-variant enum handed to a model is a reliability
   problem, and `Def` already carries the fields to make a curated set
   self-describing (ADR [0004](./0004-component-packages-public-implementations-private.md)).

4. **Access levels follow the capability, not the package.** Reads
   (`niri_windows`, `niri_workspaces`) are `AccessReadOnly`. Window mutation
   (`niri_place`, `niri_close`) is `AccessWrite`. `niri_spawn` and every input
   or capture tool is `AccessExecute`. Input tools are `AccessExecute` rather
   than `AccessWrite` deliberately: injecting keystrokes into an arbitrary
   focused surface is a strictly larger capability than moving a window, and the
   access level is the mechanism that makes the distinction enforceable rather
   than merely documented.

5. **The container path carries a niri fork; the device path does not.** The
   device path needs only stock niri ≥ the #4548 release. The container path
   needs runtime virtual outputs, which exist only as upstream PR #3800. We
   carry that rebased as `flintwillow-software/niri`, branch `virtual-outputs`,
   consumed as a submodule — and we **rebase onto upstream frequently** rather
   than diverging, keeping the patch thin (verified: 163 commits of upstream
   drift produced exactly one conflict). The fork is LLM-tolerant; upstream is
   not (niri's CONTRIBUTING forbids LLM-authored PRs), so anything intended to
   land upstream needs a human-written artifact. This is ADR 0041's
   confinement pattern applied to a *repository* rather than a package: the
   dependency is carried in one place, with one sync procedure.

6. **The session owner is a peer, not a module of the caller.** A navi does not
   embed a compositor. The machine with the session runs a navi (or a service
   presenting a principal) that owns `$NIRI_SOCKET`, and the controlling navi
   reaches it over the peer fabric (ADR [0031](./0031-navi-peer-network.md) /
   [0042](./0042-peer-discovery-relay-trust-and-ingress.md)), or over a direct
   binding on the same host. The navi side is a connector with egress tools —
   `connector.Live[C]` + `connector.SendTool` — which already exists and already
   encodes the lifecycle gate ("tools must tolerate an unstarted connector",
   ADR [0014](./0014-connectors-are-bidirectional-service-integrations.md)).
   This is what makes "talk on one connector, render on another machine's
   display" the *same* design as the device and container paths.

7. **The remote desktop is a portal, and it reuses the existing stream.** A
   navi-controlled desktop is a portal whose content is compositor frames, with
   control verbs and input events flowing the other way. It carries ADR 0019's
   one stream — it does not invent a second dialect, and it does not require a
   second protocol (VNC/RDP) to be the navi-facing contract. A VNC/RDP/portal
   streamer is a *viewer binding* under that contract, exactly as SSE and
   WebSocket are both bindings under ADR 0019's stream.

8. **The dangerous capability is bounded by compile-time omission first.** A
   navi that does not import `tool/desktop` cannot inject input, whatever its
   policy says (ADR 0006). The computer-use surface is therefore a **build-time
   property**, and the container's "computer use toggle" is a build flag, not a
   runtime setting: a navi-standard image without the toggle has no compositor,
   no input tooling, and no capture in its module graph at all.

9. **A navi with these tools has root-equivalent desktop capability, and this is
   stated, not hidden.** niri's own security model is explicit that anything
   with Wayland socket access can record the screen, emulate input, read the
   clipboard, and spoof a fullscreen password prompt; anything with IPC socket
   access can spawn a client that does all of it. The tools' `PromptGuidelines`
   and the security documentation must say this plainly. Input tools are
   consequential actions and belong behind the confirmation vocabulary the
   security model already provides (`navi.OnChannel`, per ADR
   [0026](./0026-mode-session-policy.md)).

10. **Input injection is never used to work around the lock screen.** niri
    disables most actions while the session is locked. A tool that tries to
    synthesize input during a lock, or that treats a locked session as an error
    to retry, is wrong; the tools report the locked state and stop.

## Consequences

- **The device path is unblocked today** on stock niri (26.04 carries #4548).
  No fork, no virtual outputs, no container needed — `tool/niri` plus
  `tool/desktop` against a real session.
- **The container path is unblocked and verified**, on the fork. A headless
  niri in a container with no GPU renders real window content into a virtual
  output and serves a correct frame to `grim` with nothing attached — the
  synthetic-refresh fix in #3800 closes the "outputs only update while a
  screencopy client is active" gap (upstream discussion #3101).
- **We own a fork, and the sync cost is real but small.** The patch is additive
  and thin; the rebase procedure is documented in the fork's `FORK.md`, and
  automation is planned (a navi that watches upstream, rebases, and runs
  `cargo check` plus a container smoke test). The cost is unbounded in *time*
  though: we rebase for as long as upstream does not take #3800.
- **"Seeing" remains unbuilt, and is now a named prerequisite.** `ImageRef` is
  a dead field and `buildOpenAIRequest` drops images. Until that changes, the
  navi can manipulate a desktop but cannot perceive one. This is the single
  largest piece of work the feature implies.
- **The output-surface use case is a portal, so it inherits the portal
  transport.** It composes with the peer fabric and the existing stream rather
  than adding a mechanism — but it also inherits the portal transport's open
  questions (frame transport, bandwidth, latency) which this record does not
  resolve.
- **A spawn-then-place race exists.** niri cannot apply a window rule at spawn
  (upstream issue #915 is open), so placement is a second action after the
  window appears. Tools must either poll the event stream for the new window or
  accept eventual placement.
- **`Spawn` and `CloseWindow` are destructive-ish.** They are `AccessExecute` /
  `AccessWrite` and greppable in `main.go`, which is the property ADR 0010
  wants: every way a navi can affect a machine is an explicit line in its
  source.

## Alternatives considered

- **One `computer` tool with a generic action passthrough.** Least code, but
  hands the model a 149-variant enum and collapses four access levels into one.
  Rejected.
- **The navi embeds the compositor / runs niri in-process.** Couples the SDK to
  Smithay and Rust, makes the compositor an agent concern, and breaks the
  device/container symmetry. Rejected: the session owner is a peer (decision 6).
- **Use `wl-uinput-proxy` for input.** The community bridge for niri's
  pre-#4548 virtual input. Needs `/dev/uinput`, cannot run nested, and solves a
  bug that is now fixed. Rejected as obsolete.
- **niri IPC screenshot actions as the perception primitive.** They return
  before the file is written and cannot stream to stdout. Rejected in favour of
  `grim`.
- **A different compositor for the container (sway/Hyprland).** Both have
  virtual outputs natively, so no fork. Rejected because it forfeits niri's
  window model — the reason the feature is attractive — and would mean two
  compositor integrations instead of one.
- **Kernel-level EDID injection instead of a fork.** The known-good stock
  workaround: works on bare metal, but needs root and debugfs, is
  driver-specific, burns a real CRTC, and is impossible in a container.
  Rejected.
- **Wait for #3800 to land upstream.** It has had no maintainer review since
  2026-04. Waiting is not a plan; carrying a thin fork is. Rejected as the
  primary strategy, though landing it upstream remains desirable.
- **Treat computer control as a connector only.** A connector brings work in;
  window manipulation is work the navi *does*. Rejected as a category error
  (ADR 0010).

## Open questions

1. **The image path.** `ImageRef` is declared and unused; `buildOpenAIRequest`
   drops images; `Handler` returns `string`. Do we widen the tool contract to
   return image parts (honest, but touches the public `tool` ABI and every
   existing tool), or have a tool write a file and return a *reference* that a
   resolver attaches to the next message (fits `ImageRef.Ref`, keeps the ABI)?
   This gates "seeing" entirely and deserves its own record.
2. **Frame transport for the desktop portal.** Raw frames into ADR 0019's
   stream, or a VNC/RDP viewer binding beneath it? Bandwidth, latency, and
   whether the portal carries audio are unresolved.
3. **Declarative vs imperative window operations.** "Update the display" implies
   repeated re-rendering, but niri actions are imperative and mostly not
   idempotent (`MoveColumnRight` twice ≠ once), so a navi's idea of the screen
   drifts from the actual screen. Does the session owner expose *ensure*-style
   operations, or does the navi reconcile against `niri_windows` each time?
4. **Whether the event-stream connector is in scope at all**, or whether the
   first iteration is on-demand tools only.
5. **Fork governance.** When does the fork's patch series get a human-written
   rebase submitted upstream, and who owns the upstream-tracking loop until the
   planned navi does?
6. **Container input path.** The container's input arrives from its streaming
   client (wayvnc/RDP) via the virtual-input protocols, not from `/dev/uinput`.
   Whether an agent-driven (unattended) container also needs a synthetic input
   source is unresolved.
7. **A niri version policy.** What minimum niri does a navi require, and how is
   that checked at runtime rather than discovered as a confusing IPC parse
   error?

## Related

- [ADR 0004](./0004-component-packages-public-implementations-private.md) — component packages are public and dependency-light; implementations are private
- [ADR 0006](./0006-compile-time-omission-plus-runtime-ceiling.md) — compile-time omission plus runtime ceiling
- [ADR 0010](./0010-three-capability-layers.md) — tools, connectors, portals
- [ADR 0014](./0014-connectors-are-bidirectional-service-integrations.md) — connectors are bidirectional integrations
- [ADR 0019](./0019-portal-transport-bindings.md) — the portal stream and its bindings
- [ADR 0031](./0031-navi-peer-network.md) — the peer network
- [ADR 0041](./0041-go-libp2p-as-the-peer-transport-dependency.md) — dependency confinement (the pattern decision 5 applies to a repo)
- [ADR 0042](./0042-peer-discovery-relay-trust-and-ingress.md) — peer discovery and trust
