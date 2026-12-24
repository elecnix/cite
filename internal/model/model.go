// Package model holds the data contract shared by every part of Cite:
// scope, reviewer, publisher and gate. The finding schema is closed (§8):
// no severity, no CWE, no URLs, no free-form tags.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// SchemaVersion is the version of the finding schema the model is asked to
// emit. A mismatch is a parse-time failure, not a warning.
const SchemaVersion = 1

// Category is the closed, mechanism-named vocabulary. There is no catch-all:
// no "bug", no "other" (§8). The blocking column is a property of measured
// competence; repository configuration may shrink it and may never grow it.
type Category string

const (
	CategorySecretExposure   Category = "secret-exposure"
	CategoryInjection        Category = "injection"
	CategoryAuthBypass       Category = "auth-bypass"
	CategoryDestructiveOp    Category = "destructive-operation"
	CategoryCrash            Category = "crash"
	CategoryLogicInversion   Category = "logic-inversion"
	CategoryResourceLeak     Category = "resource-leak"
	CategoryConcurrency      Category = "concurrency"
	CategoryErrorSwallow     Category = "error-swallow"
	CategoryAPIContractBreak Category = "api-contract-break"
	CategoryConvention       Category = "convention"
)

// MayBlock reports whether the category is eligible to block a merge at all.
// convention can never block, in any configuration.
func (c Category) MayBlock() bool {
	switch c {
	case CategorySecretExposure, CategoryInjection, CategoryAuthBypass, CategoryDestructiveOp,
		CategoryCrash, CategoryLogicInversion:
		return true
	default:
		return false
	}
}

// IsSecurityDerived reports whether "security" is derived from the category
// rather than being a tag the model chose.
func (c Category) IsSecurityDerived() bool {
	switch c {
	case CategorySecretExposure, CategoryInjection, CategoryAuthBypass, CategoryDestructiveOp:
		return true
	default:
		return false
	}
}

// Confidence is defined by what you know, never a float (§8).
type Confidence string

const (
	ConfidenceCertain  Confidence = "certain"
	ConfidenceLikely   Confidence = "likely"
	ConfidenceQuestion Confidence = "question"
)

// ClaimType enumerates the external claims a finding may declare. Each type
// has a mechanical disposition (§8, "Verifying claims the model cannot
// check"). version_behavior is banned outright and rejected at parse time.
type ClaimType string

const (
	ClaimPathExists      ClaimType = "path_exists"
	ClaimSymbolExists    ClaimType = "symbol_exists"
	ClaimConfigKey       ClaimType = "config_key"
	ClaimVersionBehavior ClaimType = "version_behavior" // rejected at parse time
	ClaimCIBehavior      ClaimType = "ci_behavior"      // note only, never blocking
	ClaimConvention      ClaimType = "convention"       // note only, rendered as a question

	// The absence-claim types (issue #203). A finding that asserts an
	// absence used to have its shape recovered from English prose, which
	// only ever worked in English. These types carry the absence
	// explicitly, so the mechanical check runs on the declared type and
	// the declared subject, never on a phrase table.
	//
	// Each names the shape of the absence it asserts, and each is
	// falsified by the opposite shape:
	//
	//   symbol_not_defined    a symbol is not defined anywhere
	//   symbol_not_called     a symbol is not called anywhere
	//   occurrence_count_zero a symbol occurs zero times
	//
	// The subject stays a structured field, so the check is a lookup and
	// not a parse.
	ClaimSymbolNotDefined    ClaimType = "symbol_not_defined"
	ClaimSymbolNotCalled     ClaimType = "symbol_not_called"
	ClaimOccurrenceCountZero ClaimType = "occurrence_count_zero"
)

// IsAbsenceClaim reports whether the claim type asserts an absence. The
// absence-claim types are the ones whose blocking turns on the absence
// holding, so a finding that carries one needs it declared to be checked.
func (t ClaimType) IsAbsenceClaim() bool {
	switch t {
	case ClaimSymbolNotDefined, ClaimSymbolNotCalled, ClaimOccurrenceCountZero:
		return true
	}
	return false
}

// ExternalClaim is a repository-dependent fact the model cannot verify from
// the bytes it was given. Declaring it is how a claim gets checked instead of
// believed.
type ExternalClaim struct {
	Type    ClaimType `json:"type"`
	Subject string    `json:"subject"`
	// Symbol is the structured subject of the absence-claim types
	// (issue #203): the name the absence is about. Subject stays the
	// general-purpose string field; the absence claims read their symbol
	// from here, so the check never has to recover a name from prose.
	Symbol string `json:"symbol,omitempty"`
	// Path is the structured path subject of an absence claim, when the
	// absence is about a file rather than a symbol.
	Path string `json:"path,omitempty"`
	// Count is the expected occurrence count of an
	// occurrence_count_zero claim. It is zero for that type by
	// definition, and rejected at parse time when it says otherwise.
	Count *int `json:"count,omitempty"`
	// Verified is filled in by the verifier pass, never by the model.
	Verified *bool `json:"verified,omitempty"`
	// Disposition is the mechanical outcome: "verified", "dropped",
	// "note", "rejected", or "declared" (an absence claim the
	// reviewer recorded and checked separately).
	Disposition string `json:"disposition,omitempty"`
}

// IntroducedBy forces the attribution decision to be explicit and checkable.
type IntroducedBy string

const (
	IntroducedAddedLine         IntroducedBy = "added_line"
	IntroducedExistingMadeWrong IntroducedBy = "existing_line_made_wrong"
)

// Anchor is a post-change line range, validated against the parsed diff
// before publishing.
type Anchor struct {
	StartLine int `json:"start_line"`
	EndLine   int `json:"end_line"`
}

// Evidence is one {line, quote} pair. The quote must be the characters from
// that line, copied exactly, without the "NNNN +|" prefix.
type Evidence struct {
	Line  int    `json:"line"`
	Quote string `json:"quote"`
}

// EvidenceKind distinguishes presence claims from absence claims. Absence
// claims have no span to quote; they require a quoted anchor span (the
// enclosing signature or block header) plus a missing assertion.
type EvidenceKind string

const (
	EvidencePresent EvidenceKind = "present"
	EvidenceAbsent  EvidenceKind = "absent"
)

// EvidenceLevel is the recorded cascade level (§8). token publishes as notes
// only; fail is dropped and logged with its reason.
type EvidenceLevel string

const (
	EvidenceExact      EvidenceLevel = "exact"
	EvidenceNormalized EvidenceLevel = "normalized"
	EvidenceElided     EvidenceLevel = "elided"
	EvidenceToken      EvidenceLevel = "token"
	EvidenceFailed     EvidenceLevel = "fail"
)

// FixShape whitelists the four allowed one-click-commit shapes (§9).
type FixShape string

const (
	FixDeleteLines     FixShape = "delete_lines"
	FixSubstituteToken FixShape = "substitute_token"
	FixShellQuoting    FixShape = "shell_quoting"
	FixAddGuard        FixShape = "add_guard"
)

// Fix is nullable and defaults to null. A fix becomes a one-click commit
// button, so the bar is "applying this without reading it cannot make things
// worse". Enforced mechanically: the replacement may only introduce tokens
// already in the file or language keywords.
type Fix struct {
	Shape       FixShape `json:"shape"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
	Original    string   `json:"original,omitempty"`
	Replacement string   `json:"replacement,omitempty"`
}

// Finding is the model-emitted fact set, in a closed schema, with structured
// output enforced by the provider rather than JSON-in-prose plus a validator.
// Deliberately absent: severity, cwe/owasp, references/URLs, free-form tags,
// file_summary.
type Finding struct {
	ID               string          `json:"id"`
	Category         Category        `json:"category"`
	Anchor           Anchor          `json:"anchor"`
	Title            string          `json:"title"`
	Body             string          `json:"body"`
	Impact           string          `json:"impact"`
	Evidence         []Evidence      `json:"evidence"`
	EvidenceKind     EvidenceKind    `json:"evidence_kind,omitempty"`
	MissingAssertion string          `json:"missing_assertion,omitempty"`
	ExternalClaims   []ExternalClaim `json:"external_claims"`
	IntroducedBy     IntroducedBy    `json:"introduced_by"`
	Confidence       Confidence      `json:"confidence"`
	Fix              *Fix            `json:"fix"`
}

// Outcome distinguishes "nothing to say" from "could not say anything";
// neither is inferred from an empty findings array.
type Outcome string

const (
	OutcomeReviewed        Outcome = "reviewed"
	OutcomeReviewedPartial Outcome = "reviewed_partial_context"
	OutcomeNotReviewable   Outcome = "not_reviewable"
)

// FileReview is the parsed, schema-validated output for one review unit.
type FileReview struct {
	SchemaVersion       int       `json:"schema_version"`
	Path                string    `json:"path"`
	Outcome             Outcome   `json:"outcome"`
	NotReviewableReason string    `json:"not_reviewable_reason,omitempty"`
	Findings            []Finding `json:"findings"`
}

// ValidatedFinding is a finding that survived the evidence cascade, the
// anchor check and the external-claims gate. It carries the code-computed
// metadata the model is never trusted to produce.
type ValidatedFinding struct {
	Finding
	// Path is the locator. It is not part of the fingerprint.
	Path string `json:"path"`
	// EvidenceLevel is the recorded cascade level.
	EvidenceLevel EvidenceLevel `json:"evidence_level"`
	// Blocks is computed in code from verifiable fields (§8).
	Blocks bool `json:"blocks"`
	// Fingerprint is the content-addressed identity (§10).
	Fingerprint string `json:"fingerprint"`
	// VerifierResult is the discriminative verifier's answer for blocking
	// candidates: "supported", "unsupported", "needs-context-not-provided",
	// or "" when the verifier did not run.
	VerifierResult string `json:"verifier_result,omitempty"`
	// Occurrence disambiguates two identical findings in one file.
	Occurrence int `json:"occurrence,omitempty"`
	// Reanchor is where the finding posts when the model's own anchor is
	// outside the diff's hunks (issue #220). Nil when the anchor posts as is.
	Reanchor *Reanchor `json:"reanchor,omitempty"`
}

// ReanchorKind says which fallback produced a Reanchor, in the order the
// validator tries them.
type ReanchorKind string

const (
	// ReanchorDeletedDefinition is the removed line that defines an
	// identifier the model's anchor line uses.
	ReanchorDeletedDefinition ReanchorKind = "deleted_definition"
	// ReanchorNearestChange is the changed line nearest the model's anchor
	// in the same file.
	ReanchorNearestChange ReanchorKind = "nearest_change"
	// ReanchorOtherFile is a changed line in another file that the finding
	// text points at, for a file with no hunks.
	ReanchorOtherFile ReanchorKind = "other_file"
)

// UseSite is the model's original anchor line and its text, quoted in the
// posted comment so the reader sees both places.
type UseSite struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Reanchor is a diff-valid position computed in code. Side is "LEFT" for a
// removed line (Line is its pre-change number) and "RIGHT" for an added or
// context line.
type Reanchor struct {
	Path      string       `json:"path"`
	Side      string       `json:"side"`
	StartLine int          `json:"start_line,omitempty"`
	Line      int          `json:"line"`
	Kind      ReanchorKind `json:"kind"`
	UseSite   UseSite      `json:"use_site"`
}

// Fingerprint is content-addressed, not line-addressed, so it survives a
// rebase: hash(category, normalized quoted span, normalized title). Path is a
// locator, not part of the fingerprint.
func (v *ValidatedFinding) FingerprintOf() string {
	var sb strings.Builder
	sb.WriteString(string(v.Category))
	sb.WriteString("\x1f")
	for _, e := range v.Evidence {
		sb.WriteString(NormalizeForFingerprint(e.Quote))
		sb.WriteString("\x1e")
	}
	sb.WriteString("\x1f")
	sb.WriteString(NormalizeForFingerprint(v.Title))
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:16])
}

// CoarseFingerprintOf is a quote-independent identity for ledger dedup
// (§10, issue #48): hash(category, path, normalized title). Unlike
// FingerprintOf it excludes the quoted span, so sampled-quote drift between
// review rounds does not churn it. Path IS part of the coarse fingerprint:
// it exists to suppress re-filing on the same file, not to track a finding
// across renames.
func (v *ValidatedFinding) CoarseFingerprintOf() string {
	var sb strings.Builder
	sb.WriteString(string(v.Category))
	sb.WriteString("\x1f")
	sb.WriteString(v.Path)
	sb.WriteString("\x1f")
	sb.WriteString(NormalizeForFingerprint(v.Title))
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:16])
}

// NormalizeForFingerprint lowercases, collapses whitespace and strips
// punctuation so a reformat does not churn identity.
func NormalizeForFingerprint(s string) string {
	s = strings.ToLower(s)
	var sb strings.Builder
	lastSpace := true // trim leading
	for _, r := range s {
		switch {
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if !lastSpace {
				sb.WriteByte(' ')
				lastSpace = true
			}
		case r == '"' || r == '\'' || r == '`' || r == '(' || r == ')' ||
			r == '[' || r == ']' || r == '{' || r == '}' || r == ',' ||
			r == ';' || r == ':' || r == '.' || r == '!' || r == '?' ||
			r == '#' || r == '%' || r == '&' || r == '*' || r == '+' ||
			r == '=' || r == '/' || r == '\\' || r == '|' || r == '<' ||
			r == '>' || r == '~' || r == '^' || r == '$':
			// strip punctuation
		default:
			sb.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimSpace(sb.String())
}

// DropReason is why a generated finding never reached a human. Without the
// drop log there is no way to measure the recall cost of the safety rails.
type DropReason string

const (
	DropEvidenceMismatch                 DropReason = "evidence_mismatch"
	DropAnchorInvalid                    DropReason = "anchor_invalid"
	DropAnchorOutOfRange                 DropReason = "anchor_out_of_range"
	DropAnchorNotAddedLine               DropReason = "anchor_not_added_line"
	DropQuoteGone                        DropReason = "quote_gone_from_head"
	DropClaimUnverified                  DropReason = "external_claim_unverified"
	DropClaimRejectedType                DropReason = "external_claim_rejected_type"
	DropCategoryNeverBlocksAndBelowNotes DropReason = "category_never_blocks_below_notes"
	DropBudget                           DropReason = "comment_budget"
	DropPerFileBudget                    DropReason = "per_file_budget"
	DropSuppressed                       DropReason = "suppressed"
	DropAssemblyCut                      DropReason = "assembly_cut"
	DropAmbiguousQuote                   DropReason = "ambiguous_quote"
	DropVerifierUnsupported              DropReason = "verifier_unsupported"
	DropSelfNegating                     DropReason = "self_negating"
	DropAbsenceOnPartial                 DropReason = "absence_claim_on_partial_context"
	DropNegativeClaimFalsified           DropReason = "negative_claim_falsified"
	DropParseFailure                     DropReason = "parse_failure"
)

// DropEntry is one killed finding with its reason, written to the run record.
// It answers both "why did you say that" and "why didn't you say that".
type DropEntry struct {
	Path     string     `json:"path"`
	Category Category   `json:"category,omitempty"`
	Title    string     `json:"title,omitempty"`
	Reason   DropReason `json:"reason"`
	Detail   string     `json:"detail,omitempty"`
}

// FileTerminalState: every file in the changed-file manifest reaches exactly
// one terminal state. There is no fourth state and no absence.
type FileTerminalState string

const (
	FileReviewed FileTerminalState = "reviewed"
	FileSkipped  FileTerminalState = "skipped"
	FileErrored  FileTerminalState = "error"
)

// Well-known skip reasons. A skip is never a pass (§11).
const (
	SkipGenerated FileTerminalState = "generated"
)

// FileOutcome is one file's terminal state in the run record.
type FileOutcome struct {
	Path     string            `json:"path"`
	OldPath  string            `json:"old_path,omitempty"` // rename source
	Status   string            `json:"status"`             // A / M / D / R###
	State    FileTerminalState `json:"state"`
	Reason   string            `json:"reason,omitempty"` // named skip reason
	BlobSHA  string            `json:"blob_sha,omitempty"`
	Findings int               `json:"findings"`
	Reviewed bool              `json:"-"`
	// Reasks is the number of bounded re-asks spent on this file before its
	// terminal state (issue #73): parse-budget re-asks plus the fresh-budget
	// deadline re-ask. Zero for a first-attempt success, so it is omitted
	// from the JSON for every clean file.
	Reasks int `json:"reasks,omitempty"`
	// Detail is the first line of the error that ended an errored file,
	// sanitised and bounded: "rate_limited: HTTP 429: monthly usage limit"
	// is the cause an operator needs, where Reason only names the class.
	Detail string `json:"detail,omitempty"`
}

// Verdict is the three-state gate. Only one of them is a pass (§11).
type Verdict string

const (
	VerdictPass             Verdict = "PASS"
	VerdictFound            Verdict = "FOUND"
	VerdictCouldNotEvaluate Verdict = "COULD_NOT_EVALUATE"
)

// Conclusion maps a verdict onto a GitHub check-run conclusion.
func (v Verdict) Conclusion() string {
	switch v {
	case VerdictPass:
		return "success"
	default:
		// FOUND and COULD_NOT_EVALUATE are both failure: fail-closed.
		return "failure"
	}
}

// Coverage is computed in code, never attested by the model (§12, I7).
type Coverage struct {
	APIFiles     int  `json:"api_files"` // count of changed files from the GitHub API
	Reviewed     int  `json:"reviewed"`
	ApprovedSkip int  `json:"approved_skip"`
	Errored      int  `json:"errored"`
	Complete     bool `json:"complete"` // count(reviewed ∪ approved-skip) == count(api files)
}

// RunRecord is the artifact the reviewer hands to the publisher and the gate.
// The review body links it; it answers "why did you say that" in one place.
type RunRecord struct {
	SchemaVersion int    `json:"schema_version"`
	Repository    string `json:"repository"`
	PRNumber      int    `json:"pr_number,omitempty"`
	HeadSHA       string `json:"head_sha"`
	BaseRef       string `json:"base_ref"`
	BaseSHA       string `json:"base_sha"`
	MergeBaseSHA  string `json:"merge_base_sha"`

	Model       string  `json:"model"`
	Temperature float64 `json:"temperature"`
	Seed        *int64  `json:"seed,omitempty"`
	InputHash   string  `json:"input_hash"`

	Files    []FileOutcome      `json:"files"`
	Findings []ValidatedFinding `json:"findings"`
	Drops    []DropEntry        `json:"drops"`
	Coverage Coverage           `json:"coverage"`

	Verdict Verdict `json:"verdict"`

	// The context pass (docs/configuration.md, pr_context). It reads the pull
	// request description, and its answer is never part of the verdict above.
	// ContextVerdict is COMPLETE or MISSING_CONTEXT, empty when the pass did not
	// run or failed; ContextQuestions are cleaned for rendering; ContextError is
	// why a pass that ran produced no verdict. A failed pass posts nothing.
	ContextVerdict   string   `json:"context_verdict,omitempty"`
	ContextQuestions []string `json:"context_questions,omitempty"`
	ContextError     string   `json:"context_error,omitempty"`

	// VerdictReason explains COULD_NOT_EVALUATE in one line.
	VerdictReason string `json:"verdict_reason,omitempty"`

	// InstructionsUsed reports the applicability-triage outcome in the
	// footer: "Using N of M sections from X. K were authoring."
	InstructionsUsed []InstructionUsage `json:"instructions_used,omitempty"`

	// Scoped says when risk-ranking capped the reviewed set, never silently.
	RiskRanked     bool   `json:"risk_ranked,omitempty"`
	RiskRankedNote string `json:"risk_ranked_note,omitempty"`

	// Samples is 1: a green is one sample (§8).
	Samples int `json:"samples"`

	// Usage is the run-total of every completion response's token counters,
	// accumulated in the reviewer where responses arrive. CostUSD is the
	// provider-reported cost when the provider bills per call (issue #103);
	// otherwise it is derived from the declared per-million rates (§6), and
	// it is 0 when neither exists, never guessed.
	Usage   Usage   `json:"usage"`
	CostUSD float64 `json:"cost_usd"`

	// CostUnknown says the run's cost could not be determined, as opposed
	// to a run that cost nothing (issue #204). A provider that reports
	// token counts but no per-call cost, in a config that declares no
	// rates, leaves the cost undetermined: printing $0.0000 for it claims
	// the run was free when the account was in fact billed. The two are
	// different claims, so the record carries the difference and every
	// surface that prints a cost says "unknown" when it is set.
	//
	// It is set only for a run that reported tokens. A run with neither a
	// cost nor tokens has nothing to be uncertain about, and reports $0.
	CostUnknown bool `json:"cost_unknown,omitempty"`

	// CacheCeiling is the best cache hit rate this run's prompts allowed
	// (CacheCeiling over Calls). The measured rate is Usage.CacheHitRate;
	// the two together say whether the cache served what it could (§7).
	CacheCeiling float64 `json:"cache_ceiling,omitempty"`

	// Calls is the per-attempt call log: one entry for every model call the
	// run made, in order. It answers "why did this run take so long and what
	// did it cost" without the raw CI log — which is truncated, ANSI-mangled
	// and unavailable for in-progress runs. A run killed mid-flight still
	// carries the entries recorded so far.
	Calls []CallEntry `json:"calls,omitempty"`

	// ReasksSpent is the run-wide count of bounded re-asks spent (issue #73):
	// per-file parse-budget re-asks plus fresh-budget deadline re-asks. The
	// gate surfaces it in the COULD_NOT_EVALUATE reason so a human sees the
	// judge's condition — how much bounded retry was spent before a file was
	// declared unmeasurable — not just a coverage count.
	ReasksSpent int `json:"reasks_spent,omitempty"`
	// EchoCorrections counts responses relabeled by the deterministic echo
	// guard (issue #73): schema-valid reviews that named a path other than
	// the file under review and were relabeled in code without spending a
	// model round-trip. It measures the guard's yield on the exact flakiness
	// the issue documents.
	EchoCorrections int `json:"echo_corrections,omitempty"`
}

// Call outcome values for CallEntry.Outcome.
const (
	CallOK                = "ok"
	CallError             = "error"
	CallDeadlineExceeded  = "deadline_exceeded"
	CallDeterministicFail = "deterministic_failure"
	CallCanceled          = "canceled"
	CallTruncated         = "truncated"
)

// CallEntry records one model call attempt: when it ran, how long it took,
// how many tokens it burned, and how it ended. StartS is seconds since the
// run started; attempts are 1-based.
type CallEntry struct {
	Unit      string  `json:"unit"` // triage | review | verify
	Attempt   int     `json:"attempt"`
	StartS    float64 `json:"start_s"`
	DurationS float64 `json:"duration_s"`
	Outcome   string  `json:"outcome"`
	Error     string  `json:"error,omitempty"`
	// Temperature is what this call was sent with. It is absent at the
	// pinned 0, and set on a review's last runaway recovery.
	Temperature  float64 `json:"temperature,omitempty"`
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	// CostUSD is what the provider billed for this call, when it reports a
	// cost (issue #103).
	CostUSD float64 `json:"cost_usd,omitempty"`
	// CacheReadTokens and CacheWriteTokens are this call's prompt-cache
	// counters, and Provider the upstream provider a router reported
	// serving it. Each upstream keeps its own cache.
	CacheReadTokens  int    `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int    `json:"cache_write_tokens,omitempty"`
	Provider         string `json:"provider,omitempty"`
	// Model is the model that served the call as the response names it,
	// which is a fallback leg's when the primary failed over.
	Model string `json:"model,omitempty"`
	// PrefixID names the call's cacheable prefix (a short hash of the
	// system prompt plus the user message up to the cache breakpoint), and
	// PrefixBytes and PromptBytes are that prefix's length and the whole
	// prompt's. CacheCeiling derives the run's best possible hit rate from
	// them.
	PrefixID    string `json:"prefix_id,omitempty"`
	PrefixBytes int    `json:"prefix_bytes,omitempty"`
	PromptBytes int    `json:"prompt_bytes,omitempty"`
}

// InstructionUsage records which instruction sections survived triage.
type InstructionUsage struct {
	File              string `json:"file"`
	TotalSections     int    `json:"total_sections"`
	UsedSections      int    `json:"used_sections"`
	AuthoringSections int    `json:"authoring_sections"`
}

// Summary renders the one-line check-run summary that says a green is one
// sample: "1 sample · 7 files reviewed · 0 blocking findings."
func (r *RunRecord) Summary() string {
	return fmt.Sprintf("%d sample · %d files reviewed · %d blocking findings. This is one observation, not assurance.",
		r.Samples, r.Coverage.Reviewed, countBlocking(r.Findings))
}

// CostUnknownLabel is what a cost line reads when the run's cost could not
// be determined (issue #204). It is a word, not a number: "$0.0000" claims
// the run was free, and for a provider that bills in aggregate — Ollama
// Cloud, for one — a run whose cost Cite cannot price is a run the account
// is still charged for. The two are different claims and only one of them
// is true.
const CostUnknownLabel = "unknown"

// CostText renders the run's cost for a human: the dollar amount the
// provider billed or the declared rates produced, or CostUnknownLabel when
// neither resolved for a run that reported tokens.
//
// Every surface that prints a cost calls this, so the four of them cannot
// drift: the stdout summary, the published report, the published summary and
// the check-run payload all say the same thing about the same run.
func (r *RunRecord) CostText() string {
	if r == nil {
		return "$0.0000"
	}
	if r.CostUnknown {
		return CostUnknownLabel
	}
	return fmt.Sprintf("$%.4f", r.CostUSD)
}

func countBlocking(fs []ValidatedFinding) int {
	n := 0
	for _, f := range fs {
		if f.Blocks {
			n++
		}
	}
	return n
}

// BlockingFindings returns the findings that block, computed in code.
func (r *RunRecord) BlockingFindings() []ValidatedFinding {
	var out []ValidatedFinding
	for _, f := range r.Findings {
		if f.Blocks {
			out = append(out, f)
		}
	}
	return out
}
