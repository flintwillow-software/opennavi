package agent

// defaultBudgetWarning is the fraction of a thought's context budget at
// which the deferral notice fires.
const defaultBudgetWarning = 0.8

// budgetNotice is injected once when a run approaches its context budget.
// There is no compaction (ADR 0013): the way to keep working is to pivot into
// a follow-up thought — a stm_write handoff, a dependent successor queued with
// thoughts_create, the plan rewritten with thoughts_update/thoughts_delete, and
// this thought finished with complete (ADR 0052 decision 3). It is advice
// only: the runtime does not pivot a thought by itself.
//
// The notice names the pause call by name (NAVI-723): a thought that had
// already written its handoff and queued a successor still called
// `thoughts_update status: pause` to hand off, and a parked thought never
// resumes on its own and its child stays blocked behind it — the chain
// stopped dead. The park path is for being interrupted by more urgent work,
// never for a budget pivot.
const budgetNotice = "System notice: this thought is approaching its context budget. " +
	"Finish a coherent unit of work now and pivot rather than grind: write the " +
	"handoff with stm_write, queue the successor as a dependent child with " +
	"thoughts_create (depends_on what it continues, and the skills it should " +
	"load), rewrite the queue with thoughts_update (depends_on replaces the whole " +
	"explicit set; prompt and context rewrite a stage), and delete what is no " +
	"longer needed with thoughts_delete. Then finish this thought with complete — " +
	"the child runs once you do. A pivot is a deliberate move-on, not a park: do " +
	"NOT call thoughts_update with status pause (or park the thought in any way) " +
	"to hand off — pause is for being interrupted by more urgent work, and a " +
	"parked thought never resumes on its own, so its child would stay blocked " +
	"forever. Do not try to hold the whole task in this thought."

func resolveBudgetWarning(f float64) float64 {
	if f <= 0 {
		return defaultBudgetWarning
	}
	return f
}

// estimateMessagesTokens sizes the transcript with the navi's declared token
// counter when one is present, so the deferral notice, assembly truncation,
// and the memory budgets all agree on how full a thought is (ADR 0039
// decision 3). Without a counter it falls back to the ~4-characters-per-token
// heuristic that shipped before.
func estimateMessagesTokens(messages []AgentMessage, count func(string) int) int {
	total := 0
	for _, m := range messages {
		if count != nil {
			total += count(m.Content)
			continue
		}
		total += (len(m.Content) + 3) / 4
	}
	return total
}
