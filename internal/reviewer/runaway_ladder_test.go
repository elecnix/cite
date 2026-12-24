package reviewer

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/elecnix/cite/internal/config"
	"github.com/elecnix/cite/internal/model"
)

// truncatedMarker stands in for an answer the cap cut in half: content came
// back, so it is an overflow and not a runaway.
const truncatedMarker = "<truncated>"

// rejectedMarker stands in for an endpoint that refuses the request outright,
// as one that does not take reasoning_effort does.
const rejectedMarker = "<rejected>"

// sentCall is what one request asked the provider for.
type sentCall struct {
	budget      int
	effort      string
	temperature float64
}

// reviewCallsAgainst reviews a.go against a real endpoint that answers the
// review calls with the given bodies in order, repeating the last one, and
// returns the file's outcome with the review calls the provider saw. setup may
// adjust the options.
func reviewCallsAgainst(t *testing.T, setup func(*Options), bodies ...string) (*model.RunRecord, []sentCall, string) {
	t.Helper()
	var (
		mu    sync.Mutex
		calls []sentCall
	)
	bodies = append([]string{completion(triageJSON("a.go"))}, bodies...)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			MaxTokens       int     `json:"max_tokens"`
			ReasoningEffort string  `json:"reasoning_effort"`
			Temperature     float64 `json:"temperature"`
		}
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		body := bodies[min(len(calls), len(bodies)-1)]
		calls = append(calls, sentCall{req.MaxTokens, req.ReasoningEffort, req.Temperature})
		mu.Unlock()
		switch body {
		case runawayMarker:
			body = runawayReview(req.MaxTokens)
		case rejectedMarker:
			http.Error(w, `{"error":{"message":"unsupported parameter: reasoning_effort"}}`, http.StatusBadRequest)
			return
		case truncatedMarker:
			body = strings.Replace(completion(`{"schema_version":1,"path":"a.g`), `"stop"`, `"length"`, 1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	var logs strings.Builder
	o := baseOptions(&model.OpenAICompatClient{BaseURL: ts.URL, Model: "m"})
	o.Logger = func(f string, a ...any) { logs.WriteString(fmt.Sprintf(f, a...) + "\n") }
	if setup != nil {
		setup(&o)
	}
	rec, err := runOnce(t, baseInputs(), o)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return rec, append([]sentCall(nil), calls[1:]...), logs.String()
}

func withReviewCap(n int) func(*Options) {
	return func(o *Options) {
		cfg := config.Default()
		cfg.Roles = map[model.Role]config.RoleSpec{model.RoleReview: {MaxOutputTokens: n}}
		o.Cfg = cfg
	}
}

func wantCalls(t *testing.T, got, want []sentCall) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("review calls {budget effort temperature} = %v, want %v", got, want)
	}
}

// Issue #238: one file that runs away must not cost the verdict. In 41
// recorded recoveries, the bounded re-ask ran away as well on 17, and every
// one of those files was lost.
func TestSecondRunawayIsRecoveredToo(t *testing.T) {
	rec, _, _ := reviewCallsAgainst(t, func(o *Options) { o.ReasoningEffort = "none" },
		runawayMarker, runawayMarker, completion(reviewJSON2("a.go")))
	wantOneReviewed(t, rec)
}

// With the built-in cap, the first attempt gets a smaller budget, so a file
// that runs away once costs 40960 output tokens and not 139264. The full
// budget stays available to the last attempt, so a review that needs it can
// still get it.
func TestRunawayLadderAtTheBuiltInCap(t *testing.T) {
	rec, calls, logs := reviewCallsAgainst(t, nil, runawayMarker)
	if got := rec.Files[0]; got.State != model.FileErrored || got.Reason != "runaway_generation" {
		t.Fatalf("file = %q %q, want errored runaway_generation when every attempt runs away", got.State, got.Reason)
	}
	if rec.Coverage.Complete {
		t.Fatal("a file that never evaluated must leave coverage incomplete")
	}
	wantCalls(t, calls, []sentCall{
		{firstReviewBudget, "", 0},
		{recoveryMaxOutputTokens, recoveryReasoningEffort, 0},
		{config.DefaultReviewMaxOutputTokens, recoveryReasoningEffort, lastRecoveryTemperature},
	})
	for _, want := range []string{"cut from 32768 to 8192 tokens", "raised from 8192 to 131072 tokens", "temperature 0.5"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log must contain %q, got:\n%s", want, logs)
		}
	}
}

// A cap the operator chose is what the first attempt gets, even when it equals
// the built-in number. The full cap has then already run away, so the last
// recovery does not pay for it again.
func TestRunawayLadderKeepsAConfiguredCap(t *testing.T) {
	for _, tc := range []struct{ cap, last int }{
		{config.DefaultReviewMaxOutputTokens, firstReviewBudget},
		{262144, firstReviewBudget},
		{16384, 16384},
	} {
		t.Run(fmt.Sprint(tc.cap), func(t *testing.T) {
			_, calls, _ := reviewCallsAgainst(t, withReviewCap(tc.cap), runawayMarker)
			wantCalls(t, calls, []sentCall{
				{tc.cap, "", 0},
				{recoveryMaxOutputTokens, recoveryReasoningEffort, 0},
				{tc.last, recoveryReasoningEffort, lastRecoveryTemperature},
			})
		})
	}
}

// An answer the smaller first budget cut in half goes straight to the full
// budget, otherwise unchanged: that review was being written, not running away.
func TestAnswerCutByTheFirstBudgetGetsTheFullBudget(t *testing.T) {
	rec, calls, _ := reviewCallsAgainst(t, nil, truncatedMarker, completion(reviewJSON2("a.go")))
	wantOneReviewed(t, rec)
	wantCalls(t, calls, []sentCall{
		{firstReviewBudget, "", 0},
		{config.DefaultReviewMaxOutputTokens, "", 0},
	})
}

// An overflow of the full budget is still terminal: the same request truncates
// the same way.
func TestOverflowOfTheFullBudgetStaysTerminal(t *testing.T) {
	rec, calls, _ := reviewCallsAgainst(t, nil, truncatedMarker)
	if got := rec.Files[0]; got.State != model.FileErrored || got.Reason != "deterministic_failure" {
		t.Fatalf("file = %q %q, want errored deterministic_failure", got.State, got.Reason)
	}
	if len(calls) != 2 {
		t.Fatalf("review calls = %v, want the first budget and the full one", calls)
	}
}

// A recovery that starts its answer and overflows its small budget has stopped
// running away, so the next recovery, which has more room, is worth its call.
func TestRecoveryAnswerCutShortGetsTheNextRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*Options)
		last  int
	}{
		{"configured cap", withReviewCap(65536), firstReviewBudget},
		{"built-in cap", nil, config.DefaultReviewMaxOutputTokens},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, calls, _ := reviewCallsAgainst(t, tc.setup,
				runawayMarker, truncatedMarker, completion(reviewJSON2("a.go")))
			wantOneReviewed(t, rec)
			if want := (sentCall{tc.last, recoveryReasoningEffort, lastRecoveryTemperature}); len(calls) != 3 || calls[2] != want {
				t.Fatalf("review calls = %v, want a third one %v", calls, want)
			}
		})
	}
}

// A pinned effort takes no recovery, so nothing would give the review its
// budget back: the first attempt gets all of it.
func TestPinnedEffortKeepsTheFullFirstBudget(t *testing.T) {
	_, calls, _ := reviewCallsAgainst(t, func(o *Options) { o.ReasoningEffort = "high" }, runawayMarker)
	wantCalls(t, calls, []sentCall{{config.DefaultReviewMaxOutputTokens, "high", 0}})
}

// A fallback chain already bounds every leg but the last, and its last leg
// must keep the full budget.
func TestFallbackChainKeepsTheFullBudgetForItsLastLeg(t *testing.T) {
	_, calls, _ := reviewCallsAgainst(t, func(o *Options) {
		o.Client = model.NewFailoverClient(o.Client, []model.Client{o.Client}, nil)
	}, runawayMarker, completion(reviewJSON2("a.go")))
	wantCalls(t, calls, []sentCall{
		{model.DefaultLegCap, "", 0},
		{config.DefaultReviewMaxOutputTokens, "", 0},
	})
}

// An endpoint that refuses the recovery's reasoning_effort must not keep the
// full budget out of reach: a review that needs more than the first budget
// goes out once more as configured, and no further recovery is tried.
func TestRejectedRecoveryFallsBackToTheFullBudget(t *testing.T) {
	want := []sentCall{
		{firstReviewBudget, "", 0},
		{recoveryMaxOutputTokens, recoveryReasoningEffort, 0},
		{config.DefaultReviewMaxOutputTokens, "", 0},
	}
	t.Run("answers", func(t *testing.T) {
		rec, calls, _ := reviewCallsAgainst(t, nil, runawayMarker, rejectedMarker, completion(reviewJSON2("a.go")))
		wantOneReviewed(t, rec)
		wantCalls(t, calls, want)
	})
	t.Run("runs away", func(t *testing.T) {
		rec, calls, _ := reviewCallsAgainst(t, nil, runawayMarker, rejectedMarker, runawayMarker)
		if got := rec.Files[0]; got.State != model.FileErrored || got.Reason != "runaway_generation" {
			t.Fatalf("file = %q %q, want errored runaway_generation", got.State, got.Reason)
		}
		wantCalls(t, calls, want)
	})
}

// A second recovery the endpoint refuses asked for the full cap and never had
// it, so the review still goes out once as configured.
func TestRejectedSecondRecoveryStillReachesTheFullBudget(t *testing.T) {
	rec, calls, _ := reviewCallsAgainst(t, nil,
		runawayMarker, runawayMarker, rejectedMarker, completion(reviewJSON2("a.go")))
	wantOneReviewed(t, rec)
	if want := (sentCall{config.DefaultReviewMaxOutputTokens, "", 0}); len(calls) != 4 || calls[3] != want {
		t.Fatalf("review calls = %v, want a fourth one %v", calls, want)
	}
}

// A re-ask that already had the full cap counts: the last recovery must not pay
// for the full cap a second time.
func TestLastRecoveryKnowsALaterReaskHadTheFullCap(t *testing.T) {
	for name, first := range map[string]string{
		"unparseable first answer": completion("{not json"),
		"first answer cut short":   truncatedMarker,
	} {
		t.Run(name, func(t *testing.T) {
			_, calls, _ := reviewCallsAgainst(t, nil, first, runawayMarker)
			wantCalls(t, calls, []sentCall{
				{firstReviewBudget, "", 0},
				{config.DefaultReviewMaxOutputTokens, "", 0},
				{recoveryMaxOutputTokens, recoveryReasoningEffort, 0},
				{firstReviewBudget, recoveryReasoningEffort, lastRecoveryTemperature},
			})
		})
	}
}

// The run record says which call was not made at the pinned temperature.
func TestRunRecordShowsTheRecoveryTemperature(t *testing.T) {
	rec, _, _ := reviewCallsAgainst(t, nil, runawayMarker, runawayMarker, completion(reviewJSON2("a.go")))
	var got []float64
	for _, c := range rec.Calls {
		if c.Unit == unitReview {
			got = append(got, c.Temperature)
		}
	}
	if want := []float64{0, 0, lastRecoveryTemperature}; !reflect.DeepEqual(got, want) {
		t.Fatalf("recorded review temperatures = %v, want %v", got, want)
	}
}
