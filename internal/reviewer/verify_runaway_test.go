package reviewer

import (
	"fmt"
	"testing"

	"github.com/elecnix/cite/internal/model"
)

// The verifier must spend its one bounded recovery on a runaway, as the review
// path does. Without it, one finding whose verify call spent its budget on
// reasoning turned the gate into COULD_NOT_EVALUATE, with no finding reported.
func TestVerifierRecoversFromARunawayGeneration(t *testing.T) {
	for _, effort := range []string{"", "none"} {
		t.Run("effort="+effort, func(t *testing.T) {
			var verifyCalls []model.CompletionRequest
			c := &fakeClient{fn: func(_ int, req model.CompletionRequest) (string, error) {
				switch {
				case isTriageCall(req):
					return triageJSON("a.go"), nil
				case req.System == embeddedVerifyPrompt:
					verifyCalls = append(verifyCalls, req)
					if len(verifyCalls) == 1 {
						return "", fmt.Errorf("%w: 16384 of 16384 output tokens went to reasoning", model.ErrRunaway)
					}
					return `{"verdict":"supported","refuting_path":"","refuting_line":0,"refuting_quote":"","reason":"nil reaches line 2"}`, nil
				}
				f := mkFinding("f1", model.CategoryCrash, 2, 2, "certain", []map[string]any{mkEvidence(2, "added line alpha here")})
				return reviewJSON("a.go", "reviewed", []map[string]any{f}), nil
			}}
			o := baseOptions(c)
			o.Verify = true
			o.ReasoningEffort = effort
			rec, err := runOnce(t, baseInputs(), o)
			if err != nil {
				t.Fatal(err)
			}
			if len(verifyCalls) != 2 {
				t.Fatalf("verify calls = %d, want 2: the runaway and one bounded recovery", len(verifyCalls))
			}
			if got := verifyCalls[1].ReasoningEffort; got != recoveryReasoningEffort {
				t.Errorf("recovery reasoning_effort = %q, want %q", got, recoveryReasoningEffort)
			}
			if got, want := verifyCalls[1].MaxOutputTokens, runawayRecoveryBudget(verifyCalls[0].MaxOutputTokens); got != want {
				t.Errorf("recovery max_tokens = %d, want %d", got, want)
			}
			if len(rec.Findings) != 1 || rec.Findings[0].VerifierResult != "supported" {
				t.Fatalf("want the recovered verdict to stand, got %+v", rec.Findings)
			}
		})
	}
}

// An operator who chose a reasoning effort keeps it: Cite re-sends nothing.
func TestVerifierRunawayIsTerminalWhenAnEffortIsPinned(t *testing.T) {
	verifyCalls := 0
	c := &fakeClient{fn: func(_ int, req model.CompletionRequest) (string, error) {
		switch {
		case isTriageCall(req):
			return triageJSON("a.go"), nil
		case req.System == embeddedVerifyPrompt:
			verifyCalls++
			return "", fmt.Errorf("%w: the whole budget went to reasoning", model.ErrRunaway)
		}
		f := mkFinding("f1", model.CategoryCrash, 2, 2, "certain", []map[string]any{mkEvidence(2, "added line alpha here")})
		return reviewJSON("a.go", "reviewed", []map[string]any{f}), nil
	}}
	o := baseOptions(c)
	o.Verify = true
	o.ReasoningEffort = "high"
	if _, err := runOnce(t, baseInputs(), o); err != nil {
		t.Fatal(err)
	}
	if verifyCalls != 1 {
		t.Fatalf("verify calls = %d, want 1: a pinned effort is not overridden", verifyCalls)
	}
}

// The action's default is "none", not an empty value. The review path used to
// treat that default as an operator pin and skip its recovery, which is how a
// model that ignores "none" reached COULD_NOT_EVALUATE without an answer.
func TestReviewRecoversWhenTheEffortIsTheDefaultNone(t *testing.T) {
	var reviewCalls []model.CompletionRequest
	c := &fakeClient{fn: func(_ int, req model.CompletionRequest) (string, error) {
		switch {
		case isTriageCall(req):
			return triageJSON("a.go"), nil
		case req.System == embeddedVerifyPrompt:
			return `{"verdict":"supported","refuting_path":"","refuting_line":0,"refuting_quote":"","reason":"ok"}`, nil
		}
		reviewCalls = append(reviewCalls, req)
		if len(reviewCalls) == 1 {
			return "", fmt.Errorf("%w: the whole budget went to reasoning", model.ErrRunaway)
		}
		f := mkFinding("f1", model.CategoryCrash, 2, 2, "certain", []map[string]any{mkEvidence(2, "added line alpha here")})
		return reviewJSON("a.go", "reviewed", []map[string]any{f}), nil
	}}
	o := baseOptions(c)
	o.Verify = false
	o.ReasoningEffort = "none"
	if _, err := runOnce(t, baseInputs(), o); err != nil {
		t.Fatal(err)
	}
	if len(reviewCalls) != 2 {
		t.Fatalf("review calls = %d, want 2: the runaway and one recovery", len(reviewCalls))
	}
	if got := reviewCalls[1].ReasoningEffort; got != recoveryReasoningEffort {
		t.Errorf("recovery reasoning_effort = %q, want %q", got, recoveryReasoningEffort)
	}
}

// A second runaway is still an error, never a verdict: the finding stays a
// non-blocking note marked verifier=error, and the run's gate sees that it
// could not be evaluated. The step log names the spent answer budget, so an
// operator can tell it from a provider outage.
func TestVerifierBudgetExhaustionIsAnErrorNotAVerdict(t *testing.T) {
	verifyCalls := 0
	c := &fakeClient{fn: func(_ int, req model.CompletionRequest) (string, error) {
		switch {
		case isTriageCall(req):
			return triageJSON("a.go"), nil
		case req.System == embeddedVerifyPrompt:
			verifyCalls++
			return "", fmt.Errorf("%w: the whole budget went to reasoning", model.ErrRunaway)
		}
		f := mkFinding("f1", model.CategoryCrash, 2, 2, "certain", []map[string]any{mkEvidence(2, "added line alpha here")})
		return reviewJSON("a.go", "reviewed", []map[string]any{f}), nil
	}}
	o := baseOptions(c)
	o.Verify = true
	o.ReasoningEffort = "none"
	rec, err := runOnce(t, baseInputs(), o)
	if err != nil {
		t.Fatal(err)
	}
	if verifyCalls != 2 {
		t.Fatalf("verify calls = %d, want 2: one attempt and one bounded recovery", verifyCalls)
	}
	if len(rec.Findings) != 1 || rec.Findings[0].Blocks || rec.Findings[0].VerifierResult != string(VerifierError) {
		t.Fatalf("want one non-blocking finding with a verifier error, got %+v", rec.Findings)
	}
}
