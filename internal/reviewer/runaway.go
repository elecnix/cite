package reviewer

import (
	"fmt"

	"github.com/elecnix/cite/internal/model"
)

const (
	// firstReviewBudget is the output budget of a review's first attempt when
	// nothing configures the cap. A runaway spends whatever it is given, so
	// the built-in 131072 bought four times the tokens and no answer. The
	// number is the one a leg with a fallback behind it gets, for the same
	// measured reason (model.DefaultLegCap): it fits about 95% of 123 measured reviews. The
	// rest are re-asked, and the full budget stays within their reach: at once
	// for an answer that was cut, on the last recovery for one that never
	// started.
	firstReviewBudget = model.DefaultLegCap

	// lastRecoveryTemperature makes the last recovery a different draw. The
	// attempts before it ran at the pinned 0, and issue #238 measured the same
	// request running away twice in a row there. No other call uses it.
	lastRecoveryTemperature = 0.5

	// maxRunawayRecoveries bounds the recoveries one file may spend.
	maxRunawayRecoveries = 2
)

// runawayRecovery is one re-ask of a review whose model never answered. It
// applies to a single call and never to the request the loop reuses.
type runawayRecovery struct {
	budget      int
	temperature float64
}

func (s runawayRecovery) apply(req model.CompletionRequest) model.CompletionRequest {
	req.ReasoningEffort = recoveryReasoningEffort
	req.MaxOutputTokens = s.budget
	req.Temperature = s.temperature
	return req
}

// nextRunawayRecovery returns recovery number spent (0 is the first) for a
// role whose resolved cap is limit, and false when none is left.
//
// The first is small, because most files that run away once answer inside it.
// It ran away again on 17 of 41 recorded recoveries, and it is also smaller
// than many reviews need, so the last one gets more room. When no attempt has
// had the full cap yet, that room is the full cap. When one has, and spent it
// all, paying for it again buys nothing.
func nextRunawayRecovery(spent, limit int, fullCapTried bool) (runawayRecovery, bool) {
	if spent >= maxRunawayRecoveries {
		return runawayRecovery{}, false
	}
	if spent == 0 {
		return runawayRecovery{budget: runawayRecoveryBudget(limit), temperature: pinnedTemperature}, true
	}
	budget := limit
	if fullCapTried {
		budget = min(limit, firstReviewBudget)
	}
	return runawayRecovery{budget: budget, temperature: lastRecoveryTemperature}, true
}

// firstAttemptBudget is the output budget of a review's first call. A cap
// somebody configured is an instruction and stands. A pinned reasoning effort
// takes no recovery, so nothing would give the review its budget back. A
// fallback chain bounds every leg but its last, which must keep the full cap.
func (r *Reviewer) firstAttemptBudget(limit int) int {
	_, _, configured := r.roleSettings(model.RoleReview, 0, 0, 0)
	_, chained := r.o.Client.(*model.FailoverClient)
	if configured > 0 || chained || reasoningPinnedByOperator(r.o.ReasoningEffort) {
		return limit
	}
	return min(limit, firstReviewBudget)
}

// budgetChange words the difference between two output budgets for the log. It
// has to match what the call does: a budget that did not move is not a cut.
func budgetChange(from, to int) string {
	switch {
	case to < from:
		return fmt.Sprintf("the output budget cut from %d to %d tokens", from, to)
	case to > from:
		return fmt.Sprintf("the output budget raised from %d to %d tokens", from, to)
	}
	return fmt.Sprintf("the output budget held at %d tokens", to)
}
