// Package reviewer runs the review pass (PLAN.md §7) and the finding
// validation pipeline (PLAN.md §8). The shape is the hybrid: ONE cheap
// whole-diff triage call first, serialized; then batched frontier calls over
// the flagged subset, with a bounded output per unit, a per-unit deadline, a
// run-global retry bucket and partial results written incrementally.
//
// Unflagged-file policy (§7 decision, documented): this implementation takes
// the safer default — files the triage pass did not flag are still reviewed
// in batched waves, after every flagged file. Triage flags therefore order
// and scope risk ranking rather than suppress reviews; a triage miss can
// cost money but cannot cost recall. The alternative (marking explicitly
// cleared unflagged files as reviewed with zero findings without a model
// call) was rejected because "the triage pass said it was fine" is exactly
// the shape of an all-or-nothing whole-diff failure, and coverage arithmetic
// would then rest on one cheap sample.
package reviewer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/elecnix/cite/internal/config"
	"github.com/elecnix/cite/internal/instructions"
	"github.com/elecnix/cite/internal/model"
	"github.com/elecnix/cite/internal/scope"
	"github.com/elecnix/cite/internal/xref"
)

// Verifier performs the mechanical external-claim checks (§8,
// "verify after, do not inform before"): git ls-tree for paths,
// definition-shaped search for symbols. The caller supplies the
// git/API-backed implementation; a nil Verifier makes path_exists /
// symbol_exists claims unverifiable, which drops any finding that declares
// one — fail closed.
type Verifier interface {
	PathExists(path string) bool
	SymbolExists(symbol string) bool
}

// DiscriminativeVerifier is the short discriminative call run on every
// finding that survived validation, convention questions aside (§8, "The
// verifier pass"). It must return VerifierSupported, VerifierUnsupported or
// VerifierNeedsContextNotProvided, with a one-sentence reason. It must NOT
// be framed as a judge arguing a finding is real: models are strong
// advocates and weak skeptics, so the production one (modelVerifier) asks
// for a trace and accepts a refutation only with a quoted line.
type DiscriminativeVerifier interface {
	Verify(in VerifyInput) (VerifierVerdict, string, error)
}

// Options configures a Reviewer. Cfg and Client are required.
type Options struct {
	Cfg          *config.Config
	Client       model.Client
	Instr        *instructions.ResolvedInstructions
	Verifier     Verifier
	DiscVerifier DiscriminativeVerifier
	// Verify installs the production verifier (modelVerifier) when
	// DiscVerifier is nil: one call per surviving finding, on Client.
	Verify bool
	Logger func(format string, args ...any)
	// StructuredOutput selects how the model is asked for schema-shaped JSON:
	// response_format (empty/default) or a forced function tool. It is wired
	// from the GitHub Action's structured_output input.
	StructuredOutput model.StructuredOutputMode
	// ReasoningEffort, when non-empty, is sent as reasoning_effort on every
	// call. Ollama counts reasoning tokens against max_tokens, so "none"
	// keeps a heavy reasoner from spending the whole output budget thinking.
	// It is wired from the GitHub Action's reasoning_effort input.
	ReasoningEffort string
	// RequireParameters adds the router-only provider.require_parameters
	// field to every call. It is ORed with the config key of the same name,
	// so the GitHub Action's require_parameters input can carry the setting
	// without a .github/cite.yml. OpenAI and other providers reject unknown
	// request arguments, so this stays opt-in.
	RequireParameters bool
}

// Inputs are the run inputs. Removed lines come from Diffs (they have no
// post-change anchor and are rendered in <removed_lines> with OLD numbers);
// there is deliberately no removed-image input.
type Inputs struct {
	Manifest      []scope.ManifestEntry
	Diffs         map[string]*scope.DiffFile
	PostImage     map[string][]byte // path -> full post-change file content
	PRDescription string
	Nonce         string // per-run nonce protecting untrusted blocks (§7)
	// PriorThreads maps a path to the earlier Cite threads on that file
	// and their replies (issue #168). Each file's review call carries only
	// its own entry.
	PriorThreads map[string][]scope.PriorThread
	// Related finds the code in other files that a file's changed lines
	// depend on. Nil means none: each call then sees its one file only.
	Related RelatedFinder
	// Unchanged names the files whose content an earlier run of this pull
	// request already reviewed to completion. They are recorded as skipped
	// (unchanged_since_review) and cost no model call; the caller carries
	// their earlier findings forward.
	Unchanged map[string]bool
}

// RelatedFinder returns the excerpts of other files that the changed lines
// of path depend on; *xref.Index is the production one. post is the
// post-change file and added its changed line numbers.
type RelatedFinder interface {
	Related(path string, post []string, added map[int]bool) []xref.Snippet
}

// Reviewer executes one review pass per Run call.
type Reviewer struct {
	o           Options
	segB        string // per-run cached context segment (see prompt.go)
	blockingSet map[model.Category]bool

	runCtx context.Context // run-scoped ctx handed to the discriminative verifier

	retryMu         sync.Mutex
	retryLeft       map[string]int // run-global retry token bucket, per unit type
	reasksSpent     int            // run-wide bounded re-asks spent (issue #73)
	echoCorrections int            // responses relabeled by the echo guard (issue #73)
	filesMu         sync.Mutex
	finalized       map[string]bool // manifest paths with a recorded terminal state

	usageMu sync.Mutex
	usage   model.Usage // run-total of every completion response's counters (§15)
	// usageCalls and costCalls count the responses folded into usage and
	// the ones among them that reported a cost. The run total is
	// provider-reported only when the two match (issue #103).
	usageCalls int
	costCalls  int

	// sessionID is sent with every call of the run (issue: cache hit
	// rate): OpenRouter routes calls sharing it to one upstream provider,
	// and so to one prompt cache.
	sessionID string

	callMu   sync.Mutex
	runStart time.Time
	callLog  []model.CallEntry // one entry per model call attempt, for forensics
}

// New builds a Reviewer.
func New(o Options) *Reviewer {
	set := map[model.Category]bool{}
	cats := o.Cfg.BlockingCategories
	if len(cats) == 0 {
		// An unset blocking set means the defaults; a repository may shrink
		// it and may never grow it (§8). (A deliberately empty configured
		// set is indistinguishable from unset here — recorded as a known
		// edge of the config representation.)
		cats = config.DefaultBlockingCategories()
	}
	for _, c := range cats {
		set[c] = true
	}
	r := &Reviewer{
		o:           o,
		blockingSet: set,
		retryLeft: map[string]int{
			unitTriage: defaultRetriesPerUnitType,
			unitReview: defaultRetriesPerUnitType,
			unitVerify: defaultRetriesPerUnitType,
		},
		finalized: map[string]bool{},
	}
	if r.o.DiscVerifier == nil && r.o.Verify {
		r.o.DiscVerifier = &modelVerifier{r: r}
	}
	return r
}

const (
	unitTriage = "triage"
	unitReview = "review"
	unitVerify = "verify"

	// defaultRetriesPerUnitType: ONE run-global token bucket per unit type,
	// not per-call budgets — 400 call sites × 3 retries each is 1,200
	// provider calls (§7). Transient provider errors draw from it; per-file
	// output-contract failures do NOT (issue #73): see defaultPerFileParseRetries.
	defaultRetriesPerUnitType = 3

	// Per-file budgets (issue #73), deliberately separate from the run-global
	// transient bucket: the measured CI failures show the judge intermittently
	// violating one file's output contract while every other file reviews
	// clean, and a shared bucket let one pathological file starve coverage for
	// the rest (four files lost in one attempt of PR #71). Worst case per file
	// is 1 initial + parse re-asks + 1 deadline re-ask — a fixed multiplier,
	// so an unmeasurable file still fails fast, with the budget spent recorded
	// on its outcome. Not configurable on purpose: a knob invites raising it
	// until a fast red becomes a slow red.
	defaultPerFileParseRetries    = 2
	defaultPerFileDeadlineRetries = 1

	// defaultPerFileRunawayRetries is the bounded recovery for a model that
	// never stopped. One, not more: the failure depends on how long the model
	// thinks on a given attempt, so a second identical roll buys another coin
	// flip rather than convergence. The recovery spends a call only when it can
	// differ from the attempt that failed, which means it goes out with the
	// allowance below; an operator who has already pinned a reasoning_effort
	// leaves nothing for Cite to add, so that case goes terminal here rather
	// than paying a full-budget call to repeat a request byte for byte.
	defaultPerFileRunawayRetries = 1

	// recoveryReasoningEffort holds the recovery attempt's thinking to a
	// fixed allowance. It reaches exactly one call, through boundNext, and
	// never touches the request the loop reuses. Cite never overrides an
	// explicit operator value, which is why the recovery is skipped rather
	// than forced when one is set. Measured on the failing request at the
	// same 12288 cap: unbounded reasoning finished on 1 attempt in 4, bounded
	// on 2 in 2.
	recoveryReasoningEffort = "low"

	// recoveryMaxOutputTokens is the budget the recovery asks for. The
	// recovery existed to be a request that could differ from the attempt
	// that failed, and until this was added it did not: reasoning_effort went
	// out and max_tokens came back at the operator's own cap, so the single
	// dimension the provider provably obeys was the one thing left untouched.
	//
	// The cap is the right lever because a runaway's reasoning length tracks
	// the budget it is handed rather than the task. Measured across two caps
	// on one request, 12288 gave a 96172-byte trace and 24576 gave 185951,
	// and the content stayed empty both times. A capture taken from CI
	// settles the shape as well: 65536 tokens on one documentation file
	// reached a decision by token 42912 and spent the remaining 34.5% of the
	// budget emitting one repeated token without ever writing the review,
	// with no repeated chunk at any of 200, 400, 800, 1600 or 3200 characters
	// and 629 distinct lines out of 659. That is deliberation that will not
	// stop, not a cycle, so bounding the budget is the intervention and
	// detecting a loop would have nothing to detect.
	//
	// Fixed rather than a fraction of the operator's cap, because a fraction
	// still scales with the thing that causes the failure. 8192 is above
	// every review this repository's own runs completed in without trouble
	// except the two largest, so it is a real answer budget and not a
	// sentence. It is never applied above the operator's own cap: what an
	// operator configured is the ceiling for the answer, and the recovery is
	// not where Cite argues with it.
	recoveryMaxOutputTokens = 8192
)

// runawayRecoveryBudget is the output budget the runaway recovery asks for:
// recoveryMaxOutputTokens, never above the cap the file's own role resolved
// to. A role pinned below the bound keeps the operator's number, because the
// bound exists to make the recovery a different request and a cap smaller
// than the bound already is one.
//
// A non-positive cap passes through unchanged. It reads as "unset" here, and
// the resolved cap never is: roleSettings only takes a configured value when
// it is above zero and otherwise falls back to the built-in default. Treating
// it as unbounded would make the recovery the one call in the loop carrying a
// budget nobody chose, and a zero in place of the caller's own number is a
// state the provider resolves rather than one Cite resolves on its behalf.
func runawayRecoveryBudget(cap int) int {
	if cap <= 0 || cap < recoveryMaxOutputTokens {
		return cap
	}
	return recoveryMaxOutputTokens
}

// reasoningPinnedByOperator reports whether the caller chose a reasoning
// allowance that a recovery must not override. The action's own default is the
// string "none", not an empty value: treating that default as a choice skipped
// every runaway recovery on a caller that never set the input, so one runaway
// from a model that ignores "none" became COULD_NOT_EVALUATE. An explicit value
// other than "none" is still never overridden.
func reasoningPinnedByOperator(effort string) bool {
	e := strings.TrimSpace(effort)
	return e != "" && !strings.EqualFold(e, "none")
}

// Tool-calling structured output. A provider that ignores response_format
// (Ollama Cloud does, silently) still honours a forced function call, so Cite
// can ask the model to deliver the schema-shaped answer as the tool's
// argument instead. One function per schema, so a run can never mistake a
// triage answer for a finding answer.
const (
	toolNameFindings = "report_findings"
	toolNameTriage   = "report_triage"

	toolFindingsDescription = "Report the review of one file. The argument must match this function's parameter schema exactly."
	toolTriageDescription   = "Report which changed files deserve a close review. The argument must match this function's parameter schema exactly."

	// toolDirective is appended to the system prompt in tools mode: a tool
	// left unused is a schema left unenforced.
	toolDirective = "\n\nDELIVERY: you MUST call the provided function and place your answer in its argument. " +
		"An answer written as prose or as a bare JSON object is discarded."

	// toolReaskPrompt is the user turn appended after a rejected tool attempt.
	toolReaskPrompt = "Please call the tool properly."
)

// structuredOutputMode resolves the configured mode, defaulting to the
// historical response_format path.
func (r *Reviewer) structuredOutputMode() model.StructuredOutputMode {
	if r.o.StructuredOutput == "" {
		return model.StructuredOutputResponseFormat
	}
	return r.o.StructuredOutput
}

// applyStructuredOutput wires the configured structured-output mode onto a
// request: a provider-enforced response_format, or a forced function tool
// whose parameters are the same schema.
func (r *Reviewer) applyStructuredOutput(req *model.CompletionRequest, schema json.RawMessage, toolName, toolDesc string) {
	if r.structuredOutputMode() == model.StructuredOutputTools {
		req.Tools = []model.ToolDef{model.NewToolDef(toolName, toolDesc, schema)}
		req.ToolChoice = map[string]any{
			"type":     "function",
			"function": map[string]string{"name": toolName},
		}
		req.System += toolDirective
		return
	}
	req.ResponseSchema = schema
}

// toolFollowUp builds the turns that tell a model its structured-output
// attempt was rejected. When the model called the tool, the conversation
// carries that call and a tool result naming the error — the shape every
// OpenAI-compatible endpoint expects — followed by the user turn that asks
// for a proper call. A prose answer with no call gets the assistant turn and
// the same ask.
func toolFollowUp(resp *model.CompletionResponse, perr error, kind string) []model.Message {
	detail := kind
	if perr != nil {
		detail = perr.Error()
	}
	var msgs []model.Message
	if resp != nil && len(resp.ToolCalls) > 0 {
		msgs = append(msgs,
			model.Message{Role: "assistant", ToolCalls: resp.ToolCalls},
			model.Message{Role: "tool", ToolCallID: resp.ToolCalls[0].ID, Content: "rejected: " + detail},
		)
	} else {
		text := ""
		if resp != nil {
			text = resp.Text
		}
		msgs = append(msgs, model.Message{Role: "assistant", Content: text})
	}
	ask := toolReaskPrompt
	if detail != "" {
		ask += "\n\nThe previous answer was rejected: " + detail
	}
	return append(msgs, model.Message{Role: "user", Content: ask})
}

// accumulateUsage folds one response's token counters into the run total.
// Calls arrive concurrently from the review worker pool, so the total is
// mutex-protected like the other run-scoped state.
func (r *Reviewer) accumulateUsage(u model.Usage) {
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	r.usage.InputTokens += u.InputTokens
	r.usage.OutputTokens += u.OutputTokens
	r.usage.CacheReadTokens += u.CacheReadTokens
	r.usage.CacheWriteTokens += u.CacheWriteTokens
	r.usage.CostUSD += u.CostUSD
	r.usageCalls++
	if u.CostReported {
		r.costCalls++
	}
	// Roles may use different providers: a total that mixes billed calls
	// with unbilled ones is partial, so it is not provider-reported.
	r.usage.CostReported = r.costCalls == r.usageCalls
}

// totalUsage returns the accumulated run-total.
func (r *Reviewer) totalUsage() model.Usage {
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	return r.usage
}

func (r *Reviewer) logf(format string, args ...any) {
	if r.o.Logger != nil {
		r.o.Logger(format, args...)
	}
}

// tryRetry consumes one retry token from the run-global bucket for the unit
// type; false means exhausted.
func (r *Reviewer) tryRetry(unit string) bool {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	if r.retryLeft[unit] <= 0 {
		return false
	}
	r.retryLeft[unit]--
	return true
}

// noteReask records one bounded re-ask spent (issue #73): a per-file parse
// re-ask or a fresh-budget deadline re-ask. The run-wide total surfaces in
// the gate's COULD_NOT_EVALUATE reason — the judge's condition, not just a
// coverage count.
func (r *Reviewer) noteReask() {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	r.reasksSpent++
}

// noteEchoCorrection records one response relabeled by the deterministic echo
// guard (issue #73) — a saved model round-trip on exactly the flakiness the
// issue measures.
func (r *Reviewer) noteEchoCorrection() {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	r.echoCorrections++
}

// recordCall appends one per-attempt entry to the run's call log. The log
// answers the forensics question the raw CI log cannot: which calls ran, when,
// how long each took, and what each cost. A run killed mid-flight still
// carries the entries recorded so far — Run attaches the log to the record it
// returns, and the GitHub Action archives that record on every run.
func (r *Reviewer) recordCall(unit string, attempt int, start time.Time, dur time.Duration, req model.CompletionRequest, resp *model.CompletionResponse, err error) {
	prefixID, prefixBytes := cachePrefix(req)
	e := model.CallEntry{
		Unit:        unit,
		Attempt:     attempt + 1,
		StartS:      start.Sub(r.runStart).Seconds(),
		DurationS:   dur.Seconds(),
		Outcome:     model.CallOK,
		PrefixID:    prefixID,
		PrefixBytes: prefixBytes,
		PromptBytes: len(req.System) + len(req.User),
	}
	switch {
	case err != nil && errors.Is(err, model.ErrDeadline):
		e.Outcome = model.CallDeadlineExceeded
		e.Error = err.Error()
	case err != nil && errors.Is(err, model.ErrDeterministic):
		e.Outcome = model.CallDeterministicFail
		e.Error = err.Error()
	case err != nil:
		if ctxErr := r.runCtx.Err(); ctxErr != nil {
			e.Outcome = model.CallCanceled
		} else {
			e.Outcome = model.CallError
		}
		e.Error = err.Error()
	case resp != nil:
		e.InputTokens = resp.Usage.InputTokens
		e.OutputTokens = resp.Usage.OutputTokens
		e.CostUSD = resp.Usage.CostUSD
		e.CacheReadTokens = resp.Usage.CacheReadTokens
		e.CacheWriteTokens = resp.Usage.CacheWriteTokens
		e.Provider = resp.Provider
		e.Model = resp.Model
		if resp.FinishReason == "length" {
			e.Outcome = model.CallTruncated
		}
	}
	r.callMu.Lock()
	defer r.callMu.Unlock()
	r.callLog = append(r.callLog, e)
}

// cachePrefix names a request's cacheable prefix and measures it: the system
// prompt, plus the user message up to and including the cache breakpoint when
// it carries one. Calls with the same id can share one provider cache entry;
// model.CacheCeiling groups on it.
func cachePrefix(req model.CompletionRequest) (id string, bytes int) {
	prefix := req.System
	if i := strings.Index(req.User, cacheBreakpoint); i >= 0 {
		prefix += req.User[:i+len(cacheBreakpoint)]
	}
	sum := sha256.Sum256([]byte(prefix))
	return hex.EncodeToString(sum[:6]), len(prefix)
}

// newSessionID returns a fresh per-run identifier. It is derived from nothing
// in the run (not the nonce, which guards the untrusted blocks), so sending
// it to a router reveals nothing about the prompt.
func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "cite-" + hex.EncodeToString(b)
}

// requireParameters reads the require_parameters knob off the loaded
// configuration. Cfg is required on Options, but the nil guard keeps a
// misconstructed Reviewer from panicking mid-run (mirrors roleSettings).
func requireParameters(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.RequireParameters
}

// roleSettings resolves effective role configuration with the §7 defaults:
// timeouts are per role because a slow local model and a fast hosted one
// cannot share one number.
//
// It is a thin adapter over config.Config.RoleSettings, which owns the
// three-layer ladder: the explicit roles.<role> knob, else the resolved
// model entry's max_tokens, else the built-in default this call site
// supplies. An explicit max_output_tokens is an operator instruction and
// wins outright; the model entry's max_tokens raises the cap on a roomy
// model and lowers it on a narrow one, which is the only ceiling Cite can
// know without querying for it.
//
// The review deadline has no fixed default: when no explicit timeout is
// configured it derives from the SAME resolved cap (issue #28) via
// config.DerivedReviewTimeout, so a larger token budget buys proportionally
// more wall clock instead of dying at "context deadline exceeded". Triage and
// assemble keep the fixed defaults this function is handed; they emit bounded
// output regardless of file size.
//
// A cap that is still too small truncates, and a truncation stays terminal
// and reported (model.ErrDeterministic → FileErrored → COULD_NOT_EVALUATE).
// Raising the ceiling must never turn a truncation into a silent partial
// review.
func (r *Reviewer) roleSettings(role model.Role, defTimeout time.Duration, defConcurrency, defMaxTokens int) (timeout time.Duration, concurrency, maxTokens int) {
	if r.o.Cfg == nil {
		return defTimeout, defConcurrency, defMaxTokens
	}
	rc := r.o.Cfg.RoleSettings(role, config.RoleDefaults{
		Timeout:     defTimeout,
		Concurrency: defConcurrency,
		MaxTokens:   defMaxTokens,
	})
	return rc.Timeout, rc.Concurrency, rc.MaxOutputTokens
}

// completeWithRetry performs one bounded model call. Deterministic failures
// are terminal (a truncated response truncates identically on retry);
// transient failures consume from the run-global bucket. A deadline expiry is
// ALSO terminal: re-issuing a call that just burned its whole wall-clock
// budget doubles the cost for an outcome the operator cannot distinguish
// from waiting — the provider charged for the first attempt, and a second
// attempt is money spent to lose money slower. The failure names the knob
// that raises the deadline instead (issue #28). The per-request deadline
// comes from the role config, set at this call site — never inherited from an
// SDK.
func (r *Reviewer) completeWithRetry(ctx context.Context, unit string, req model.CompletionRequest, timeout time.Duration) (*model.CompletionResponse, error) {
	if req.SessionID == "" {
		req.SessionID = r.sessionID
	}
	for attempt := 0; ; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		callStart := time.Now()
		resp, err := r.o.Client.Complete(cctx, req)
		callDur := time.Since(callStart)
		cancel()
		r.recordCall(unit, attempt, callStart, callDur, req, resp, err)
		if err == nil {
			r.accumulateUsage(resp.Usage)
			return resp, nil
		}
		if errors.Is(err, model.ErrDeterministic) {
			return nil, err // terminal: no retry
		}
		if errors.Is(err, model.ErrRunaway) {
			// A runaway generation (the provider returned no review text at all:
			// the budget it was given went to reasoning) is not a transient
			// provider error, so it must NOT draw on the run-global transient
			// bucket: that bucket's contract is "the same request again", and
			// the same request again is what produced the runaway. It is not
			// terminal either -- measurement puts it at 2 attempts in 4 on one
			// identical request, so the premise behind ErrDeterministic does
			// not hold. Hand it back unretried for the per-file review caller
			// to recover once, with reasoning bounded.
			return nil, err
		}
		if errors.Is(err, model.ErrDeadline) {
			// completeWithRetry itself never retries a deadline: the first
			// attempt already burned its full time budget (and the provider's
			// tokens), so re-issuing inside this loop would pay twice for the
			// same wait with no bound. The per-file review caller MAY spend
			// its single fresh-budget deadline re-ask (issue #73) — the one
			// case where a slow-but-correct call deserves a second chance —
			// and stays terminal after that. Name the knob so the fix is one
			// line away (issue #28; truthful remedy strings for both the
			// derived and the explicit case, issue #59).
			r.logf("%s call exceeded its %s per-call deadline; not retried inside completeWithRetry — the review caller may spend its one fresh-budget deadline re-ask (issue #73). If calls legitimately need longer, set an explicit roles.%s.timeout in .github/cite.yml (the built-in %s deadline only derives from the output cap when no explicit timeout is set: %s, so RAISE roles.%s.max_output_tokens for a longer derived deadline — lowering it tightens the deadline)", unit, timeout, unit, unit, config.DeadlineFormula(fmt.Sprintf("roles.%s.max_output_tokens", unit)), unit)
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err() // run canceled or expired: not retried here
		}
		if !r.tryRetry(unit) {
			r.logf("%s call failed permanently after %d attempt(s), retries exhausted: %v", unit, attempt+1, err)
			return nil, err
		}
		wait := model.RetryDelay(err, attempt)
		r.logf("%s call failed (%v); retrying from run-global bucket in %s", unit, err, wait.Round(100*time.Millisecond))
		if err := retrySleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

type hasher struct {
	h interface {
		Write(p []byte) (int, error)
		Sum(b []byte) []byte
	}
}

func newHasher() *hasher { return &hasher{h: sha256.New()} }

func (w *hasher) write(s string) { _, _ = w.h.Write([]byte(s)) }
func (w *hasher) writeBytes(b []byte) {
	_, _ = w.h.Write(b)
	_, _ = w.h.Write([]byte{0})
}
func (w *hasher) hex() string { return hex.EncodeToString(w.h.Sum(nil)) }

// Run executes the review pass and returns the run record plus any
// run-level error (e.g. context cancellation). Partial results are present
// in the record even when an error is returned: a killed run still reports
// which files it read.
func (r *Reviewer) Run(ctx context.Context, in Inputs) (*model.RunRecord, error) {
	if r.o.Cfg == nil {
		return nil, errors.New("reviewer: Options.Cfg is required")
	}
	if r.o.Client == nil {
		return nil, errors.New("reviewer: Options.Client is required")
	}
	r.runCtx = ctx
	r.runStart = time.Now()
	r.sessionID = newSessionID()

	rec := &model.RunRecord{
		SchemaVersion: model.SchemaVersion,
		Model:         r.o.Client.ModelID(),
		Temperature:   pinnedTemperature,
		InputHash:     inputHash(&in),
		Samples:       1, // a green is one sample (§8)
	}
	// Name the provider and model up front: a run that dies mid-flight
	// (deadline expiry, provider outage) never reaches the end-of-run record
	// dump, and its failure logs must still say what they were talking to
	// (issue #28; PR elecnix/pi-agent-identity#45).
	if pd, ok := r.o.Client.(model.ProviderDescriber); ok {
		r.logf("provider=%s model=%s", pd.DescribeProvider(), r.o.Client.ModelID())
	} else {
		r.logf("model=%s", r.o.Client.ModelID())
	}
	// A pinned timeout tighter than the default is honoured, never
	// overridden — the operator gets one info line instead, so a pin
	// calibrated before the 15-minute defaults is at least visible in the CI
	// output of the run it makes stricter.
	for _, line := range r.o.Cfg.TimeoutAdvisories() {
		r.logf("info: %s", line)
	}
	if r.o.Instr != nil {
		rec.InstructionsUsed = r.o.Instr.Usage()
	}

	// Segment B is built once: byte-identical across every call in the run
	// (manifest + PR description + nonce + repo instructions).
	r.segB = r.contextSegment(&in)

	// Classify skips and split out deletions before any model call (§7):
	// generated files, lockfiles, vendored trees, minified output, binaries,
	// paths_ignore — each with its named reason. A skip is never a pass.
	var reviewable []scope.ManifestEntry
	for _, e := range in.Manifest {
		fo := model.FileOutcome{Path: e.Path, OldPath: e.OldPath, Status: e.Status}
		switch {
		case e.Status == "D":
			// A deleted file has no post-change artifact to review and no
			// post-change anchor: its content appears only as removed
			// lines, which can never be commented on (§7). It is recorded
			// as reviewed with zero findings so coverage arithmetic stays
			// exact without burning a model call on an empty envelope.
			fo.State = model.FileReviewed
			fo.Reviewed = true
			r.recordFile(rec, fo)
		default:
			if reason, ok := scope.SkipReason(e.Path, in.PostImage[e.Path], r.o.Cfg.PathsIgnore); ok {
				fo.State = model.FileSkipped
				fo.Reason = reason
				r.recordFile(rec, fo)
				continue
			}
			if in.PostImage[e.Path] == nil {
				fo.State = model.FileErrored
				fo.Reason = "missing_post_image"
				r.recordFile(rec, fo)
				continue
			}
			if in.Unchanged[e.Path] {
				fo.State = model.FileSkipped
				fo.Reason = scope.SkipReasonUnchanged
				r.recordFile(rec, fo)
				continue
			}
			reviewable = append(reviewable, e)
		}
	}

	// One cheap whole-diff triage call FIRST, serialized (§7). On failure
	// or unusable output, fall back to reviewing all files batched — which
	// is also the unflagged-file default, so fallback costs ordering only.
	flagged, usable := r.runTriage(ctx, &in)
	var flaggedEntries []scope.ManifestEntry
	for _, e := range reviewable {
		if flagged[e.Path] {
			flaggedEntries = append(flaggedEntries, e)
		}
	}
	if !usable {
		flaggedEntries = reviewable
	}

	// Above 40 flagged files Cite risk-ranks and reviews the top N by added
	// source lines, and says so in one line of the review body — never
	// silently (§7). Cut entries are recorded skipped(risk_rank_cutoff),
	// which is deliberately NOT an approved skip: they were not reviewed.
	if scope.ShouldRiskRank(flaggedEntries) {
		review, cut := scope.RankForReview(flaggedEntries, scope.RiskRankCutoff)
		for _, e := range cut {
			r.recordFile(rec, model.FileOutcome{
				Path: e.Path, OldPath: e.OldPath, Status: e.Status,
				State: model.FileSkipped, Reason: scope.SkipReasonRiskCutoff,
			})
		}
		rec.RiskRanked = true
		rec.RiskRankedNote = scope.RiskRankedNote(len(review), len(flaggedEntries))
		flaggedSet := map[string]bool{}
		for _, e := range review {
			flaggedSet[e.Path] = true
		}
		var ordered []scope.ManifestEntry
		for _, e := range review {
			ordered = append(ordered, e)
		}
		for _, e := range reviewable {
			if !flaggedSet[e.Path] && !flagged[e.Path] {
				ordered = append(ordered, e) // unflagged: safer-default batched review
			}
		}
		reviewable = ordered
	} else {
		// Flagged first (triage priority), then unflagged — both reviewed.
		// The unflagged check is flaggedSet (the flagged-priority set), not
		// flagged: on triage failure the fallback sets flaggedEntries =
		// reviewable while flagged stays nil, so testing flagged here would
		// append every file a second time and pay for every review twice.
		flaggedSet := map[string]bool{}
		for _, e := range flaggedEntries {
			flaggedSet[e.Path] = true
		}
		var ordered []scope.ManifestEntry
		for _, e := range flaggedEntries {
			ordered = append(ordered, e)
		}
		for _, e := range reviewable {
			if !flaggedSet[e.Path] {
				ordered = append(ordered, e) // unflagged: safer-default batched review
			}
		}
		reviewable = ordered
	}

	// Serialize the FIRST frontier call (§7: a cache entry becomes
	// available once the first response begins; fan out before that and
	// every concurrent request pays a cache write). We await its completion
	// before dispatching anyone else.
	var runErr error
	if len(reviewable) > 0 {
		first := reviewable[0]
		runErr = r.reviewFile(ctx, &in, rec, first)
		r.markFinalized(first.Path)

		// Proceed with the rest unless the RUN itself is dead. One dead
		// unit must not kill the run: reviewFile returns an error only on
		// cancellation.
		if runErr == nil || ctx.Err() == nil {
			rest := reviewable[1:]
			_, concurrency, _ := r.roleSettings(model.RoleReview, 0 /* review deadline derives from the output cap inside roleSettings (issue #28) */, config.DefaultReviewConcurrency, defaultReviewMaxTokens)
			for start := 0; start < len(rest) && runErr == nil; start += batchSize {
				end := start + batchSize
				if end > len(rest) {
					end = len(rest)
				}
				batch := rest[start:end]
				runErr = r.runBatch(ctx, &in, rec, batch, concurrency)
			}
		}
	}

	// Every manifest path reaches exactly one terminal state — no fourth
	// state and no absence (§7). Anything left un-finalized by cancellation
	// is recorded errored(canceled); the gate fails closed on errors.
	for _, e := range in.Manifest {
		r.finalizeDefault(rec, e, "canceled")
	}

	rec.Coverage = scope.ComputeCoverage(rec.Files, len(in.Manifest))
	rec.Usage = r.totalUsage()
	r.retryMu.Lock()
	rec.ReasksSpent = r.reasksSpent
	rec.EchoCorrections = r.echoCorrections
	r.retryMu.Unlock()
	r.callMu.Lock()
	rec.Calls = r.callLog
	r.callMu.Unlock()
	rec.CacheCeiling = model.CacheCeiling(rec.Calls)
	sort.SliceStable(rec.Files, func(i, j int) bool { return rec.Files[i].Path < rec.Files[j].Path })
	return rec, runErr
}

// runBatch processes one batched wave of ~6 files with the configured
// concurrency. A worker pool (not a launch-then-semaphore) keeps dispatch
// order FIFO: with concurrency 1 the wave order is exactly manifest order,
// which makes the triage-first shape observable. Batch barriers keep partial
// degradation local: a dead unit costs its own retry, not the run (§7).
func (r *Reviewer) runBatch(ctx context.Context, in *Inputs, rec *model.RunRecord, batch []scope.ManifestEntry, concurrency int) error {
	if concurrency < 1 {
		concurrency = 1
	}
	idx := make(chan int)
	var (
		mu      sync.Mutex
		firstEr error
	)
	var wg sync.WaitGroup
	workers := concurrency
	if workers > len(batch) {
		workers = len(batch)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				e := batch[i]
				err := r.reviewFile(ctx, in, rec, e)
				r.markFinalized(e.Path)
				if err != nil {
					mu.Lock()
					if firstEr == nil {
						firstEr = err
					}
					mu.Unlock()
				}
			}
		}()
	}
	for i := range batch {
		idx <- i
	}
	close(idx)
	wg.Wait()
	return firstEr
}

// segB is built once in Run: the per-run cached context segment.

// explicitReviewTimeout reports whether the configuration sets a literal
// roles.review.timeout. Issue #59: a remedy string that says "your
// configured deadline" when nobody configured one (it derived from the
// output-token cap) — or that recommends lowering the cap, which tightens
// a derived deadline — names a dial that does not move, in exactly the
// case the operator needs to move one. The configuration owns the parse;
// the reviewer does not read the timeout string a third time.
func explicitReviewTimeout(cfg *config.Config) bool {
	return cfg.RoleTimeoutExplicit(model.RoleReview)
}

// deadlineRemedy is the remedy sentence carried by a deadline-exceeded
// error. It must say which deadline tripped and name only levers that
// exist and move in the direction the remedy implies (issue #59). The
// derivation it quotes is rendered from config.ReviewTimeoutFormula, so the
// sentence cannot drift away from the constants that produce the deadline.
func deadlineRemedy(cfg *config.Config, timeout time.Duration) string {
	if explicitReviewTimeout(cfg) {
		return fmt.Sprintf("the call hit its configured %.0fs review deadline; raise roles.review.timeout in .github/cite.yml if calls legitimately need longer", timeout.Seconds())
	}
	// Derived: the cap RAISES the deadline; lowering it would tighten the
	// very deadline that tripped.
	return fmt.Sprintf("the call hit its %.0fs review deadline (derived, not configured: %s); set an explicit roles.review.timeout in .github/cite.yml for a deadline the cap cannot move, or RAISE the output-token cap if the model was legitimately still generating — lowering the cap tightens this deadline", timeout.Seconds(), config.ReviewTimeoutFormula())
}

func (r *Reviewer) reviewFile(ctx context.Context, in *Inputs, rec *model.RunRecord, e scope.ManifestEntry) error {
	if ctx.Err() != nil {
		r.recordFile(rec, model.FileOutcome{
			Path: e.Path, OldPath: e.OldPath, Status: e.Status,
			State: model.FileErrored, Reason: "canceled",
		})
		return ctx.Err()
	}

	fc, env := buildFileContext(e, in)
	if n := len(env.Related); n > 0 {
		total := 0
		for _, sn := range env.Related {
			total += len(sn.Lines)
		}
		r.logf("review of %s: %d related excerpt(s), %d line(s), from other files", e.Path, n, total)
	}
	timeout, _, maxTokens := r.roleSettings(model.RoleReview, 0 /* review deadline derives from the output cap inside roleSettings (issue #28) */, config.DefaultReviewConcurrency, defaultReviewMaxTokens)

	// Per-file payload: exactly one code artifact (§7). It is derived from
	// scope.BuildEnvelope output so the rendering lives in one place: the
	// envelope minus its manifest+pr_description prefix is precisely the
	// <file_under_review>/<removed_lines>/<prior_threads>/<related_code> sections. Those go AFTER the
	// cache-breakpoint marker; segment B (r.segB) carries the manifest,
	// the nonce-carrying PR description and the repo instructions and is
	// byte-identical for every call in this run.
	full := strings.TrimSuffix(scope.BuildEnvelope(in.Manifest, in.PRDescription, in.Nonce, env), "\n")
	prefix := strings.TrimSuffix(scope.BuildEnvelope(in.Manifest, in.PRDescription, in.Nonce, nil), "\n")
	payload := strings.TrimPrefix(full, prefix+"\n\n")

	req := model.CompletionRequest{
		System:            systemPrompt(), // segment A: stable across runs and repos
		User:              r.segB + cacheBreakpoint + payload,
		MaxOutputTokens:   maxTokens, // bounded by an output-token cap, never an inactivity timeout (§7)
		Temperature:       pinnedTemperature,
		RequireParameters: requireParameters(r.o.Cfg) || r.o.RequireParameters,
		ReasoningEffort:   r.o.ReasoningEffort,
	}
	r.applyStructuredOutput(&req, reviewResponseSchema(), toolNameFindings, toolFindingsDescription)
	var fr *model.FileReview
	var perr error
	// Issue #73: per-file budgets, separate from the run-global transient
	// bucket (which completeWithRetry still uses for provider-level errors).
	// parseRetries covers output-contract failures (blank body, syntax
	// garbage, schema violation); deadlineRetries covers exactly one fresh
	// re-issue of a call that exhausted its wall clock. spent counts both so
	// a terminal outcome can name the budget it burned.
	parseRetries := defaultPerFileParseRetries
	deadlineRetries := defaultPerFileDeadlineRetries
	runawayRetries := defaultPerFileRunawayRetries
	spent := 0
	// toolsMode carries a follow-up conversation: a rejected tool call is
	// answered with the call, the error and a request to call it properly.
	// response_format mode keeps its historical same-request re-ask.
	toolsMode := r.structuredOutputMode() == model.StructuredOutputTools
	var history []model.Message
	// boundNext is consumed by the very next call and never touches req, so
	// the recovery's reasoning allowance cannot ride along on a later re-ask
	// the operator never bounded.
	boundNext := false
	// recoveryBudget is resolved once and read by both the recovery call and
	// the log line that announces it. Computing it at each of those two sites
	// makes the forensics an operator reads a second, independent derivation
	// of what the provider was asked for, and the two can drift the moment
	// either expression changes. req.MaxOutputTokens is fixed when req is
	// built and is never reassigned in this loop, so resolving the budget
	// before the loop yields the same value the loop would reach on every
	// iteration, including the first.
	recoveryBudget := runawayRecoveryBudget(req.MaxOutputTokens)
	for {
		req.History = history
		call := req
		if boundNext {
			call.ReasoningEffort = recoveryReasoningEffort
			call.MaxOutputTokens = recoveryBudget
		}
		boundNext = false
		resp, err := r.completeWithRetry(ctx, unitReview, call, timeout)
		boundNext = false
		if err != nil {
			if errors.Is(err, model.ErrRunaway) && !reasoningPinnedByOperator(req.ReasoningEffort) && runawayRetries > 0 {
				// The model never stopped: it spent the whole output
				// budget thinking and returned no answer. There is no
				// finding to lose and no answer to be deterministic
				// about, so this is recoverable where a capacity overflow
				// is not. One attempt from this file's own budget, never
				// the run-global one, so one pathological file cannot
				// starve coverage for the rest.
				//
				// The retry carries an explicit reasoning allowance and a
				// smaller output budget, because those are the only two
				// things that make it a different request from the one that
				// just failed. Reasoning alone was not enough: measured, a
				// runaway spends the budget it is given, so re-sending the
				// operator's own cap reproduced the failure at full size.
				// Both are applied to that one call through boundNext and
				// never to req itself, so no later re-ask in this loop
				// inherits a limit the operator never set.
				runawayRetries--
				spent++
				r.noteReask()
				boundNext = true
				// The clause has to match what the call actually does. A role
				// pinned at or below the bound keeps its own cap, so there is
				// no cut, and "cut from 4096 to 4096 tokens" would be a
				// forensics line describing a change that did not happen.
				budget := fmt.Sprintf("the output budget held at %d tokens", recoveryBudget)
				if recoveryBudget < req.MaxOutputTokens {
					budget = fmt.Sprintf("the output budget cut from %d to %d tokens",
						req.MaxOutputTokens, recoveryBudget)
				}
				r.logf("review of %s: the model never stopped (it spent the output budget thinking and wrote no answer); re-asking once with reasoning bounded at %q and %s, %d left, because handing the model the same budget again would only produce a larger runaway",
					e.Path, recoveryReasoningEffort, budget, runawayRetries)
				continue
			}
			if errors.Is(err, model.ErrDeadline) && deadlineRetries > 0 {
				// Issue #73: one fresh-budget re-ask for a deadline expiry —
				// the measured CI shape where a slow-but-correct call (a
				// docs-only diff lost README.md this way) died terminal on
				// its first derived deadline. completeWithRetry hands back a
				// full fresh timeout per attempt. After this one re-ask the
				// file is terminal: the remedy below names the knob.
				deadlineRetries--
				spent++
				r.noteReask()
				r.logf("review of %s exceeded its %s deadline; re-asking from the fresh per-file deadline budget, %d left (issue #73)", e.Path, timeout, deadlineRetries)
				continue
			}
			reason := "model_error"
			if errors.Is(err, model.ErrRunaway) {
				// No recovery was spent, because a recovery is only worth a
				// call when it bounds reasoning and an explicit operator
				// reasoning_effort is never overridden. Name the knob the
				// operator actually holds, and keep pointing away from the
				// output cap, since the cap was never the constraint.
				reason = "runaway_generation"
				remedy := "this is a model that will not stop, not an output cap that is too small, so raising roles.review.max_output_tokens makes the runaway larger rather than smaller"
				if reasoningPinnedByOperator(req.ReasoningEffort) {
					remedy = fmt.Sprintf("your reasoning_effort=%q was already in force and Cite does not override it, so the only lever left is a reasoning_effort that lets the model answer sooner", req.ReasoningEffort)
				} else if runawayRetries == 0 {
					remedy = "the bounded recovery also returned no answer, so a reasoning_effort that lets this model terminate is the lever left"
				}
				err = fmt.Errorf("%w: the model returned no review text; the output budget it was given went to reasoning (%v)", err, remedy)
			} else if errors.Is(err, model.ErrDeterministic) {
				reason = "deterministic_failure"
			} else if ctx.Err() != nil {
				reason = "canceled"
			} else if errors.Is(err, model.ErrDeadline) {
				reason = "deadline_exceeded"
				// Name the knob, not just the symptom (issue #28), and be
				// truthful about WHICH deadline tripped (issue #59): an
				// explicit roles.review.timeout is what the operator
				// configured, and the token cap drives nothing for it; a
				// derived deadline is nobody's configured value and GROWS
				// with the cap (60s + tokens/128), so "lower the cap"
				// would tighten the very deadline that tripped.
				err = fmt.Errorf("%w: %s", err, deadlineRemedy(r.o.Cfg, timeout))
			}
			r.logf("review of %s ended in error: %v", e.Path, err)
			r.recordFile(rec, model.FileOutcome{
				Path: e.Path, OldPath: e.OldPath, Status: e.Status,
				State: model.FileErrored, Reason: reason, Reasks: spent,
				Detail: errDetail(err),
			})
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil // one dead unit must not kill the run (partial results §7)
		}

		fr, perr = model.ParseFileReview([]byte(resp.Text))
		syntaxErr := perr != nil && errors.Is(perr, model.ErrSyntax)
		blankBody := strings.TrimSpace(resp.Text) == ""
		// Opt-in wire capture: the bytes this response was rejected for,
		// next to the request that asked for them. It is a passive observer.
		// The outcome, the re-ask below and the budget that bounds it are
		// all decided without it, and with the capture off this is a nil
		// check. A blank body arrives here as a syntax error, so it is
		// covered with the rest.
		if perr != nil {
			resp.MarkRejected(perr)
		}
		// Issue #59: a schema-level failure (wrong schema_version, unknown
		// outcome, an anchor out of range) is also a mechanical failure of
		// the output format, not a confident wrong answer about the code.
		// The §8 never-re-quote rule is about re-asking the model to re-quote
		// inside a validated finding — a complete fresh re-request faces
		// the full validation pipeline and cannot launder a bad claim
		// through a matching quote. These failures carry no findings for
		// the file under review, so a bounded re-ask is taken before going
		// terminal.
		//
		// Deterministic echo guard (issue #73): the reviewer already knows
		// the path it is reviewing. The payload contained exactly one file,
		// so a schema-valid response naming any other path (the measured
		// flakiness: "unknown", "", "README.md") is a labeling error, not
		// a review of something else — relabel it in code WITHOUT a model
		// round-trip. This is not repair of the review's content: findings
		// still face the full validation pipeline against the real
		// post-image, so a response that hallucinated content for a
		// different file drops every finding it carried.
		if perr == nil && fr != nil && fr.Path != e.Path {
			r.noteEchoCorrection()
			r.logf("review of %s: response echoed path %q; relabeled by the echo guard without spending a re-ask (issue #73)", e.Path, fr.Path)
			resp.NoteCapture(fmt.Sprintf("echoed path %q, relabeled by the echo guard and used (issue #73)", fr.Path))
			fr.Path = e.Path
		}
		if perr == nil && fr != nil && fr.Path == e.Path {
			break
		}
		// A blank body is transient provider garbage, a syntax error is a
		// mechanical formatting artifact (single-quoted keys, truncated
		// output), and a schema error is the model breaking its own
		// output contract: none carries a validated finding, so a re-ask
		// invites nothing back (§8's grounding concern does not reach
		// here). Each draws from the file's OWN parse budget (issue #73),
		// never the run-global bucket — one pathological file cannot
		// starve coverage for the rest — and with the per-file budget
		// exhausted the failure is terminal as parse_failure, naming the
		// budget spent. (A deadline expiry draws from its own separate
		// fresh budget above, not from this one.)
		if parseRetries <= 0 {
			break
		}
		parseRetries--
		spent++
		r.noteReask()
		kind := "was empty"
		if !blankBody {
			if syntaxErr {
				kind = "failed strict JSON decode"
			} else if perr != nil {
				kind = "violated the review schema"
			} else {
				kind = fmt.Sprintf("echoed path %q", fr.Path)
			}
		}
		r.logf("review of %s response %s (%v); re-asking from the per-file budget, %d left (issue #73)", e.Path, kind, perr, parseRetries)
		if toolsMode {
			history = append(history, toolFollowUp(resp, perr, kind)...)
		}
	}

	if perr != nil {
		// Terminal once the per-file budget is exhausted: this unit ends
		// errored (parse_failure) with the budget spent recorded, coverage
		// stays incomplete, the gate fails closed — a re-ask beyond the
		// bound would convert a bounded cost into an unbounded one
		// (issue #59, sized per issue #73).
		detail := fmt.Sprintf("parse failure after %d re-ask(s): %v", spent, perr)
		r.logf("review of %s unusable: %s", e.Path, detail)
		r.recordFile(rec, model.FileOutcome{
			Path: e.Path, OldPath: e.OldPath, Status: e.Status,
			State: model.FileErrored, Reason: "parse_failure", Reasks: spent,
		})
		return nil
	}

	findings, drops := r.validateFindings(fc, fr)
	r.recordDrops(rec, drops)
	r.recordFindings(rec, findings)
	r.recordFile(rec, model.FileOutcome{
		Path: e.Path, OldPath: e.OldPath, Status: e.Status,
		State:    model.FileReviewed,
		Reviewed: true,
		Findings: len(findings),
	})
	return nil
}

func (r *Reviewer) recordFile(rec *model.RunRecord, fo model.FileOutcome) {
	r.filesMu.Lock()
	defer r.filesMu.Unlock()
	rec.Files = append(rec.Files, fo)
	if fo.State != "" {
		r.finalized[fo.Path] = true
	}
}

func (r *Reviewer) markFinalized(path string) {
	r.filesMu.Lock()
	defer r.filesMu.Unlock()
	r.finalized[path] = true
}

// finalizeDefault gives any manifest path without a terminal state an
// errored one, preserving the §7 invariant when a run dies mid-flight.
func (r *Reviewer) finalizeDefault(rec *model.RunRecord, e scope.ManifestEntry, reason string) {
	r.filesMu.Lock()
	defer r.filesMu.Unlock()
	if r.finalized[e.Path] {
		return
	}
	r.finalized[e.Path] = true
	rec.Files = append(rec.Files, model.FileOutcome{
		Path: e.Path, OldPath: e.OldPath, Status: e.Status,
		State: model.FileErrored, Reason: reason,
	})
}

func (r *Reviewer) recordFindings(rec *model.RunRecord, fs []model.ValidatedFinding) {
	r.filesMu.Lock()
	defer r.filesMu.Unlock()
	rec.Findings = append(rec.Findings, fs...)
}

func (r *Reviewer) recordDrops(rec *model.RunRecord, ds []model.DropEntry) {
	r.filesMu.Lock()
	defer r.filesMu.Unlock()
	rec.Drops = append(rec.Drops, ds...)
}

// errDetailMax bounds FileOutcome.Detail: it reaches the check summary.
const errDetailMax = 240

// errDetail is the first line of err, sanitised and bounded, for the run
// record and the gate's reason.
func errDetail(err error) string {
	if err == nil {
		return ""
	}
	line, _, _ := strings.Cut(err.Error(), "\n")
	line = model.SanitizeText(strings.TrimSpace(line))
	if r := []rune(line); len(r) > errDetailMax {
		line = string(r[:errDetailMax]) + "…"
	}
	return line
}

// retrySleep waits d or until ctx ends. A variable so tests can skip waits.
var retrySleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
