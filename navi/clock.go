package navi

import (
	"runtime/debug"
	"strings"
	"time"
)

// Clock plausibility (NAVI-414, ADR 0076).
//
// The queue gates deferred thoughts on the local wall clock: `Thought.Due`
// is `!DeferUntil.After(now)` and `Dequeue` skips a thought with `!t.Due(now)`.
// A clock BEHIND therefore looks at every persisted DeferUntil as far-future
// and skips the thought on every sweep — no error, no log, the work stalls
// silently until someone corrects the clock. A clock AHEAD fires it early.
//
// Only the BACKWARD half is locally detectable: `now` earlier than the process
// build time, or earlier than the newest persisted timestamp the queue saw in
// recovery, is implausible — a timestamp this navi wrote in its own past cannot
// precede the navi. The forward half is NOT detectable (a long power-off is the
// common case), so this check does not and must not claim to cover it (ADR 0076
// D3).
//
// The check is a startup diagnostic (D1/D5): it warns and records a health
// entry; it does not change claimability or refuse to serve (D2).

// clockCheck is the outcome of the backward-half plausibility check: the floor
// `now` was compared against and whether `now` is before it. Empty floor means
// nothing to compare against (no build time, no persisted thoughts) and the
// check passes.
type clockCheck struct {
	floor  time.Time
	source string // "build time" | "newest persisted timestamp" | ""
	now    time.Time
}

// implausible reports whether the clock is before the floor it was checked
// against — the backward half only.
func (c clockCheck) implausible() bool {
	return !c.floor.IsZero() && c.now.Before(c.floor)
}

// clockNow is the clock the plausibility check reads. It is the same seam the
// policy TTL uses (policyClock), so a test can move one instant and see both
// agree (ADR 0076 D5). Nil is time.Now.
func (n *Navi) clockNow() time.Time {
	if n.policyClock != nil {
		return n.policyClock()
	}
	return time.Now()
}

// processBuildTime is the navi binary's build time from the Go build info's
// vcs.time setting, or the zero time when it is absent (a test build, or a
// build outside a git checkout). It is one of the two backward-half floors.
func processBuildTime() time.Time {
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi == nil {
		return time.Time{}
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.time" {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(s.Value)); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// checkClock runs the backward-half plausibility check (ADR 0076 D1) and
// returns its outcome. Two floors: the process build time, and the newest
// persisted timestamp the queue holds (NewestPersisted). The check passes when
// either floor is zero or `now` is not before it. It is a pure read: it does
// not touch the queue, and it does not change claimability.
func (n *Navi) checkClock() clockCheck {
	now := n.clockNow()
	c := clockCheck{now: now}
	if bt := processBuildTime(); !bt.IsZero() {
		c.floor, c.source = bt, "build time"
	}
	if n.Thoughts != nil {
		if np := n.Thoughts.NewestPersisted(); !np.IsZero() && np.After(c.floor) {
			c.floor, c.source = np, "newest persisted timestamp"
		}
	}
	return c
}

// reportClockCheck runs checkClock and, when the clock is implausible
// backwards, logs a WARN naming the floor and the consequence (deferred work
// will not run until the clock is corrected) and returns the health entry to
// record. When the clock is plausible it returns the zero entry (not added).
//
// The message says "backward" and does not claim the forward case is covered
// (ADR 0076 D1/D3).
func (n *Navi) reportClockCheck() (ConnectorHealth, bool) {
	c := n.checkClock()
	if !c.implausible() {
		return ConnectorHealth{}, false
	}
	n.log.Warn("clock is implausible backwards: deferred work will not run until the clock is corrected",
		"now", c.now.UTC().Format(time.RFC3339),
		"floor", c.floor.UTC().Format(time.RFC3339),
		"floor_source", c.source)
	return ConnectorHealth{
		Name:  "clock",
		State: ConnectorFailed,
		Reason: "clock is implausible backwards: now " + c.now.UTC().Format(time.RFC3339) +
			" is before the " + c.source + " " + c.floor.UTC().Format(time.RFC3339) +
			"; deferred work will not run until the clock is corrected",
	}, true
}
