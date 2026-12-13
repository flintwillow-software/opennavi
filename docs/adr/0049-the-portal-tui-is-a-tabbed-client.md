---
status: proposed
date: '2026-12-12'
supersedes: [0038]
tags:
  - adr
  - portal
  - tui
  - presentation
---

# 0049 — The portal TUI is a tabbed client: a chain-grid home, a current-thought page, and generated chrome

## Context

ADR 0038 made the portal TUI a real client and its decisions held: the model is
descriptor-driven (0017), writes through one path (0019 decision 7), and is fed
by a push pump. Its **home screen**, though, was defined as "the running
thought's conversation with a persistent steer input" (decision 3). Using it
showed three problems that only appear once the TUI is real:

1. **The conversation is a poor answer to "what is happening?"** A navi runs a
   *chain* — a thought, its ancestors, and what it unblocks. Home showed one
   conversation at a time, so the queue's shape was invisible; the running
   thought was one row in a table on another screen.
2. **The steer box competed with reading.** A persistent focused input on the
   screen where you watch a run means every printable rune is text, so the
   action keys are one `esc` away and the reader must think about which mode
   they are in before either reading or typing.
3. **There was no navigation chrome.** ADR 0038 decision 4 chose tabs and left
   the specific shape open (question 4); nothing was built, so "where am I and
   how do I leave" had no answer on screen.

NAVI-593 (the polish pass) was cancelled before landing: its one commit had been
written before the NAVI-602/603/604 chrome work and conflicted with `main` on 20
paths — two divergent rewrites of the same files.

## Decision

1. **The TUI has four tabs, always visible.** `home`, `current`, `queue`,
   `settings`, selected by `1`-`4`. The tab bar is a frame REGION above the
   header, so a pushed screen (a detail, a live conversation) keeps the bar and
   stays associated with the tab it came from. A narrow terminal drops trailing
   tabs and says how many, rather than drawing a corrupted row.

2. **Home is a GRID OF CHAIN TILES.** Each tile is one active dependency chain —
   the closure of the running thoughts over declared `depends_on` edges, upward
   through completed ancestors whose dependents are still waiting and downward
   through what they unblock — drawn as an indented forest with box-drawing
   connectors. Independent chains are separate tiles; the grid fits as many as
   the region allows and counts the rest. When there is no chain to draw (no
   running thought, or a type with no self-relation), home falls back to the
   flat queue list, and the header says `queue · N` so it never claims to be
   showing chains.

3. **`current` is where a single thought lives.** It renders the thought's
   conversation through the same chat component home used to (one renderer, two
   contexts), plus the **steer box for a non-terminal thought only** — pending,
   running, paused. A finished thought is readable and has no input, so there is
   never a steer field with no live target. Entering a chain node or a queue row
   opens that thought there.

4. **`settings` is an honest stub.** The page exists so the tab bar is not
   lying, and it says it is empty rather than rendering a blank panel.

5. **The footer is an identity region.** The navi's own name on the left — the
   name it declares (`navi.New("bastilli", …)`), delivered through
   `portal.Deps.Name` so a client never guesses — and the transient status on
   the right.

6. **Chrome is generated, not hand-kept.** The keymap is declared once in
   `keys.go` and both the dispatch and the footer read it, per NAVI-593's
   substance rebuilt on the merged chrome. A digit key YIELDS to a focused text
   field: a priority is a number, and stealing `2` for a tab made the staged
   enqueue flow silently use the default. Home has no text field, so there the
   digits are always tabs.

7. **The render layer is testable at two levels.** Golden files pin the frame
   at fixed sizes (the NAVI-588 seam, extended with a chain so the grid is what
   is pinned), and `teatest` drives the real Bubble Tea program and asserts on
   the bytes it writes. `scripts/pty-preview.py` renders a running binary in a
   real pseudo-terminal, so a layout change can be looked at without a daemon.

## Consequences

- The navi's running work is legible at a glance, and typing is a place you go
  (`current`) rather than a mode the reading screen is permanently in.
- Home no longer means "the conversation", so ADR 0038 decisions 3 and 5's first
  context are superseded; decision 5's "one chat component" principle is kept
  and strengthened — `current` and a pushed live screen share it.
- `teatest` becomes a test-only direct dependency, and it pulls
  `charmbracelet/x/exp/golden`, whose init registers `-update`. The golden
  harness therefore LOOKS UP the flag instead of registering it; both spellings
  keep working.
- The navi-standard template now registers the in-process TUI portal when a
  terminal is watching and the run is not headless. Before this the template
  declared `tui` but added no in-process portal, so `just run-navi-standard`
  could not show the TUI at all — the development loop was the remote-attach
  flow.
- A p2p future is left open: home's tile grid is the natural place for one tile
  per navi when a team connects through a relay. That needs the peer topology
  work and is not claimed here.

## Alternatives considered

- **Keep home as the conversation and add a chains sidebar.** Rejected: it
  keeps the inversion — a single thought as the subject and the working set as
  an annotation — and the sidebar cannot show more than one chain.
- **Make `current` the default tab.** Rejected: the first question on opening a
  TUI is "what is running and what follows", not "what did one thought say".
- **Resurrect NAVI-593.** Rejected: it conflicted with the merged chrome on 20
  paths, so rebuilding on the current code was cheaper and less error-prone than
  reconciling two rewrites of the same files.
- **A pager for the chain grid.** Rejected for now: home is a glance, the queue
  page is the tool for walking many thoughts.
