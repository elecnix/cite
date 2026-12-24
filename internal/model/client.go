// Package model — LLM client abstraction (§6).
//
// Providers declare capability; credentials are expressions rather than
// values; a model entry has exactly one required field. Every call carries an
// explicit per-request deadline set at the call site, in our code, never
// inherited from an SDK (§7). The API key is an HTTP header, never in a
// prompt, a log, an artifact, an error string, or the output (§12, I4).
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// APIStyle enumerates the supported wire protocols.
type APIStyle string

const (
	APIOpenAICompletions APIStyle = "openai-completions"
	APIOpenAIResponses   APIStyle = "openai-responses"
	APIAnthropicMessages APIStyle = "anthropic-messages"
)

// ErrDeterministic is returned for deterministic failures, which are terminal:
// a truncated response truncates identically on retry (§7).
//
// What belongs here is a request the same endpoint will answer the same way
// twice: a retired model, a rejected parameter, a missing key, an output cap,
// and a 200 that carries a provider error envelope instead of a completion.
// What does NOT belong here is a 200 whose body is not a completion at all —
// an HTML interstitial, an empty body, a truncated document. That one is a
// blip, measured as three clean runs in a row on the same commit, model and
// endpoint after one such body kept a pull request red for a month; it is
// typed as a transient provider failure instead so the retry and failover
// machinery can answer it.
var ErrDeterministic = errors.New("deterministic failure")

// ErrOutputTruncated is the deterministic failure of an answer that was being
// written when the output cap cut it. It is terminal at the cap the caller is
// allowed, and only a caller that asked for less than that can do better.
var ErrOutputTruncated = fmt.Errorf("%w: output truncated at token cap (finish_reason=length)", ErrDeterministic)

// ErrRunaway is returned when the provider produced NO answer at all: content
// came back empty beside a reasoning trace, so the budget it was given went into
// reasoning rather than into a review (RunawayGeneration is the test).
//
// The missing answer is the load-bearing half, and for this provider it is the
// only half that discriminates. Reasoning tokens are billed against max_tokens
// here, so "the cap was spent" describes a runaway and a capacity overflow
// equally -- the overflow comes back with content, cut off, and a bigger cap
// holds it. A cap comparison on its own cannot tell the two apart, which is how
// a measured runaway once read as an overflow and lost its file. The cap
// comparison survives only as the fallback for a provider that itemises no
// reasoning of its own yet reports the whole budget consumed.
//
// It is deliberately NOT ErrDeterministic. The terminal class rests on "a
// truncated response truncates identically on retry", and measurement refutes
// that premise for this shape. Against deepseek/deepseek-v4-flash-0731, one
// identical request at one identical 12288 cap and temperature 0 exhausted the
// whole budget in reasoning on two attempts out of four and terminated cleanly
// on the other two. Nothing about the request made the failure repeat, so
// treating it as deterministic turned a recoverable miss into a
// COULD_NOT_EVALUATE for the entire run.
var ErrRunaway = errors.New("runaway generation")

// ErrDeadline is a per-request deadline expiry. Errors wrapping it name the
// per-call deadline VALUE, so a failure log says what timeout actually
// applied — a bare "deadline exceeded" gives an operator nothing to compare
// against roles.<role>.timeout (issue #28).
var ErrDeadline = errors.New("request deadline exceeded")

// ProviderDescriber is an optional Client capability: it names the provider
// endpoint the client talks to, so a run can log which provider and model it
// used — including runs that die before the record is printed.
type ProviderDescriber interface {
	DescribeProvider() string
}

// CredentialExpr is a credential *expression*, never a value: a literal, a
// $VAR / ${VAR} environment reference, or a !shell-command (§6).
type CredentialExpr string

// Resolve evaluates the expression. The resolved value is returned once and
// must only be used as a header.
func (c CredentialExpr) Resolve() (string, error) {
	s := string(c)
	switch {
	case s == "":
		return "", fmt.Errorf("empty credential expression")
	case strings.HasPrefix(s, "!"):
		out, err := exec.Command("sh", "-c", s[1:]).Output()
		if err != nil {
			return "", fmt.Errorf("credential command failed")
		}
		return strings.TrimSpace(string(out)), nil
	case strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}"):
		v, ok := os.LookupEnv(s[2 : len(s)-1])
		if !ok {
			return "", fmt.Errorf("credential variable %s not set", s[2:len(s)-1])
		}
		return v, nil
	case strings.HasPrefix(s, "$"):
		v, ok := os.LookupEnv(s[1:])
		if !ok {
			return "", fmt.Errorf("credential variable %s not set", s[1:])
		}
		return v, nil
	default:
		return s, nil
	}
}

// ModelEntry has exactly one required field: ID. Everything else is defaulted.
type ModelEntry struct {
	ID            string `json:"id"` // the only required field
	ContextWindow int    `json:"context_window,omitempty"`
	MaxTokens     int    `json:"max_tokens,omitempty"`
	Cost          *Cost  `json:"cost,omitempty"`
}

// Cost is first-class configuration with per-million rates, so cost reporting
// works for a model Cite has never heard of.
type Cost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read,omitempty"`
	CacheWrite float64 `json:"cache_write,omitempty"`
}

// Provider declares capability: a base URL, a wire protocol, a credential
// expression and its models.
type Provider struct {
	Name    string            `json:"-"`
	BaseURL string            `json:"base_url"`
	API     APIStyle          `json:"api"`
	APIKey  CredentialExpr    `json:"api_key,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Models  []ModelEntry      `json:"models,omitempty"`
}

// Role names the roles a reviewer needs (§6): review, triage and assemble,
// and the context pass that reads the pull request description.
type Role string

const (
	RoleReview   Role = "review"
	RoleTriage   Role = "triage"
	RoleAssemble Role = "assemble"
	// RoleContext is the pull-request context pass: one call that reads the
	// description and never the diff.
	RoleContext Role = "context"
)

// RoleConfig carries per-role settings, because a slow local model and a fast
// hosted one cannot share one number.
type RoleConfig struct {
	Model           string        `json:"model"`
	Timeout         time.Duration `json:"-"`
	TimeoutStr      string        `json:"timeout,omitempty"`
	MaxOutputTokens int           `json:"max_output_tokens,omitempty"`
	Concurrency     int           `json:"concurrency,omitempty"`
}

// StructuredOutputMode selects how Cite asks a provider for schema-shaped
// JSON. It is wired from the GitHub Action's `structured_output` input.
type StructuredOutputMode string

const (
	// StructuredOutputResponseFormat is the default: the OpenAI-compatible
	// response_format: {type: json_schema} field, which the provider must
	// enforce. OpenAI and OpenRouter honour it.
	StructuredOutputResponseFormat StructuredOutputMode = "response_format"
	// StructuredOutputTools offers one function tool whose parameters are the
	// response schema and forces the model to call it. Providers that ignore
	// response_format — Ollama Cloud does so silently — still return the
	// arguments as a tool call, which Cite decodes as the response.
	StructuredOutputTools StructuredOutputMode = "tools"
)

// ParseStructuredOutputMode validates a configured mode. Empty means the
// default, so an unset action input keeps the historical behaviour.
func ParseStructuredOutputMode(s string) (StructuredOutputMode, error) {
	switch s {
	case "", string(StructuredOutputResponseFormat):
		return StructuredOutputResponseFormat, nil
	case string(StructuredOutputTools):
		return StructuredOutputTools, nil
	default:
		return "", fmt.Errorf("structured output mode %q: want %q or %q",
			s, StructuredOutputResponseFormat, StructuredOutputTools)
	}
}

// ToolCall is one function call a model made.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Message is one turn of a follow-up conversation the caller supplies after a
// failed structured-output attempt. Role is "assistant", "tool" or "user".
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolDef is one function tool offered to the model.
type ToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// NewToolDef builds a function tool whose parameters are the response schema.
func NewToolDef(name, description string, schema json.RawMessage) ToolDef {
	t := ToolDef{Type: "function"}
	t.Function.Name = name
	t.Function.Description = description
	t.Function.Parameters = schema
	return t
}

// CompletionRequest is the provider-neutral call. Temperature is pinned; a
// seed is passed where the provider honours one (§8: a green is one sample).
type CompletionRequest struct {
	System          string
	User            string
	MaxOutputTokens int
	Temperature     float64
	Seed            *int64
	// ResponseSchema, when set, requests provider-enforced structured output
	// rather than JSON-in-prose plus a validator.
	ResponseSchema json.RawMessage

	// Tools, when set, offers function tools, and ToolChoice forces one of
	// them. The tools mode uses these instead of ResponseSchema; a provider
	// that ignores response_format still returns the arguments as a tool call.
	Tools      []ToolDef
	ToolChoice any

	// History, when set, appends turns after the user message. The reviewer
	// uses it to follow up a rejected tool call with the conversation so far
	// (the assistant's call, a tool result naming the error, and a user turn
	// asking for a proper call) instead of repeating the prompt blind.
	History []Message

	// ReasoningEffort, when non-empty, is sent as the request's
	// reasoning_effort field. Ollama counts reasoning tokens against
	// max_tokens, so a heavy reasoner can spend the entire output budget
	// thinking and never answer; "none" suppresses that. Providers that do
	// not know the field see it only when an operator sets it.
	ReasoningEffort string

	// RequireParameters adds a top-level "provider": {"require_parameters":
	// true} to the chat completion request. Routers such as OpenRouter then
	// only pick endpoints that support every request parameter (structured
	// outputs here); when none does, the call fails with a routing error
	// instead of the endpoint silently dropping response_format and returning
	// an empty body.
	RequireParameters bool

	// SessionID, when set, is sent as the x-session-id header. OpenRouter
	// uses it as the sticky-routing key, so every call of one run reaches
	// the same upstream provider and reads the same prompt cache.
	SessionID string
}

// Usage records token counters, including cache behaviour, which CI asserts on
// because caching failure is silent (§7). CostUSD is what the provider billed
// for the call, when the provider reports it (OpenRouter's usage.cost).
// CostReported tells a billed $0, such as a free model, apart from a provider
// that reports no cost at all.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	// ReasoningTokens are the part of OutputTokens the provider spent
	// thinking rather than answering. A provider that bills reasoning
	// against max_tokens spends this out of the SAME budget Cite sizes from
	// the answer's worst case, so a large ReasoningTokens alongside an empty
	// answer is a runaway generation, not a too-small cap.
	//
	// Zero here means UNREPORTED as often as it means none. A provider that
	// omits completion_tokens_details leaves this at 0 while the response
	// still carries the trace in the message body, and the two are not the
	// same thing: runaway is decided from the reasoning itself
	// (RunawayGeneration), never from this number being non-zero, precisely
	// because a missing details object cannot be told from a real zero.
	// Nothing is estimated into this field; a character count is not a token
	// count, and an invented number would reach CI's usage assertions and
	// the operator string as if the provider had said it.
	ReasoningTokens int     `json:"reasoning_tokens,omitempty"`
	CostUSD         float64 `json:"cost_usd,omitempty"`
	CostReported    bool    `json:"cost_reported,omitempty"`
}

// chatCompletionsUsage is the usage object of a /chat/completions response.
// Its key names differ from Usage's: decoding the wire object straight into
// Usage silently read 0 tokens on every call (issue #103). Cost is the USD
// amount a billing gateway such as OpenRouter charged for the call.
type chatCompletionsUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	Cost *float64 `json:"cost"`
}

// toUsage maps the chat-completions key names onto the provider-neutral
// counters.
func (w chatCompletionsUsage) toUsage() Usage {
	u := Usage{
		InputTokens:  w.PromptTokens,
		OutputTokens: w.CompletionTokens,
	}
	if w.Cost != nil {
		u.CostUSD = *w.Cost
		u.CostReported = true
	}
	if d := w.PromptTokensDetails; d != nil {
		u.CacheReadTokens = d.CachedTokens
		u.CacheWriteTokens = d.CacheWriteTokens
	}
	if d := w.CompletionTokensDetails; d != nil {
		u.ReasoningTokens = d.ReasoningTokens
	}
	return u
}

// RunawayGeneration reports whether a finish_reason=length response is a
// runaway generation rather than a capacity overflow.
//
// The two are told apart by what the provider actually returned, not by
// comparing sizes. A capacity overflow means the answer was too big for the
// cap: content came back and was cut off, and a bigger cap holds it. A runaway
// means the cap was never the constraint: the whole budget was spent and no
// answer was emitted, so there is nothing a bigger cap could hold either.
// Measured at two caps on one request, content arrived null with
// completion_tokens == max_tokens both times, and raising the cap from 12288
// to 24576 grew the runaway from 96 KB to 186 KB rather than producing an
// answer.
//
// answer is the usable answer -- the forced tool call's arguments in tools
// mode, otherwise the content. reasoning is the reasoning trace the response
// carries. maxTokens is the request Cite made and is only consulted when the
// response carries no reasoning at all. A response carrying a tool call never
// reaches here: the caller treats it as an answer being truncated.
//
// The empty-answer test is load-bearing on its own. The reasoning test is the
// one that decides the measured case, and it exists because the cap
// comparison cannot: a provider is free to stop below the max_tokens Cite
// asked for, and then OutputTokens >= maxTokens is false no matter how the
// generation went. Measured, the provider stopped at exactly 65536 while Cite
// requested 131072, so every genuine runaway came back as a capacity
// overflow and the file was lost. Reasoning presence does not depend on any
// number Cite chose: it is in the response, and an empty answer next to a
// reasoning trace is the shape of a model that spent its whole generation
// thinking and never answered.
//
// The full-budget test is kept, not replaced. It still catches a provider
// that itemises no reasoning at all yet reports the whole cap spent, which is
// the same shape by another route. It is deliberately NOT the primary signal,
// so a provider that reports no usage and no reasoning reads neither way and
// stays the terminal overflow it was.
//
// A "dominance" threshold on the reasoning fraction was considered and
// rejected on its own numbers: the measured trace is 173631 characters for
// 65536 output tokens, which is about 0.66 of the budget at the usual
// four-characters-per-token, so any dominance threshold tight enough to be
// meaningful rejects the exact response this fix exists for.
//
// A tool call the cap cut in half is an answer being truncated, not a
// runaway, so a response carrying one never reaches this predicate; the
// caller checks for it first. Reasoning presence is a model property, not a
// runaway property: a gateway that puts the whole answer in the reasoning
// field and reports empty content will be re-asked twice and then reported as
// runaway_generation. That is a bounded, non-terminal cost, and it was the
// terminal overflow before.
//
// A provider that refuses or filters a request also returns an empty answer,
// and the caller cannot tell that case from a runaway without a second signal.
// The cost of guessing wrong is bounded and stated here so the choice is
// visible rather than implicit: two extra calls from the file's own budget,
// followed by the same fail-closed outcome either way. Note also that the only
// caller runs inside its finish_reason == "length" branch, and a refusal
// normally ends with finish_reason == "stop" instead, which never reaches here
// at all.
func RunawayGeneration(answer, reasoning string, usage Usage, maxTokens int) bool {
	if strings.TrimSpace(answer) != "" {
		return false
	}
	if strings.TrimSpace(reasoning) != "" {
		return true
	}
	return maxTokens > 0 && usage.OutputTokens >= maxTokens
}

// CacheHitRate is the fraction of prompt tokens served from provider cache.
// Cached tokens are reported as part of prompt tokens, so the denominator is
// InputTokens. Zero input means nothing was measured and the rate is zero —
// never NaN.
func (u Usage) CacheHitRate() float64 {
	if u.InputTokens <= 0 {
		return 0
	}
	return float64(u.CacheReadTokens) / float64(u.InputTokens)
}

// ReportedTokens reports whether the provider reported any token at all.
//
// It counts every counter the cost formula prices — input, output, cache
// read and cache write — because "did this run consume tokens" and "what
// does this run cost" are the same question asked about the same set of
// counters. A run whose only tokens were a cache write still consumed
// tokens, and it is billed for them: a gateway that remaps a native
// cache-creation counter onto the OpenAI shape reports a prompt of zero
// alongside the cache write it was charged for.
//
// The two lists are deliberately one method rather than two. A guard that
// names two of the four priced counters and a formula that prices four
// drift apart the moment a counter is added, and the drift is silent: the
// run reports a price for tokens nobody counted.
func (u Usage) ReportedTokens() bool {
	return u.InputTokens > 0 || u.OutputTokens > 0 ||
		u.CacheReadTokens > 0 || u.CacheWriteTokens > 0
}

// CompletionResponse carries the text and the counters.
type CompletionResponse struct {
	Text         string
	Usage        Usage
	FinishReason string
	Model        string
	// ToolCalls are the function calls the model made, when it made any. In
	// tools mode Text carries the arguments of the matching call, so callers
	// that only decode Text need no change; the raw calls let a caller quote
	// the rejected one back in a follow-up.
	ToolCalls []ToolCall
	// Reasoning is the reasoning trace the provider returned, when it returns
	// one. It is empty for a provider that does not report reasoning at all,
	// and that absence is exactly why it is carried here separately from
	// Usage.ReasoningTokens: a provider can send 173 KB of reasoning while
	// omitting completion_tokens_details entirely, which leaves the token
	// counter at 0 and used to make the trace invisible to every line of
	// Cite but the raw capture.
	Reasoning string
	// Provider is the upstream provider a router reported serving the call
	// (OpenRouter's top-level "provider" field); empty when not reported.
	Provider string

	// capture and captureCall reach the opt-in wire capture (capture.go),
	// which is the only writer. They are nil when the operator did not ask
	// for a capture, which is every default run.
	capture     *Capture
	captureCall *CaptureCall
}

// Client sends one provider-neutral completion. Implementations must map
// provider errors to typed codes before rendering — never verbatim provider
// text, which can carry an echoed header (§12, I4).
type Client interface {
	Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error)
	ModelID() string
}

// OpenAICompatClient speaks the openai-completions wire protocol against any
// base URL. It makes no runtime network call except to the model endpoint
// (§12, I8).
type OpenAICompatClient struct {
	BaseURL      string // e.g. https://api.openai.com/v1
	APIKey       string // header value only; never logged
	ExtraHeaders map[string]string
	Model        string
	HTTP         *http.Client
	// ambient marks a client whose key is the job's own GITHUB_TOKEN rather
	// than a configured MODEL_API_KEY. It changes what a 401 means: the
	// permission is missing, not the secret, so the hint has to follow which
	// credential was actually sent rather than which endpoint was chosen.
	ambient bool
}

// githubModelsBase is the one endpoint the ambient GITHUB_TOKEN authenticates.
const githubModelsBase = "https://models.github.ai/inference"

// Endpoint is where a run sends its model calls, already resolved by the
// caller from its flags, its environment variables and its configuration files.
// An empty field means the operator named nothing, which is what makes the
// inference below the documented default rather than a second source of truth.
type Endpoint struct {
	APIKey  string
	BaseURL string
	ModelID string
}

// Diagnostics is the process's debug surface, resolved by the caller like
// Endpoint: a debug dump and a truncated-response path are operator settings and
// reach here already decided, never read again from the environment here.
type Diagnostics struct {
	Debug        bool
	TruncatedOut string
}

var (
	diagMu      sync.Mutex
	diagnostics Diagnostics
)

// SetDiagnostics installs the process's debug surface.
func SetDiagnostics(d Diagnostics) {
	diagMu.Lock()
	defer diagMu.Unlock()
	diagnostics = d
}

func currentDiagnostics() Diagnostics {
	diagMu.Lock()
	defer diagMu.Unlock()
	return diagnostics
}

// NewOpenAICompatClient builds the client for ep, inferring the endpoint when
// the operator named none: the provider is inferred from which key is present
// (§1).
//
// GitHub Models zero-secret path (§1, "A first run without a key"): when
// MODEL_API_KEY is unset but the ambient GITHUB_TOKEN is present, inference
// runs on https://models.github.ai/inference with the job's own token and the
// default model id openai/gpt-4o-mini. That path needs the `models: read`
// permission, is rate-limited, and exists only so the first review happens
// before the user has configured anything; bring-your-own-key via
// MODEL_API_KEY remains the serious path.
func NewOpenAICompatClient(ep Endpoint) (*OpenAICompatClient, error) {
	if k := ep.APIKey; k != "" {
		base := ep.BaseURL
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		model := ep.ModelID
		if model == "" {
			model = "gpt-5-mini"
		}
		return &OpenAICompatClient{BaseURL: strings.TrimSuffix(base, "/"), APIKey: k, Model: model}, nil
	}
	// A configured endpoint is never redirected to GitHub Models, and it is
	// never discarded either: it is the endpoint the operator asked for. The
	// ambient GITHUB_TOKEN authenticates GitHub Models and nothing else, so it
	// is attached to that endpoint alone; every other host gets whatever
	// MODEL_API_KEY holds, including nothing at all, which is what a server
	// needing no key asks for. Redirecting instead sent the job token to a
	// third-party host and requested a model that host does not serve, which
	// surfaced as an opaque provider error rather than as the misconfiguration
	// it was.
	if base := strings.TrimSuffix(ep.BaseURL, "/"); base != "" {
		// The branch above returns whenever MODEL_API_KEY is set, so a key read
		// here is always empty: what is left to decide is which credential this
		// endpoint takes, and only GitHub Models takes the ambient token.
		model := ep.ModelID
		key := ""
		ambient := false
		if base == githubModelsBase {
			key = os.Getenv("GITHUB_TOKEN")
			ambient = key != ""
			if model == "" {
				model = "openai/gpt-4o-mini"
			}
		} else if model == "" {
			model = "gpt-5-mini"
		}
		return &OpenAICompatClient{BaseURL: base, APIKey: key, Model: model, ambient: ambient}, nil
	}
	// Zero-secret first run: nothing is configured, so GitHub's models
	// endpoint is inferred from the ambient token.
	if k := os.Getenv("GITHUB_TOKEN"); k != "" {
		model := ep.ModelID
		if model == "" {
			model = "openai/gpt-4o-mini"
		}
		return &OpenAICompatClient{BaseURL: githubModelsBase, APIKey: k, Model: model, ambient: true}, nil
	}
	return nil, fmt.Errorf("no model key found: set MODEL_API_KEY, or grant the workflow `models: read` so the ambient GITHUB_TOKEN can be used with GitHub Models (the provider is inferred from which key is present)")
}

func (c *OpenAICompatClient) ModelID() string { return c.Model }

// DescribeProvider names the endpoint this client targets (ProviderDescriber).
func (c *OpenAICompatClient) DescribeProvider() string { return c.BaseURL }

// authHint explains a 401 or 403 from the model endpoint. The two ways to
// reach it need different fixes: a client with no key at all is the missing
// secret (the Dependabot case, where Actions secrets are not readable), while
// the ambient token talking to GitHub Models is the permission case. Neither
// message helps the other, and a client holding a token for another endpoint
// has no configuration advice worth printing.
func authHint(c *OpenAICompatClient) string {
	switch {
	case c.APIKey == "" && c.BaseURL == githubModelsBase:
		// Pointed at GitHub Models with nothing to authenticate with: either
		// permission unlocks the ambient token, or a key replaces it.
		return "no credential reached GitHub Models: grant the workflow `models: read` so the ambient GITHUB_TOKEN can be used, or set MODEL_API_KEY"
	case c.APIKey == "":
		return "MODEL_API_KEY is empty; a run triggered by Dependabot cannot read Actions secrets, so the key must also exist in the Dependabot secret store"
	case c.ambient:
		return "the ambient GITHUB_TOKEN was rejected by GitHub Models; the zero-secret first run needs `models: read` on the workflow"
	}
	return ""
}

// bodyShape describes a response body that failed to decode without quoting
// any of it. The package doc is absolute that the key is never in an error
// string (§12, I4), and a gateway that reflects the request's Authorization
// header into its own page is exactly how it would get there, so no amount of
// pattern-matching on provider text — and not even one character of it — is a
// guarantee worth relying on. The body itself stays recoverable through the
// existing CITE_DEBUG capture.
func bodyShape(raw []byte) string {
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	switch {
	case len(trimmed) == 0:
		return "an empty body"
	case trimmed[0] == '<':
		return "an HTML page rather than an OpenAI completion"
	case trimmed[0] == '{' || trimmed[0] == '[':
		return "a JSON document that does not decode as an OpenAI completion"
	default:
		return "a body that is not JSON"
	}
}

// providerErrorEnvelope is the error object an OpenAI-compatible provider puts
// in its body. It is decoded on a non-200 and, separately, on a 200: a gateway
// that answers 200 and puts its refusal in the body has refused all the same,
// and telling that apart from a body that is not a completion at all is what
// the terminal/transient split rests on.
type providerErrorEnvelope struct {
	Error *providerError `json:"error"`
}

type providerError struct {
	Code     any    `json:"code"`
	Message  string `json:"message"`
	Metadata *struct {
		Raw string `json:"raw"`
	} `json:"metadata"`
}

// sentence is the actionable half of a provider error: flattened onto one
// line and bounded, because it mirrors untrusted provider text (I4) and must
// not carry a newline into a single-line log. Gateways (e.g. OpenRouter) wrap
// the upstream error, and the raw payload is where the actionable reason
// lives, so the longer of the two wins.
func (e *providerError) sentence() string {
	flat := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.ReplaceAll(s, "\r\n", " ")
		return strings.ReplaceAll(s, "\n", " ")
	}
	m := flat(e.Message)
	if e.Metadata != nil && e.Metadata.Raw != "" {
		if raw := flat(e.Metadata.Raw); len(raw) > len(m) {
			m = raw
		}
	}
	if len(m) > 300 {
		m = m[:300]
	}
	return m
}

// typedError maps provider errors to typed codes before rendering (I4).
type typedError struct {
	Code string
	Body string // sanitised: never verbatim provider text with headers
	// Hint carries Cite's own guidance about the configuration that produced
	// the error. It is separate from Body because Body mirrors untrusted
	// provider text and is bounded on that account (I4), while a hint is
	// written here and can be as specific as the fix requires.
	Hint string
	// Terminal marks a status the same request meets again (a retired
	// model, a rejected parameter, a missing key): it unwraps to
	// ErrDeterministic, so no retry bucket is spent on it.
	Terminal bool
	// RetryAfter is the provider's Retry-After, when it sent one.
	RetryAfter time.Duration
}

func (e *typedError) Unwrap() error {
	if e.Terminal {
		return ErrDeterministic
	}
	return nil
}

func (e *typedError) Error() string {
	if e.Hint == "" {
		return e.Code + ": " + e.Body
	}
	return e.Code + ": " + e.Body + " — " + e.Hint
}

// Complete performs one bounded call. The deadline comes from ctx, set at the
// call site. The output-token cap is the bound, never an inactivity timeout.
func (c *OpenAICompatClient) Complete(ctx context.Context, req CompletionRequest) (*CompletionResponse, error) {
	start := time.Now()
	// Opt-in wire capture (capture.go). Passive: it observes the request and
	// the response on their way past and writes a document on the way out.
	// It never touches the bytes that are sent, the outcome that is returned,
	// or whether this call happens at all. With CITE_CAPTURE_WIRE unset,
	// cc is nil and every line below is a nil check.
	cap := ActiveCapture()
	var cc *CaptureCall
	if cap != nil {
		cap.registerSecret(c.APIKey)
		cc = cap.begin(CaptureCall{
			Model:           c.Model,
			Temperature:     req.Temperature,
			MaxOutputTokens: req.MaxOutputTokens,
			Outcome:         CaptureOutcomeOK,
		})
		defer func() { cap.write(cc) }()
	}
	// end records how the call ended, for the capture only.
	end := func(outcome, detail string) {
		if cc == nil {
			return
		}
		cc.Outcome, cc.OutcomeDetail = outcome, detail
	}
	if _, ok := ctx.Deadline(); !ok {
		// An explicit per-request deadline at the call site. Never inherit
		// an unbounded client default. The fallback mirrors the triage role
		// default (15 minutes): a wall-clock cap is a safety net for a hung
		// call, not a tuning knob — provider queueing alone can eat minutes
		// before the first byte.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Minute)
		defer cancel()
	}
	// deadlineBudget renders the per-call deadline actually in force, for
	// error messages: the value that was exceeded must appear in the error
	// (issue #28).
	deadlineBudget := func() string {
		dl, ok := ctx.Deadline()
		if !ok {
			return "none"
		}
		return dl.Sub(start).Round(time.Millisecond).String()
	}
	// messages is []any rather than []map[string]string: a follow-up turn
	// carries tool_calls (an array) and tool_call_id, which a string map
	// cannot express.
	messages := make([]any, 0, 2+len(req.History))
	messages = append(messages,
		map[string]any{"role": "system", "content": req.System},
		map[string]any{"role": "user", "content": req.User},
	)
	for _, m := range req.History {
		msg := map[string]any{"role": m.Role, "content": m.Content}
		if len(m.ToolCalls) > 0 {
			msg["tool_calls"] = m.ToolCalls
		}
		if m.ToolCallID != "" {
			msg["tool_call_id"] = m.ToolCallID
		}
		messages = append(messages, msg)
	}
	httpReq := map[string]any{
		"model":       c.Model,
		"temperature": req.Temperature,
		"messages":    messages,
	}
	// An unset cap leaves the field out: a provider then applies its own
	// ceiling. Only the context pass sets none, to match the request its
	// classifier was measured with.
	if req.MaxOutputTokens > 0 {
		httpReq["max_tokens"] = req.MaxOutputTokens
	}
	if req.Seed != nil {
		httpReq["seed"] = *req.Seed
	}
	if len(req.ResponseSchema) > 0 {
		httpReq["response_format"] = map[string]any{
			"type": "json_schema",
			"json_schema": map[string]any{
				"name":   "review",
				"strict": true,
				"schema": json.RawMessage(req.ResponseSchema),
			},
		}
	}
	if len(req.Tools) > 0 {
		httpReq["tools"] = req.Tools
		if req.ToolChoice != nil {
			httpReq["tool_choice"] = req.ToolChoice
		}
	}
	if req.ReasoningEffort != "" {
		httpReq["reasoning_effort"] = req.ReasoningEffort
	}
	if req.RequireParameters {
		httpReq["provider"] = map[string]any{"require_parameters": true}
	}
	body, err := json.Marshal(httpReq)
	if err != nil {
		end(CaptureOutcomeHTTPError, "request body could not be encoded: "+err.Error())
		return nil, err
	}
	if cc != nil {
		cc.Request = CapturedBody{Text: string(body)}
	}
	if currentDiagnostics().Debug {
		// Debug aid: dump the exact request body (without the key, which is
		// header-only) so a provider 400 can be replayed verbatim.
		_ = os.WriteFile("/tmp/cite-last-request.json", body, 0o600)
	}
	httpReqBody := bytes.NewReader(body)
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{} // deadline comes from ctx, not the client
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", httpReqBody)
	if err != nil {
		end(CaptureOutcomeHTTPError, "request could not be built: "+err.Error())
		return nil, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		httpRequest.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	for k, v := range c.ExtraHeaders {
		httpRequest.Header.Set(k, v)
	}
	if req.SessionID != "" {
		// A header, not the top-level session_id body field OpenRouter also
		// accepts: OpenAI's API rejects unknown request arguments with a 400,
		// while every endpoint ignores a header it does not know.
		httpRequest.Header.Set("X-Session-Id", req.SessionID)
	}
	if cc != nil {
		cc.ProviderHost, cc.RequestPath = captureURL(httpRequest.URL)
		cc.RequestMethod = httpRequest.Method
		cc.RequestHeaders = captureHeaders(httpRequest.Header)
	}
	resp, err := httpClient.Do(httpRequest)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			end(CaptureOutcomeHTTPError, "no HTTP response: the per-call deadline was "+deadlineBudget())
			return nil, fmt.Errorf("%w (per-call deadline was %s)", ErrDeadline, deadlineBudget())
		}
		end(CaptureOutcomeHTTPError, "no HTTP response: provider unreachable: "+err.Error())
		return nil, fmt.Errorf("provider unreachable: %w", err)
	}
	defer resp.Body.Close()
	if cc != nil {
		cc.ResponseStatus = resp.StatusCode
		cc.ResponseStatusText = resp.Status
		cc.ResponseHeaders = captureHeaders(resp.Header)
	}
	if resp.StatusCode != http.StatusOK {
		// Map to a typed code; never surface verbatim provider text (I4).
		var b providerErrorEnvelope
		// Read the capped window into memory rather than decoding straight
		// off the reader: the wire capture needs the bytes a non-200 came
		// back with, and a streaming decode leaves nothing to hand it.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		// A decoder over the same bytes, not Unmarshal: decoding the first
		// JSON value of a stream tolerates trailing junk where Unmarshal
		// rejects the whole body, and that tolerance is existing behaviour.
		_ = json.NewDecoder(bytes.NewReader(errBody)).Decode(&b)
		if cc != nil {
			r := CapturedBody{Text: string(errBody)}
			cc.Response = &r
		}
		end(CaptureOutcomeHTTPError, fmt.Sprintf("HTTP %d from %s", resp.StatusCode, c.BaseURL))
		code := "provider_error"
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if b.Error != nil {
			if m := b.Error.sentence(); m != "" {
				msg += ": " + m
			}
		}
		var hint string
		terminal := false
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			code = "rate_limited"
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			code = "auth"
			hint = authHint(c)
			terminal = true
		case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
			// Ollama Cloud answers 410 for a retired model; retrying it
			// spent the run-global bucket three times on a certainty.
			code = "model_unavailable"
			hint = fmt.Sprintf("the endpoint at %s does not serve model %q: the model is retired or unknown there, or the base URL is not the API root (it should end in /v1 for most providers); fix model_id or model_base_url", c.BaseURL, c.Model)
			terminal = true
		case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
			code = "bad_request"
			terminal = true
		case resp.StatusCode >= 500:
			code = "provider_unavailable"
		}
		return nil, &typedError{Code: code, Body: msg, Hint: hint, Terminal: terminal, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	}
	var out struct {
		// Provider stays raw: it is a diagnostic label, and a field of
		// an unexpected type must not fail a call whose review is fine.
		Provider json.RawMessage `json:"provider"`
		Choices  []struct {
			Message struct {
				Content string `json:"content"`
				// Reasoning and ReasoningContent are the same trace under
				// the two names providers put it on: OpenAI-compatible
				// gateways that expose a thought trace use "reasoning",
				// DeepSeek's own surface uses "reasoning_content". Both
				// are decoded and neither wins by priority -- the first
				// non-empty does -- because this field is what tells a
				// runaway from a capacity overflow on a provider that
				// omits completion_tokens_details entirely.
				//
				// Neither is decoded into a plain string, for the same
				// reason Provider stays raw beside them: a field of an
				// unexpected type must not fail a call whose review is
				// fine. Decoding reasoning into a string would make
				// json.Unmarshal reject the whole response whenever a
				// provider sends reasoning as an array or an object,
				// throwing away a valid review. What is at stake here is
				// a number in a diagnostic sentence.
				Reasoning        json.RawMessage `json:"reasoning"`
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				ToolCalls        []ToolCall      `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage chatCompletionsUsage `json:"usage"`
		// Error decodes a provider error envelope sent with a 200: some
		// gateways answer 200 and put the refusal in the body, and that is a
		// terminal refusal, not a blip (see the branch below).
		Error *providerError `json:"error"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			// A stall during the body read is a deadline expiry too: type it
			// as ErrDeadline with the value, or it reaches the operator as a
			// bare "reading response: context deadline exceeded" with no
			// hint of which knob to turn (issue #28).
			end(CaptureOutcomeHTTPError, "no HTTP body: the per-call deadline was "+deadlineBudget()+" while reading the response body")
			return nil, fmt.Errorf("%w while reading the response body (per-call deadline was %s)", ErrDeadline, deadlineBudget())
		}
		end(CaptureOutcomeHTTPError, "response body could not be read: "+err.Error())
		return nil, fmt.Errorf("reading response: %w", err)
	}
	if cc != nil {
		r := CapturedBody{Text: string(raw)}
		cc.Response = &r
	}
	if currentDiagnostics().Debug {
		// Debug aid: dump the exact response body so a truncation or a
		// decode failure can be replayed and inspected. Complements the
		// request dump above. The body contains no credentials.
		_ = os.WriteFile("/tmp/cite-last-response.json", raw, 0o600)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		end(CaptureOutcomeHTTPError, fmt.Sprintf("malformed provider response from %s (HTTP %d, %d bytes, %s)", c.BaseURL, resp.StatusCode, len(raw), bodyShape(raw)))
		// Name the endpoint, the status and the shape — never the body.
		// "malformed provider response" alone left the operator nothing to act
		// on, and every way to reach it (a redirected endpoint, a gateway
		// interstitial, a model id the host does not serve) reads identically
		// without them.
		//
		// NOT ErrDeterministic. A 200 whose body is not a completion is a blip:
		// measured on elecnix/email4ynab#107, the same commit, model and
		// endpoint then answered cleanly on three runs in a row, while the
		// terminal classification kept that PR red for a month — no retry, no
		// failover, the file never reviewed, COULD_NOT_EVALUATE. The same
		// request again is exactly what a transient blip rewards, so this is
		// typed like an outage: completeWithRetry retries it from the
		// run-global bucket with a bounded backoff, and FailoverClient walks
		// the chain, both of which respect the per-call deadline and the run
		// budget. Only a provider error envelope at 200 stays terminal
		// (below): that is a refusal, and the same request meets it again.
		return nil, &typedError{
			Code: "malformed_response",
			Body: fmt.Sprintf("HTTP %d from %s: %d bytes, %s", resp.StatusCode, c.BaseURL, len(raw), bodyShape(raw)),
			Hint: "set CITE_DEBUG=1 to capture the body",
		}
	}
	// A 200 carrying an error envelope and no completion is a refusal, not a
	// blip: the provider answered, and what it said is that it will not serve
	// this request. That one stays terminal, and names the provider's own
	// sentence, which is the only actionable half of the body. A response that
	// does carry a completion keeps it: an incidental error field beside a
	// usable answer is not worth discarding a review over.
	if len(out.Choices) == 0 {
		if out.Error != nil {
			end(CaptureOutcomeHTTPError, fmt.Sprintf("provider error at HTTP %d from %s", resp.StatusCode, c.BaseURL))
			msg := fmt.Sprintf("HTTP %d from %s", resp.StatusCode, c.BaseURL)
			if m := out.Error.sentence(); m != "" {
				msg += ": " + m
			}
			return nil, &typedError{Code: "provider_error", Body: msg, Terminal: true}
		}
		// Valid JSON, still no completion: the same class as an undecodable
		// body, so the same retryable classification — and a diagnostic, which
		// the bare "no choices in response" never carried. bodyShape is not
		// quoted here: it classifies by first byte, and this body did decode.
		end(CaptureOutcomeHTTPError, fmt.Sprintf("no choices in the provider response from %s (HTTP %d, %d bytes)", c.BaseURL, resp.StatusCode, len(raw)))
		return nil, &typedError{
			Code: "malformed_response",
			Body: fmt.Sprintf("HTTP %d from %s: %d bytes of JSON but no choices in it", resp.StatusCode, c.BaseURL, len(raw)),
			Hint: "set CITE_DEBUG=1 to capture the body",
		}
	}
	ch := out.Choices[0]
	if cc != nil {
		cc.FinishReason = ch.FinishReason
		usage := out.Usage.toUsage()
		cc.Usage = &usage
	}
	// In tools mode the answer is the forced call's argument. A call to a
	// function Cite did not offer is not that answer, so Text then stays the
	// content and the caller rejects it and follows up.
	text := ch.Message.Content
	if len(req.Tools) > 0 {
		if args, ok := toolArguments(ch.Message.ToolCalls, req.Tools[0].Function.Name); ok {
			text = args
		}
	}
	reasoning := reasoningTrace(ch.Message.Reasoning, ch.Message.ReasoningContent)
	if ch.FinishReason == "length" {
		// The path is overridable so a caller (the GitHub Action) can point
		// it at a directory it archives for download.
		capturePath := currentDiagnostics().TruncatedOut
		if capturePath == "" {
			capturePath = "/tmp/cite-truncated-response.json"
		}
		_ = os.WriteFile(capturePath, raw, 0o600)
		usage := out.Usage.toUsage()
		// A tool call is an answer being written, even when the cap cut its
		// arguments in half: the model stopped thinking and started
		// emitting the response, which is where the cap bit. So the whole
		// runaway branch is skipped for one -- withholding only the
		// reasoning would still let a response with no reasoning field and a
		// full budget fall through to the full-budget test and call a
		// truncated answer a runaway.
		if len(ch.Message.ToolCalls) == 0 && RunawayGeneration(text, reasoning, usage, req.MaxOutputTokens) {
			// A runaway generation is not the capacity overflow this branch
			// was written for, and it is not terminal. The whole budget went
			// to reasoning and no answer came back, so the cap was never the
			// binding constraint and a bigger one cannot help: measured, the
			// same request at 12288 and at 24576 came back contentless both
			// times and the runaway merely grew with the cap (96 KB of
			// reasoning trace -> 186 KB). The captured bytes are what makes
			// this legible, so say plainly that they are a reasoning trace and
			// not a half-written answer -- an operator handed 186 KB of it
			// otherwise reads it as Cite having generated 186 KB of review.
			//
			// Three forms of `where`, because Cite cannot always name where
			// the tokens went. Each has to be true of the response it is
			// printed for: the first is the provider's own itemisation, the
			// second is the trace Cite measured in the message body when the
			// provider itemises nothing, and the third is the old wording and
			// survives only on the branch where the cap really was spent.
			// Printing the cap wording for a response that never reached the
			// cap states a number Cite cannot verify and then tells the
			// operator it does not matter.
			//
			// A request that set no cap (the context pass) has no cap to
			// have spent, so its wording names the limit the provider
			// applied instead.
			capSpent := fmt.Sprintf("the whole %d-token output cap was spent", req.MaxOutputTokens)
			if req.MaxOutputTokens == 0 && usage.OutputTokens == 0 {
				capSpent = "the provider reported no output token count and the request set no cap"
			} else if req.MaxOutputTokens == 0 {
				capSpent = fmt.Sprintf("the provider's own output limit of %d tokens was reached (the request set no cap)", usage.OutputTokens)
			}
			where := capSpent + " and no answer was written"
			switch {
			case usage.ReasoningTokens > 0:
				where = fmt.Sprintf("%d of %d output tokens went to reasoning and no answer was written",
					usage.ReasoningTokens, usage.OutputTokens)
			case len(reasoning) > 0:
				// The provider sent the trace and no split of it, so Cite
				// reports the two numbers the response actually carries: the
				// ceiling the provider stopped at, and the size of the trace.
				//
				// Whether the cap was spent is read from the response rather
				// than assumed. Measured, the provider stopped at 65536 while
				// Cite had requested 131072, and "the whole 131072-token
				// output cap was spent" is false there.
				//
				// A response with no usage object reads as zero output
				// tokens, and zero is not a ceiling anyone stopped at, so
				// that case says the count is missing instead of quoting it.
				spent := capSpent
				switch {
				case req.MaxOutputTokens == 0:
				case usage.OutputTokens == 0:
					spent = fmt.Sprintf("the provider reported no output token count against the %d requested", req.MaxOutputTokens)
				case usage.OutputTokens < req.MaxOutputTokens:
					spent = fmt.Sprintf("the provider stopped at %d of the %d output tokens requested",
						usage.OutputTokens, req.MaxOutputTokens)
				}
				// Characters, not bytes, because that is the unit this
				// sentence claims to report. A trace quoting code in a
				// non-ASCII language runs to several bytes per character, and
				// a byte count under the word "characters" overstates it by
				// the width of the alphabet in use.
				where = fmt.Sprintf("%s and no answer was written, and every one of the %d characters the provider returned is reasoning",
					spent, utf8.RuneCountInString(reasoning))
			}
			fmt.Fprintf(os.Stderr, "cite: the model never terminated: %s. Captured reasoning trace at %s (%d bytes) -- raising the output-token cap makes this larger, not smaller\n", where, capturePath, len(raw))
			return nil, fmt.Errorf("%w: %s", ErrRunaway, where)
		}
		// A genuine overflow: content came back and was cut off. That is
		// terminal, because a truncated response truncates identically on
		// retry. Always capture the partial content first: the error discards
		// it, and without this there is nothing to inspect after the fact.
		// The partial content is what the operator needs to see, so it
		// always goes to stderr: a CI run that captures stderr keeps it in
		// the job log, where it can be downloaded later.
		fmt.Fprintf(os.Stderr, "cite: partial output before the token cap captured to %s (%d bytes):\n%s\n", capturePath, len(raw), text)
		// The wire capture holds the same raw bytes next to the request that
		// provoked them, which is the diagnostic the standalone file cannot
		// give; it is additive, so a run that has not opted in is unchanged.
		end(CaptureOutcomeHTTPError, "output truncated at the token cap (finish_reason=length)")
		return nil, ErrOutputTruncated
	}
	return &CompletionResponse{
		Text:         text,
		ToolCalls:    ch.Message.ToolCalls,
		Reasoning:    reasoning,
		Usage:        out.Usage.toUsage(),
		FinishReason: ch.FinishReason,
		Model:        c.Model,
		Provider:     upstreamProvider(out.Provider),
		capture:      cap,
		captureCall:  cc,
	}, nil
}

// toolArguments returns the arguments of the first tool call naming want. A
// call to another function is ignored, and empty arguments are not an answer.
func toolArguments(calls []ToolCall, want string) (string, bool) {
	for _, c := range calls {
		if want != "" && c.Function.Name != want {
			continue
		}
		if strings.TrimSpace(c.Function.Arguments) == "" {
			return "", false
		}
		return c.Function.Arguments, true
	}
	return "", false
}

// reasoningTrace picks the reasoning the response carries, whichever of the
// two wire names it arrived under, and gives "" for any other shape. The
// fields stay raw on the wire for the reason Provider does: an unexpected type
// must not fail a call whose review is fine, and here the only thing at stake
// is a sentence in a diagnostic.
func reasoningTrace(reasoning, reasoningContent json.RawMessage) string {
	for _, raw := range []json.RawMessage{reasoning, reasoningContent} {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

// upstreamProvider reads a router's upstream provider label, which
// OpenRouter sends as a string. Any other type, or none, gives "".
func upstreamProvider(raw json.RawMessage) string {
	var name string
	if len(raw) == 0 || json.Unmarshal(raw, &name) != nil {
		return ""
	}
	return name
}

// parseRetryAfter reads a Retry-After header: delay seconds or an HTTP date.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		// Clamped before the multiplication, which overflows past ~292 years.
		return time.Duration(min(n, 24*60*60)) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// maxRetryDelay bounds one wait, whatever the provider asks for: a run has
// files left to review and a deadline of its own.
const maxRetryDelay = 60 * time.Second

// RetryDelay is how long to wait before retry number attempt (0-based) of a
// call that failed with err. A provider's Retry-After wins. Otherwise a rate
// limit waits 5s, 10s, 20s and an outage or an unreachable endpoint 2s, 4s,
// 8s, each with up to a fifth added at random so parallel files do not
// retry in step. Retrying a 429 immediately, as Cite did, spent every retry
// inside the same rate-limit window.
func RetryDelay(err error, attempt int) time.Duration {
	var te *typedError
	base := 2 * time.Second
	if errors.As(err, &te) {
		if te.RetryAfter > 0 {
			return min(te.RetryAfter, maxRetryDelay)
		}
		if te.Code == "rate_limited" {
			base = 5 * time.Second
		}
	}
	d := base << min(max(attempt, 0), 4)
	d += time.Duration(rand.Int63n(int64(d)/5 + 1))
	return min(d, maxRetryDelay)
}
