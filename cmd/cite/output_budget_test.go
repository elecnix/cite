package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/elecnix/cite/internal/config"
	"github.com/elecnix/cite/internal/model"
	"github.com/elecnix/cite/internal/publisher"
)

// reasoningProvider is an OpenAI-compatible endpoint whose model thinks for
// a fixed number of tokens before it answers, and bills that thinking against
// max_tokens the way Ollama does. A request whose budget is smaller than the
// thinking gets the measured runaway shape back: every output token went to
// reasoning and the content is empty. A request with room enough gets the
// answer. The real client classifies both, so the test exercises the
// production path rather than a pre-cooked error.
type reasoningProvider struct {
	think  int
	answer string

	mu     sync.Mutex
	budget []int // max_tokens of each request, in order
}

func (p *reasoningProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		MaxTokens int `json:"max_tokens"`
	}
	_ = json.Unmarshal(raw, &req)
	p.mu.Lock()
	p.budget = append(p.budget, req.MaxTokens)
	p.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if req.MaxTokens > 0 && req.MaxTokens < p.think {
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"","reasoning":%q},"finish_reason":"length"}],`+
			`"usage":{"prompt_tokens":50,"completion_tokens":%d,"completion_tokens_details":{"reasoning_tokens":%d}}}`,
			strings.Repeat("still thinking ", 40), req.MaxTokens, req.MaxTokens)
		return
	}
	content, _ := json.Marshal(p.answer)
	fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s,"reasoning":"done"},"finish_reason":"stop"}],`+
		`"usage":{"prompt_tokens":50,"completion_tokens":%d,"completion_tokens_details":{"reasoning_tokens":%d}}}`,
		content, p.think+80, p.think)
}

func (p *reasoningProvider) budgets() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.budget...)
}

// The review that ran out on elecnix/your-attention #279 spent all 131072
// tokens of the built-in budget on reasoning. This fake thinks for 150000
// tokens, so the built-in budget reproduces that run, and the larger budget
// the max_output_tokens input carries lets the same model finish.
const reviewThink = 150000

// localReviewVerdict runs one local review against a provider that thinks
// for reviewThink tokens and returns the verdict and the budgets requested.
func localReviewVerdict(t *testing.T, configYAML string) (model.RunRecord, []int) {
	t.Helper()
	chdirTempWithPostImage(t)
	p := &reasoningProvider{think: reviewThink, answer: `{"schema_version":1,"path":"x.txt","outcome":"reviewed","findings":[]}`}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	setFakeModelEnv(t, srv.URL)
	diffPath, cfgPath := writeDiffAndConfig(t, configYAML)

	var report bytes.Buffer
	_ = captureStdout(t, func() {
		// A COULD_NOT_EVALUATE run returns the gate error; the verdict is
		// read from the report either way.
		_ = reviewLocal(diffPath, "", mustSettings(t, cfgPath), model.StructuredOutputResponseFormat, publisher.JSONReportSink(&report))
	})
	var got struct {
		Run model.RunRecord `json:"run"`
	}
	if err := json.Unmarshal(report.Bytes(), &got); err != nil {
		t.Fatalf("report is not valid JSON: %v\n%s", err, report.String())
	}
	return got.Run, p.budgets()
}

// CONTROL: on the built-in budget, a model that thinks past it never answers
// and the run cannot evaluate the file. This is the #279 failure, reproduced.
func TestBuiltInBudgetLosesAReviewThatThinksPastIt(t *testing.T) {
	t.Setenv(maxOutputTokensEnv, "")
	rec, budgets := localReviewVerdict(t, "")
	if rec.Verdict != model.VerdictCouldNotEvaluate {
		t.Fatalf("verdict = %s (%s), want COULD_NOT_EVALUATE on the built-in budget", rec.Verdict, rec.VerdictReason)
	}
	if !containsInt(budgets, config.DefaultReviewMaxOutputTokens) {
		t.Fatalf("budgets requested = %v, want the built-in %d on the review call", budgets, config.DefaultReviewMaxOutputTokens)
	}
}

// The fix: the same model, with the max_output_tokens input set above its
// thinking, writes a review and the run evaluates every file.
func TestMaxOutputTokensInputLetsAReviewThatThinksPastTheDefaultFinish(t *testing.T) {
	t.Setenv(maxOutputTokensEnv, "262144")
	rec, budgets := localReviewVerdict(t, "")
	if rec.Verdict == model.VerdictCouldNotEvaluate {
		t.Fatalf("verdict = COULD_NOT_EVALUATE (%s); the configured budget did not reach the review call (budgets %v)", rec.VerdictReason, budgets)
	}
	if !rec.Coverage.Complete {
		t.Fatalf("coverage incomplete: %+v", rec.Files)
	}
	if !containsInt(budgets, 262144) {
		t.Fatalf("budgets requested = %v, want 262144 on the review call", budgets)
	}
}

func containsInt(xs []int, want int) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// The ladder for the review budget: flag, then the environment variable the
// action input sets, then roles.review.max_output_tokens in the file, then
// the built-in default. The review deadline derives from whichever wins.
func TestMaxOutputTokensLadder(t *testing.T) {
	paths := writeFiles(t, "cfg.yml", "roles:\n  review:\n    max_output_tokens: 65536\n")
	groups := groupConfig | groupEndpoint | groupOutput

	review := func(st *settings) model.RoleConfig { return st.Config.Role(model.RoleReview) }

	t.Setenv(maxOutputTokensEnv, "")
	st, err := testSettings(t, groups, paths)
	if err != nil {
		t.Fatal(err)
	}
	if got := review(st).MaxOutputTokens; got != 65536 {
		t.Errorf("an empty input: cap = %d, want the file's 65536", got)
	}

	t.Setenv(maxOutputTokensEnv, "262144")
	st, err = testSettings(t, groups, paths)
	if err != nil {
		t.Fatal(err)
	}
	if got := review(st); got.MaxOutputTokens != 262144 || got.Timeout != config.DerivedReviewTimeout(262144) {
		t.Errorf("the input: cap = %d, timeout = %s; want 262144 and %s", got.MaxOutputTokens, got.Timeout, config.DerivedReviewTimeout(262144))
	}
	if src := st.Sources[maxOutputTokensKey]; src != "env:"+maxOutputTokensEnv {
		t.Errorf("source = %q, want the environment", src)
	}

	st, err = testSettings(t, groups, paths, "--max-output-tokens", "200000")
	if err != nil {
		t.Fatal(err)
	}
	if got := review(st).MaxOutputTokens; got != 200000 {
		t.Errorf("the flag: cap = %d, want 200000 over the environment", got)
	}

	t.Setenv(maxOutputTokensEnv, "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	st, err = testSettings(t, groups, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := review(st).MaxOutputTokens; got != config.DefaultReviewMaxOutputTokens {
		t.Errorf("no rung: cap = %d, want the built-in %d", got, config.DefaultReviewMaxOutputTokens)
	}
}

// A budget that is not a positive whole number stops the run before any
// model call, rather than reviewing on a number the operator did not write.
func TestMaxOutputTokensRejectsANonNumber(t *testing.T) {
	for _, bad := range []string{"lots", "-5", "0", "1.5"} {
		t.Setenv(maxOutputTokensEnv, bad)
		if _, err := testSettings(t, groupConfig|groupOutput, nil); err == nil || !strings.Contains(err.Error(), "max_output_tokens") {
			t.Errorf("%q: err = %v, want a max_output_tokens error", bad, err)
		}
	}
}

// The action input reaches the binary as the variable the settings read,
// and it defaults to empty, so a repository's roles.review.max_output_tokens
// still applies when the input is not set.
func TestActionWiresMaxOutputTokens(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	action := string(raw)
	block := inputBlock(action, "max_output_tokens")
	if block == "" {
		t.Fatal("action.yml declares no max_output_tokens input")
	}
	if !strings.Contains(block, "default: ''") {
		t.Errorf("max_output_tokens input must default to empty, got:\n%s", block)
	}
	if want := maxOutputTokensEnv + ": ${{ inputs.max_output_tokens }}"; !strings.Contains(action, want) {
		t.Errorf("action.yml does not pass the input as %q", want)
	}
}

// inputBlock returns the lines of one input under `inputs:`, up to the next
// input at the same indent.
func inputBlock(action, name string) string {
	lines := strings.Split(action, "\n")
	for i, l := range lines {
		if l != "  "+name+":" {
			continue
		}
		var out []string
		for _, m := range lines[i+1:] {
			if !strings.HasPrefix(m, "    ") && strings.TrimSpace(m) != "" {
				break
			}
			out = append(out, m)
		}
		return strings.Join(out, "\n")
	}
	return ""
}

// The claim-matching call asks a yes-or-no question, and a reasoning model
// thinks before it answers even that. At the old 200-token budget every such
// call on #279 ran out ("200 of 200 output tokens went to reasoning"), the
// matcher answered no, and the finding posted as a duplicate thread.
const classifyThink = 1000

func TestSameClaimMatcherAnswersAfterAReasoningModelThinks(t *testing.T) {
	p := &reasoningProvider{think: classifyThink, answer: `{"same": true}`}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	c := &model.OpenAICompatClient{BaseURL: srv.URL, Model: "m"}

	f, th, data := sameClaimFixture()
	if !newSameClaimMatcher(context.Background(), c, data, 5)(f, th) {
		t.Fatalf("the matcher answered no after the model thought for %d tokens (budgets %v); the finding would post as a duplicate", classifyThink, p.budgets())
	}
}

func TestReplyClassifierAnswersAfterAReasoningModelThinks(t *testing.T) {
	p := &reasoningProvider{think: classifyThink, answer: `{"rejecting": true}`}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	c := &model.OpenAICompatClient{BaseURL: srv.URL, Model: "m"}

	rejecting, err := classifyReply(context.Background(), c, "title", "author", "This is wrong; the lock is held.")
	if err != nil {
		t.Fatalf("classifyReply after %d tokens of thinking: %v (budgets %v)", classifyThink, err, p.budgets())
	}
	if !rejecting {
		t.Fatal("classifyReply lost the model's answer")
	}
}
