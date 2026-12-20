package thought

import "sort"

// A plan of thoughts is a dependency-connected set of thoughts (ADR 0013
// decision 1: a task too large for one thought becomes a plan of
// thoughts). There is deliberately no plan object — the graph NAVI-378
// introduced *is* the plan, so these helpers read the shape out of a
// snapshot: what a plan is, where its output lands, and whether it
// finished (ADR 0016 closes it with a verification thought).

// implicitCreator returns the id a thought's implicit creator edge points
// at — the scheduling gate a child carries on the thought that created it
// (NAVI-657) — or "" when it has none. The edge exists only when the
// metadata tag agrees with DependsOn, so an inconsistent row cannot invent
// one.
func implicitCreator(t *Thought) string {
	if t == nil {
		return ""
	}
	creator := t.Metadata[MetadataImplicitDep]
	if creator == "" {
		return ""
	}
	for _, dep := range t.DependsOn {
		if dep == creator {
			return creator
		}
	}
	return ""
}

// isSplitRoot reports whether t is the root of a split: a parentless
// thought (no dependencies at all), or a thought whose only dependency is
// its own implicit creator edge — the head of its own split sitting
// directly beneath its creator (ADR 0052 decision 8).
func isSplitRoot(t *Thought) bool {
	if t == nil {
		return false
	}
	if len(t.DependsOn) == 0 {
		return true
	}
	creator := implicitCreator(t)
	return creator != "" && len(t.DependsOn) == 1 && t.DependsOn[0] == creator
}

// isPlanEdge reports whether child's dependency on dep is a plan stage
// edge. Explicit dependencies always are. An implicit creator edge counts
// as the plan's head edge only when dep is the root of the split (ADR 0052
// decision 8, amending ADR 0016): the creator joins the plan as its head,
// while a child whose creator is an interior stage of a declared plan
// keeps the implicit edge out of the plan as before. An unresolvable
// creator is not a known root, so its edge stays excluded.
func isPlanEdge(child *Thought, dep string, byID map[string]*Thought) bool {
	if child.Metadata[MetadataImplicitDep] != dep {
		return true
	}
	return isSplitRoot(byID[dep])
}

// Plan returns the dependency-connected component containing t: t, its
// transitive dependencies, and every thought transitively depending on
// any of them. Thoughts outside the component are not returned — an
// unrelated queued thought is not part of this task — and a standalone
// thought is its own one-member plan. Ids that the snapshot cannot
// resolve are skipped: an unknown dependency cannot join a plan here.
//
// Explicit dependencies are plan stage edges. An implicit creator edge
// (MetadataImplicitDep) is not, except as the head edge of a root
// split (ADR 0052 decision 8, NAVI-679): when the creator is the root of
// the split, the child joins the creator's component and the creator is
// the plan's head stage, so a single-child split is a two-stage plan that
// can close and be verified. Elsewhere the implicit edge stays a
// scheduling gate only.
func Plan(t *Thought, all []*Thought) []*Thought {
	if t == nil {
		return nil
	}
	byID := make(map[string]*Thought, len(all))
	for _, o := range all {
		byID[o.ID] = o
	}
	start, ok := byID[t.ID]
	if !ok {
		start = t
		byID[t.ID] = t
	}
	// Build the dependent map from plan stage edges: explicit deps, plus
	// implicit creator edges whose creator is the root of the split.
	dependents := make(map[string][]string, len(all))
	for _, o := range all {
		for _, dep := range o.DependsOn {
			if !isPlanEdge(o, dep, byID) {
				continue // implicit edge that is not a plan stage
			}
			dependents[dep] = append(dependents[dep], o.ID)
		}
	}

	seen := map[string]bool{start.ID: true}
	queue := []string{start.ID}
	out := []*Thought{start}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		next := append([]string(nil), dependents[id]...)
		if cur := byID[id]; cur != nil {
			for _, dep := range cur.DependsOn {
				if !isPlanEdge(cur, dep, byID) {
					continue // skip non-plan implicit edges in backward walk
				}
				next = append(next, dep)
			}
		}
		for _, nid := range next {
			if seen[nid] {
				continue
			}
			o, ok := byID[nid]
			if !ok {
				continue
			}
			seen[nid] = true
			out = append(out, o)
			queue = append(queue, nid)
		}
	}
	return out
}

// PlanSinks returns the ids of the plan members nothing else in the plan
// depends on — the stages where the plan's output lands. Sorted, so the
// result is deterministic. Empty when every member is depended on (which
// a graph with a cycle would look like).
//
// Any dependency inside the plan counts, including an implicit creator
// edge: a child waits for its creator even when that edge is not a stage
// edge, so the creator is upstream of the child and is not where the
// plan's output lands. For a root split this keeps the creator as the
// head and the children as the sinks.
func PlanSinks(members []*Thought) []string {
	inPlan := make(map[string]bool, len(members))
	for _, m := range members {
		inPlan[m.ID] = true
	}
	hasDependent := make(map[string]bool, len(members))
	for _, m := range members {
		for _, dep := range m.DependsOn {
			if inPlan[dep] {
				hasDependent[dep] = true
			}
		}
	}
	sinks := make([]string, 0, len(members))
	for _, m := range members {
		if !hasDependent[m.ID] {
			sinks = append(sinks, m.ID)
		}
	}
	sort.Strings(sinks)
	return sinks
}

// PlanSucceeded reports whether every member of the plan reached
// "complete". A plan with a failed, cancelled, paused, or still-running
// member has not succeeded — and only a succeeded plan is worth checking
// (ADR 0016): a dead dependency already fails its dependents, so a
// verification of an unfinished plan would verify nothing.
func PlanSucceeded(members []*Thought) bool {
	if len(members) == 0 {
		return false
	}
	for _, m := range members {
		if m.Status != ThoughtComplete {
			return false
		}
	}
	return true
}
