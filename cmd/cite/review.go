package main

// cite review — the review pass. Two modes:
//
//	cite review --diff <file>            local; reads post-image from cwd
//	cite review --pr owner/repo#N        API mode; no checkout, ever (§12 I1)
//	                                     (--dry-run prints, posts nothing)

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/elecnix/cite/internal/config"
	"github.com/elecnix/cite/internal/gate"
	"github.com/elecnix/cite/internal/githubclient"
	"github.com/elecnix/cite/internal/instructions"
	"github.com/elecnix/cite/internal/model"
	"github.com/elecnix/cite/internal/publisher"
	"github.com/elecnix/cite/internal/reviewer"
	"github.com/elecnix/cite/internal/scope"
)

func runReview(args []string) error {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	diffPath := fs.String("diff", "", "path to a unified diff file (local mode)")
	descPath := fs.String("description", "", "path to a file holding the pull request description (local mode; the reviewer reads it as untrusted intent)")
	prSpec := fs.String("pr", "", "pull request as owner/repo#N (API mode)")
	dryRun := fs.Bool("dry-run", false, "print results, post nothing")
	op := newOperatorFlags(fs, groupConfig|groupEndpoint|groupOutput|groupDiagnostics|groupBehaviour)
	op.recordOut.register(fs, "record-out", "write the raw run record JSON to this path, even when the run fails (forensics; defaults to $"+recordOutEnvVar+")", recordOutEnvVar)
	disabled := fs.Bool("disabled", false, "kill switch: conclude disabled-by-configuration")
	// Issue #59: when true, COULD_NOT_EVALUATE concludes the check run as
	// "neutral" (which GitHub counts as a satisfied required check) instead
	// of "failure", so a tool failure does not block the merge. A real
	// finding (FOUND) always concludes "failure". Default is fail-closed.
	toolFailureBlocks := fs.Bool("tool-failure-blocks", true,
		"a COULD_NOT_EVALUATE tool failure blocks the merge (default); -tool-failure-blocks=false concludes neutral instead")
	reportFmt := &reportTargets{}
	fs.Var(reportFmt, "report", "write a full report instead of publishing to GitHub: json or markdown; repeat it for more than one report, as FORMAT or FORMAT=PATH")
	fs.Var(reportOut{targets: reportFmt}, "out", "report destination file (default stdout; applies to the --report before it and requires --report)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := op.resolve(givenFlags(fs))
	// A configuration problem must still land on the check run as
	// COULD_NOT_EVALUATE (issue #59), so it travels on to reviewPR rather than
	// ending the command before a check run exists.
	var cfgErr error
	var verr *config.ValidationError
	var serr *config.SyntaxError
	switch {
	case err == nil:
	case errors.As(err, &verr), errors.As(err, &serr):
		// Fail closed and say why: substituting defaults would discard the
		// whole roles block, including the timeouts an operator tuned.
		cfgErr = fmt.Errorf("the configuration is invalid; refusing to fall back to defaults (the whole roles block, including explicit timeouts, would be silently discarded): %w", err)
		// The display name and the ids of the flags and variables still apply.
		st = op.unloaded(givenFlags(fs))
	default:
		return err
	}
	// Nothing reads the zeroed settings when the load failed: the mode is parsed
	// only for a run that has them.
	var mode model.StructuredOutputMode
	if cfgErr == nil {
		var modeErr error
		if mode, modeErr = model.ParseStructuredOutputMode(st.StructuredOutput); modeErr != nil {
			cfgErr = fmt.Errorf("review: %w", modeErr)
		}
	}
	sink, closeReports, err := reportFmt.build()
	if err != nil {
		return err
	}
	defer closeReports()
	switch {
	case *diffPath != "" && *prSpec != "":
		return fmt.Errorf("use --diff or --pr, not both")
	case *descPath != "" && *diffPath == "":
		return fmt.Errorf("review: --description requires --diff")
	case *diffPath != "":
		if cfgErr != nil {
			return cfgErr
		}
		st.apply()
		return reviewLocal(*diffPath, *descPath, st, mode, sink)
	case *prSpec != "":
		reviewerID, err := resolveReviewerID()
		if err != nil {
			return fmt.Errorf("review: %w", err)
		}
		st.apply()
		return reviewPR(*prSpec, st, cfgErr, *dryRun, *disabled, *toolFailureBlocks, mode, sink, reviewerID)
	default:
		fs.Usage()
		return fmt.Errorf("review: one of --diff or --pr is required")
	}
}

// reportTarget is one requested report: a format and the file it writes. An
// empty path writes to stdout.
type reportTarget struct {
	format string
	path   string
}

// reportTargets collects the repeatable --report flag. Each value is FORMAT or
// FORMAT=PATH. A bare FORMAT takes its path from the --out flag that follows
// it, so the single-report spelling (--report json --out r.json) keeps working.
//
// One run can write every format asked for, which is the point: a second run
// for a second format is a second review, and the model does not answer the
// same twice (issue #215).
type reportTargets struct {
	targets []*reportTarget
	pending *reportTarget // the last bare FORMAT, waiting for --out
}

func (r *reportTargets) String() string {
	parts := make([]string, 0, len(r.targets))
	for _, t := range r.targets {
		parts = append(parts, t.format+"="+t.path)
	}
	return strings.Join(parts, ",")
}

func (r *reportTargets) Set(v string) error {
	format, path, paired := strings.Cut(v, "=")
	format = strings.ToLower(strings.TrimSpace(format))
	if format != "json" && format != "markdown" {
		return fmt.Errorf("review: --report must be json or markdown")
	}
	t := &reportTarget{format: format}
	if paired {
		if path == "" {
			return fmt.Errorf("review: --report %s= has an empty report path", format)
		}
		t.path = path
		r.pending = nil
	} else {
		r.pending = t
	}
	r.targets = append(r.targets, t)
	return nil
}

// reportOut is the --out flag. It applies its value at parse time, not after
// the whole command line, so it lands on the --report that precedes it and
// stays paired when --report repeats.
type reportOut struct{ targets *reportTargets }

func (o reportOut) String() string { return "" }

func (o reportOut) Set(v string) error { return o.targets.setOut(v) }

// setOut hands --out to the report flag before it. The flag package parses in
// command-line order, so "--out x --report json" leaves --out with nothing to
// name and fails here rather than silently writing to stdout.
func (r *reportTargets) setOut(path string) error {
	if path == "" {
		return nil
	}
	if r.pending == nil {
		return fmt.Errorf("review: --out applies to the --report before it; put \"--report json\" or \"--report markdown\" before it")
	}
	r.pending.path = path
	r.pending = nil
	return nil
}

// build opens every report destination and returns the sink that writes them
// all. With no --report it returns a nil sink, which is the publishing path.
// The returned closer closes every file it opened, in any order.
func (r *reportTargets) build() (publisher.Sink, func(), error) {
	noop := func() {}
	if len(r.targets) == 0 {
		return nil, noop, nil
	}
	if len(r.targets) > 1 {
		for _, t := range r.targets {
			if t.path == "" {
				return nil, noop, fmt.Errorf("review: only one report can go to stdout; give each of the %d --report flags a path", len(r.targets))
			}
		}
		seen := make(map[string]bool, len(r.targets))
		for _, t := range r.targets {
			if seen[t.path] {
				return nil, noop, fmt.Errorf("review: two reports write the same file: %s", t.path)
			}
			seen[t.path] = true
		}
	}
	sinks := make([]publisher.Sink, 0, len(r.targets))
	closers := make([]func(), 0, len(r.targets))
	closeAll := func() {
		for _, c := range closers {
			c()
		}
	}
	for _, t := range r.targets {
		w, closer, err := reportWriter(t.path)
		if err != nil {
			closeAll()
			return nil, noop, err
		}
		if closer != nil {
			closers = append(closers, closer)
		}
		if t.format == "json" {
			sinks = append(sinks, publisher.JSONReportSink(w))
		} else {
			sinks = append(sinks, publisher.MarkdownReportSink(w))
		}
	}
	return publisher.MultiSink(sinks...), closeAll, nil
}

// reportWriter resolves the report destination: a file when one is given,
// stdout otherwise. The returned closer is non-nil only for files.
func reportWriter(path string) (io.Writer, func(), error) {
	if path == "" {
		return os.Stdout, nil, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, fmt.Errorf("creating report file: %w", err)
	}
	return f, func() { _ = f.Close() }, nil
}

// writeRecordOut dumps the run record to recordOut for forensics, best-effort:
// a failed archive write must never mask the real failure. A run killed
// mid-flight still returns a partial record, so the call log, per-file
// outcomes and token usage all survive a failure — that is the point.
func writeRecordOut(rec *model.RunRecord, runErr error, recordOut string) {
	if recordOut == "" {
		return
	}
	payload := struct {
		*model.RunRecord
		RunError string `json:"run_error,omitempty"`
	}{RunRecord: rec, RunError: ""}
	if runErr != nil {
		payload.RunError = runErr.Error()
	}
	if payload.RunRecord == nil {
		payload.RunRecord = &model.RunRecord{SchemaVersion: model.SchemaVersion}
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "cite: forensics record marshal failed: %v\n", err)
		return
	}
	if err := os.WriteFile(recordOut, b, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "cite: forensics record write to %s failed: %v\n", recordOut, err)
	} else {
		fmt.Fprintf(os.Stderr, "cite: run record archived to %s for forensics\n", recordOut)
	}
}

func newNonce() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func logToStderr(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// printRecord renders a run record for humans on stdout.
func printRecord(rec *model.RunRecord) {
	fmt.Printf("model=%s temperature=%.1f samples=%d\n", rec.Model, rec.Temperature, rec.Samples)
	fmt.Printf("coverage: %d/%d api files complete=%t\n", rec.Coverage.Reviewed+rec.Coverage.ApprovedSkip, rec.Coverage.APIFiles, rec.Coverage.Complete)
	fmt.Printf("cost: %s (in %s out %s)\n", rec.CostText(), humanTokens(rec.Usage.InputTokens), humanTokens(rec.Usage.OutputTokens))
	if rec.Usage.InputTokens > 0 {
		fmt.Printf("cache: %s (share of prompt tokens read from cache, against the best this run's prompts allowed)%s\n",
			model.CacheSummary(rec.Usage.CacheHitRate(), rec.CacheCeiling), upstreamSuffix(rec.Calls))
	}
	for _, f := range rec.Files {
		line := fmt.Sprintf("  %-3s %s", f.Status, f.Path)
		if f.Reason != "" {
			line += " (" + f.Reason + ")"
		}
		fmt.Println(line)
	}
	for _, f := range rec.Findings {
		fmt.Printf("finding [%s] %s %s:%d-%d blocks=%t evidence=%s%s\n",
			f.Category, f.Title, f.Path, f.Anchor.StartLine, f.Anchor.EndLine,
			f.Blocks, f.EvidenceLevel, verifierSuffix(f.VerifierResult))
	}
	if len(rec.Drops) > 0 {
		fmt.Printf("drops: %d\n", len(rec.Drops))
		for _, d := range rec.Drops {
			fmt.Printf("  drop [%s] reason=%s %s\n", d.Category, d.Reason, d.Title)
		}
	}
}

// upstreamSuffix names the upstream providers that served the run's calls,
// with a call count each. Each upstream keeps its own prompt cache, so a run
// spread over several of them cannot reach its ceiling.
func upstreamSuffix(calls []model.CallEntry) string {
	counts := map[string]int{}
	for _, c := range calls {
		if c.Provider != "" {
			counts[c.Provider]++
		}
	}
	if len(counts) == 0 {
		return ""
	}
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s×%d", n, counts[n]))
	}
	return "; upstream: " + strings.Join(parts, ", ")
}

func verifierSuffix(v string) string {
	if v == "" {
		return ""
	}
	return " verifier=" + v
}

// --- local mode -----------------------------------------------------------

func reviewLocal(diffPath, descPath string, st *settings, structuredOutput model.StructuredOutputMode, sink publisher.Sink) error {
	raw, err := os.ReadFile(diffPath)
	if err != nil {
		return err
	}
	var description string
	if descPath != "" {
		b, err := os.ReadFile(descPath)
		if err != nil {
			return err
		}
		description = string(b)
	}
	cfg := st.cfg()
	diff, err := scope.ParseUnifiedDiff(string(raw))
	if err != nil {
		return fmt.Errorf("parsing diff: %w", err)
	}
	manifest := scope.ManifestFromDiff(diff)
	diffs := map[string]*scope.DiffFile{}
	for _, df := range diff.Files {
		diffs[df.Path] = df
	}

	// Post-image comes from the working tree relative to cwd.
	post := map[string][]byte{}
	var changed []string
	for _, e := range manifest {
		if e.Status == "D" {
			continue
		}
		b, err := os.ReadFile(e.Path)
		if err != nil {
			continue // unreadable ⇒ reviewer records the error state
		}
		post[e.Path] = b
		changed = append(changed, e.Path)
	}

	instr, warnings, err := instructions.Resolve(githubclient.NewFSTree("."), changed, nil)
	if err != nil {
		return err
	}
	printInstructionWarnings(warnings)

	modelClient, err := newModelClient(st)
	if err != nil {
		return err
	}
	var related reviewer.RelatedFinder
	if st.RelatedCode {
		related = relatedFromDir(".")
	}
	r := reviewer.New(reviewer.Options{
		Cfg:               cfg,
		Client:            modelClient,
		Instr:             instr,
		Verifier:          &gitVerifier{dir: "."},
		Logger:            logToStderr,
		StructuredOutput:  structuredOutput,
		ReasoningEffort:   st.ReasoningEffort,
		RequireParameters: st.RequireParams,
		Verify:            st.Verify,
	})
	rec, err := r.Run(context.Background(), reviewer.Inputs{
		Manifest:      manifest,
		Diffs:         diffs,
		PostImage:     post,
		PRDescription: description,
		Nonce:         newNonce(),
		Related:       related,
	})
	if err != nil {
		return err
	}
	rec.Coverage = scope.ComputeCoverage(rec.Files, len(manifest))
	applyCost(rec, cfg)
	verdict, reason := gate.Decide(rec, cfg, gate.Options{})
	rec.Verdict, rec.VerdictReason = verdict, reason
	if sink != nil {
		if err := sink.Publish(rec, publisher.ReportPayload{}); err != nil {
			return fmt.Errorf("writing report: %w", err)
		}
	}
	printRecord(rec)
	fmt.Printf("\n%s — %s\n", verdict, reason)
	fmt.Println(checkRunPayload(rec, verdict, reason))
	if verdict == model.VerdictPass {
		return nil
	}
	return fmt.Errorf("gate: %s", verdict)
}

func printInstructionWarnings(ws []instructions.Warning) {
	for _, w := range ws {
		logToStderr("instructions warning (%s): %s", w.File, w.Message)
	}
}

// --- API mode --------------------------------------------------------------

type stickyState struct {
	Ledger        string            `json:"ledger,omitempty"` // base64 blob
	BlobSHAs      map[string]string `json:"blob_shas,omitempty"`
	Findings      []threadFinding   `json:"findings,omitempty"`
	ReplyVerdicts map[string]string `json:"reply_verdicts,omitempty"` // fingerprint → reply classification cache
	// DeltaSafe marks a state whose BlobSHAs hold only files whose review
	// completed. A state written before it existed recorded every file,
	// errored ones included, so its SHAs never decide that a file may be
	// skipped as unchanged.
	DeltaSafe bool `json:"delta_safe,omitempty"`
	// HeadSHA and MergeBaseSHA name the head the state was written for and
	// the merge base it was reviewed against. A later run reuses the state
	// only when the old head is an ancestor of the new one on the same merge
	// base (deltaBasisHolds); a state without them is never reused.
	HeadSHA      string `json:"head_sha,omitempty"`
	MergeBaseSHA string `json:"merge_base_sha,omitempty"`
}

const stickyMarker = "<!-- cite-sticky -->"

// threadFinding is what we can reconstruct about a previously posted finding:
// enough to match live threads and verify spans gone.
type threadFinding struct {
	Fingerprint string           `json:"fingerprint"`
	Path        string           `json:"path"`
	Category    model.Category   `json:"category"`
	Title       string           `json:"title"`
	Evidence    []model.Evidence `json:"evidence"`
	// Blocks records the §8 verdict the finding had when it was posted:
	// the full formula, confidence and verifier included. A carried finding
	// can only keep a block it earned (issue #153); a state written before
	// this field existed reads false, so it carries as a note.
	Blocks bool `json:"blocks,omitempty"`
}

func reviewPR(spec string, st *settings, cfgErr error, dryRun, disabled, toolFailureBlocks bool, structuredOutput model.StructuredOutputMode, sink publisher.Sink, reviewerID string) error {
	// Issue #59: the repository's opt-out reaches every conclusion site below
	// as one gate option. Zero value (unset) keeps the fail-closed default.
	gateOpts := gate.Options{NeutralToolFailure: !toolFailureBlocks}
	// Report mode: a full run against the real pull request whose outcome goes
	// to a local sink instead of GitHub. It is not a dry-run — nothing is
	// simulated — but every mutation (check run, review, thread resolution,
	// sticky comment) is skipped, and so is incremental state: all manifest
	// files are reviewed fresh and findings are chosen by budget alone.
	reportMode := sink != nil
	owner, repo, num, err := parsePRSpec(spec)
	if err != nil {
		return err
	}
	repoFull := owner + "/" + repo

	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN is required for --pr mode")
	}
	c := githubclient.New(token, "", nil).WithRepo(owner, repo)
	ctx := context.Background()

	pr, err := c.GetPR(ctx, num)
	if err != nil {
		return err
	}

	// The check run targets the PR head SHA — never github.sha, which is a
	// synthetic merge commit on pull_request events (§11).
	var checkID int64
	if !dryRun && !disabled && !reportMode {
		checkID, err = c.CreateCheckRun(ctx, pr.HeadSHA, checkNameFor(reviewerID), "Cite is reviewing", "queued", "queued")
		if err != nil {
			return fmt.Errorf("creating check run: %w", err)
		}
	}
	if cfgErr != nil {
		// Fail closed (issue #59): an invalid config must never degrade the
		// run to defaults — conclude COULD_NOT_EVALUATE, never green.
		return concludeFailure(ctx, c, checkID, dryRun, gateOpts, model.VerdictCouldNotEvaluate, cfgErr.Error())
	}
	cfg := st.cfg()
	if disabled {
		v, reason := gate.DecideDisabled(cfg)
		title, summary := checkRunPayload(&model.RunRecord{Samples: 0}, v, reason)
		fmt.Printf("%s — %s\n%s\n%s\n", v, reason, title, summary)
		if !dryRun && checkID != 0 {
			if err := c.ConcludeCheckRun(ctx, checkID, gate.Conclusion(v, gateOpts), title, summary); err != nil {
				return err
			}
		}
		return nil
	}

	entries, err := c.ListPRFiles(ctx, num)
	if err != nil {
		return err
	}
	extras, err := c.ListPRFileExtras(ctx, num)
	if err != nil {
		return err
	}
	// The file list always describes the newest head, and everything else in
	// this run is read at pr.HeadSHA. A push between the two would mix two
	// commits into one review (issue #237), so the run stops here; the push
	// starts a run of its own.
	if now, err := c.GetPR(ctx, num); err != nil {
		return concludeFailure(ctx, c, checkID, dryRun, gateOpts, model.VerdictCouldNotEvaluate, "re-reading the pull request's head: "+err.Error())
	} else if now.HeadSHA != pr.HeadSHA {
		return concludeFailure(ctx, c, checkID, dryRun, gateOpts, model.VerdictCouldNotEvaluate,
			fmt.Sprintf("the head moved from %.7s to %.7s while the changed files were listed", pr.HeadSHA, now.HeadSHA))
	}
	mergeBase, err := c.GetMergeBase(ctx, pr.BaseRef, pr.HeadSHA)
	if err != nil {
		return err
	}

	// Instructions come from the BASE ref, never the head (§5 divergence 1).
	baseTree := githubclient.NewAPITree(c, owner, repo, pr.BaseRef).WithContext(ctx)
	var changed []string
	for _, e := range entries {
		if e.Status != "D" {
			changed = append(changed, e.Path)
		}
	}
	instr, warnings, err := instructions.Resolve(baseTree, changed, nil)
	if err != nil {
		return err
	}
	printInstructionWarnings(warnings)

	// Post-image of every non-deleted file at the head SHA.
	post := map[string][]byte{}
	for _, e := range entries {
		if e.Status == "D" {
			continue
		}
		b, ok, err := c.GetFileContent(ctx, pr.HeadSHA, e.Path)
		if err == nil && ok {
			post[e.Path] = b
		}
	}

	// Per-file patches → one parsed diff set for anchor validation. GitHub's
	// files API returns patches as bare @@ hunks without git file headers, so
	// each patch is parsed with its manifest-known path via ParseFilePatch.
	// A patch that fails to parse is logged loudly and skipped: findings for
	// that file will be dropped anchor_invalid (fail-closed), but one bad
	// file must not silently neuter anchor validation for the whole run —
	// which is exactly what swallowing a whole-batch parse error did before
	// (every PR-mode review between Aug 21 and this fix dropped all findings).
	diffs := map[string]*scope.DiffFile{}
	for _, e := range entries {
		x, ok := extras[e.Path]
		if !ok || x.Patch == "" {
			continue // binary, too large, or deleted: no textual hunks to validate against
		}
		df, perr := scope.ParseFilePatch(e.Path, e.Status, x.Patch)
		if perr != nil {
			logToStderr("WARNING: diff parse failed for %s; anchors in this file cannot validate: %v", e.Path, perr)
			continue
		}
		diffs[e.Path] = df
	}

	modelClient, err := newModelClient(st)
	if err != nil {
		// Fail-closed: conclude COULD_NOT_EVALUATE, never green.
		return concludeFailure(ctx, c, checkID, dryRun, gateOpts, model.VerdictCouldNotEvaluate, err.Error())
	}
	verifier := &apiVerifier{c: c, owner: owner, repo: repo, ref: pr.BaseRef, tree: baseTree}

	// The context pass runs beside the review, whether or not the review finds
	// anything: a diff with no findings and a thin description is the case it
	// exists for. A failure is recorded and never fatal.
	var contextDone chan contextOutcome
	if cfg.PRContext != config.PRContextOff {
		contextDone = make(chan contextOutcome, 1)
		go func() {
			cc, cerr := newContextClient(st, cfg, modelClient)
			if cerr != nil {
				contextDone <- contextOutcome{Err: cerr.Error()}
				return
			}
			contextDone <- runContextPass(ctx, cc, cfg, st.RequireParams, pr.Body)
		}()
	}

	r := reviewer.New(reviewer.Options{
		Cfg:               cfg,
		Client:            modelClient,
		Instr:             instr,
		Verifier:          verifier,
		Logger:            logToStderr,
		StructuredOutput:  structuredOutput,
		ReasoningEffort:   st.ReasoningEffort,
		RequireParameters: st.RequireParams,
		Verify:            st.Verify,
	})

	// Issue #168: each file's review call carries the earlier Cite threads
	// on that file and the replies under them. A failed fetch only costs
	// that context, so it warns. Reconciliation below fetches the threads
	// again, after the review, and fails the run on its own error. Report
	// mode reads no live threads anywhere, so its prompts carry none.
	var prior map[string][]scope.PriorThread
	// Delta review: a file whose content an earlier run of this pull request
	// reviewed to completion is not reviewed again. Its findings carry
	// forward below, so a push that touches one file costs one file's
	// review, and an untouched file cannot surface new findings because a
	// model answered differently the second time (issue #132).
	var prevState *stickyState
	deltaOK := false
	unchanged := map[string]bool{}
	var staleDrops []model.DropEntry
	if !reportMode {
		prevState = readSticky(ctx, c, num, stickyMarkerFor(reviewerID), pr.AuthorLogin)
		staleDrops = forgetStaleFiles(prevState, extras, post)
		deltaOK = deltaBasisHolds(ctx, c, prevState, pr.HeadSHA, mergeBase)
		if deltaOK {
			unchanged = unchangedFiles(entries, extras, prevState)
		} else if len(prevState.BlobSHAs) > 0 {
			logToStderr("delta: the earlier head is not an ancestor of this one on the same merge base, or its state is unusable; reviewing every file")
		}
		if len(unchanged) > 0 {
			logToStderr("delta: %d of %d files are unchanged since a completed review and carry their findings forward", len(unchanged), len(entries))
		}
		if gthreads, terr := c.ListReviewThreads(ctx, num); terr != nil {
			logToStderr("warning: review threads unavailable before the review; files are reviewed without their prior threads: %v", terr)
		} else {
			prior = priorThreadsFrom(gthreads)
		}
	}

	var related reviewer.RelatedFinder
	if st.RelatedCode {
		related = relatedFromAPI(ctx, c, owner, repo, pr.HeadSHA)
	}
	rec, err := r.Run(ctx, reviewer.Inputs{
		Manifest:      entries,
		Diffs:         diffs,
		PostImage:     post,
		PRDescription: pr.Body,
		Nonce:         newNonce(),
		PriorThreads:  prior,
		Related:       related,
		Unchanged:     unchanged,
	})
	// The pass finishes before the record is written, so the record carries
	// it. Its answer is information for the author and is never read by the
	// gate below.
	var ctxOutcome contextOutcome
	if contextDone != nil {
		ctxOutcome = <-contextDone
		logContextOutcome(ctxOutcome)
		if rec != nil {
			applyContextOutcome(rec, ctxOutcome)
		}
	}
	// Forensics first, whatever the run's fate: a failed or killed run still
	// carries partial results, the call log and usage — exactly what an
	// operator needs to answer "why did this take so long".
	writeRecordOut(rec, err, st.RecordOut)
	runErr := err
	if err != nil && rec == nil {
		return concludeFailure(ctx, c, checkID, dryRun, gateOpts, model.VerdictCouldNotEvaluate, err.Error())
	}
	rec.Repository = repoFull
	rec.PRNumber = num
	rec.HeadSHA = pr.HeadSHA
	rec.BaseRef = pr.BaseRef
	rec.BaseSHA = pr.BaseSHA
	rec.MergeBaseSHA = mergeBase
	rec.Coverage = scope.ComputeCoverage(rec.Files, len(entries))
	rec.Drops = append(rec.Drops, staleDrops...)

	// Budget first; reconciliation against live threads follows unless in
	// report mode. Report mode has no sticky state and no live threads: all
	// manifest files are reviewed fresh and the budgeted findings alone form
	// the plan.
	changedLines := 0
	for _, e := range entries {
		changedLines += e.Adds + e.Dels
	}
	total := publisher.CommentBudget(changedLines, cfg.MaxComments)
	ranked := rankForBudget(rec.Findings)
	chosen, drops := publisher.AllocateBudget(ranked, total, 2)
	for _, d := range drops {
		rec.Drops = append(rec.Drops, d.Entry)
	}
	var plan publisher.ReconciliationPlan
	var live []publisher.LiveThread
	var threadNodeIDs map[int64]string
	var ledger publisher.DismissalLedger
	var threadData map[int64]*threadFinding
	curSHAs := map[string]string{}
	for path, x := range extras {
		curSHAs[path] = x.BlobSHA
	}
	if reportMode {
		plan = publisher.ReconciliationPlan{CommentsToPost: chosen}
	} else {
		// Sticky comment: ledger + incremental state. Incremental re-review is
		// keyed on content (§10): only files whose blob SHA changed are reviewed
		// fresh; findings on untouched files carry forward. Fails toward
		// re-review: carried findings re-enter the plan so their threads stay
		// alive.
		toReview := publisher.FilesToReview(prevState.BlobSHAs, curSHAs)
		if deltaOK && len(prevState.BlobSHAs) > 0 && len(toReview) < len(entries) {
			logToStderr("incremental: %d of %d files changed content since last review", len(toReview), len(entries))
			manifestSet := make(map[string]bool, len(entries))
			for _, e := range entries {
				manifestSet[e.Path] = true
			}
			carryIntoRecord(rec, prevState, toReview, manifestSet, diffs, carryBlockingSet(cfg))
		}

		var err error
		live, threadData, threadNodeIDs, err = threadsFromGitHub(ctx, c, num)
		if err != nil {
			return concludeFailure(ctx, c, checkID, dryRun, gateOpts, model.VerdictCouldNotEvaluate, "fetching review threads: "+err.Error())
		}
		if prevState.Ledger != "" {
			if l, err := publisher.UnmarshalBlob(prevState.Ledger); err == nil {
				ledger = l
			} else {
				logToStderr("warning: ledger corrupt, rebuilding from threads")
				ledger = publisher.RebuildFromThreads(repoFull, live, nowClock())
			}
		}
		registerThreadText(live, threadData)

		// A thread resolves on a verified basis only: its quoted span is
		// verified gone from the new content (§10), or the file was re-reviewed
		// fresh this run and the finding was not re-raised — a new review
		// adjudicating the old one. Threads on files that errored or were
		// skipped this run have no such basis and stay open (fail toward
		// keeping the thread, never toward clearing it).
		reviewedOK := map[string]bool{}
		for _, fo := range rec.Files {
			if fo.State == model.FileReviewed {
				reviewedOK[fo.Path] = true
			}
		}
		unread := map[string]bool{}
		for _, e := range entries {
			if _, ok := post[e.Path]; !ok && e.Status != "D" {
				unread[e.Path] = true
			}
		}
		spanGone := func(t publisher.LiveThread) bool {
			if unread[t.Path] {
				return false // the file exists; only the read failed
			}
			return spanGoneFor(threadData[t.ID], post)(t)
		}
		plan = publisher.Reconcile(rec.Findings, live, ledger, publisher.ReconcileOptions{
			Repository:      repoFull,
			Now:             time.Now(),
			SpanGone:        spanGone,
			ReReviewedFresh: func(t publisher.LiveThread) bool { return reviewedOK[t.Path] },
			BlobSHAs:        curSHAs,
			SameClaim:       newSameClaimMatcher(ctx, modelClient, threadData, sameClaimMaxCalls),
		})
		if n := len(plan.MatchedResolved); n > 0 {
			logToStderr("%d finding(s) restate the claim of a resolved thread whose code still stands; not re-filed, gate unchanged (issue #168)", n)
		}
	}

	applyCost(rec, cfg)
	verdict, reason := gate.Decide(rec, cfg, gate.Options{})
	rec.Verdict, rec.VerdictReason = verdict, reason
	// The forensics record was written before the gate decided; write it
	// again so the archived copy carries the verdict and its reason.
	writeRecordOut(rec, runErr, st.RecordOut)

	// Surface anchor_invalid drops on the Actions run page (issue #42): the
	// raw CI log is truncated, ANSI-mangled, and not where a reviewer looks.
	// This is a safety net alongside the review-body section; it survives a
	// posting failure and costs nothing outside GitHub Actions.
	emitDropsToStepSummary(rec.Drops)

	// Publish, ordered so every step is safe to redo (§10).
	body, comments, unanchorable := buildReviewPayload(diffs, plan, instr, rec)
	if reportMode {
		payload := publisher.ReportPayload{Body: body, Unanchorable: unanchorable}
		for _, c := range comments {
			payload.Comments = append(payload.Comments, publisher.InlineComment{
				Path: c.Path, StartLine: c.StartLine, Line: c.Line, Side: c.Side, Body: c.Body,
			})
		}
		if err := sink.Publish(rec, payload); err != nil {
			return fmt.Errorf("writing report: %w", err)
		}
	} else if !dryRun {
		if body != "" || len(comments) > 0 {
			if err := c.CreateReview(ctx, num, pr.HeadSHA, body, comments); err != nil {
				logToStderr("review posting failed: %v", err)
				if verdict == model.VerdictPass {
					// The notes never reached a reader, so this is not a pass.
					verdict = model.VerdictCouldNotEvaluate
				}
				return concludeFailure(ctx, c, checkID, dryRun, gateOpts, verdict, "publish failed: "+err.Error())
			}
		} else {
			logToStderr("nothing to say: no review posted (§10)")
		}
		for _, id := range plan.ThreadsToResolve {
			nodeID, ok := threadNodeIDs[id]
			if !ok {
				continue
			}
			// Resolve first, reply second. The reply asserts the thread was
			// resolved, so it may only post once the resolve succeeded: a
			// failed resolve leaves the thread open and silent, and a later
			// run retries — never open under a comment claiming it was closed.
			if err := c.ResolveReviewThread(ctx, nodeID); err != nil {
				logToStderr("resolve thread %d failed: %v", id, err)
				continue
			}
			if reply := resolutionReply(threadData, id, post, pr.HeadSHA); reply != "" {
				if err := c.ReplyToReviewComment(ctx, int64(num), id, reply); err != nil {
					logToStderr("reply to thread %d failed: %v", id, err)
				}
			}
		}
		for _, t := range live {
			if containsID(plan.ThreadsToMinimise, t.ID) {
				_ = c.MinimizeComment(ctx, t.ID)
			}
		}
		writeSticky(ctx, c, num, stickyMarkerFor(reviewerID), rec, ledger, completedSHAs(rec.Files, reviewedSHAs(curSHAs, post)), standingFindings(rec.Findings, plan))
		postContextComment(ctx, c, num, reviewerID, ctxOutcome, false)
	} else {
		fmt.Printf("dry-run: would post %d comment(s), resolve %d thread(s), minimise %d\n",
			len(comments), len(plan.ThreadsToResolve), len(plan.ThreadsToMinimise))
		postContextComment(ctx, c, num, reviewerID, ctxOutcome, true)
	}

	title, summary := checkRunPayload(rec, verdict, reason)
	fmt.Printf("%s — %s\n%s\n%s\n", verdict, reason, title, summary)
	printRecord(rec)
	if unanchorable > 0 {
		fmt.Printf("(moved to review body): %d finding(s)\n", unanchorable)
	}
	if !dryRun && checkID != 0 {
		if err := c.ConcludeCheckRun(ctx, checkID, gate.Conclusion(verdict, gateOpts), title, summary); err != nil {
			return err
		}
	}
	return gateExit(verdict, gateOpts)
}

// gateExit is the process outcome of a concluded run. A pass exits zero. A
// COULD_NOT_EVALUATE the repository asked to be neutral also exits zero:
// the check run already concluded neutral, and a non-zero exit failed the
// job that ran it, so a required "review" job blocked the merge that
// tool_failure_blocks: false exists to let through. A finding always fails.
func gateExit(v model.Verdict, opts gate.Options) error {
	if v == model.VerdictPass {
		return nil
	}
	if v == model.VerdictCouldNotEvaluate && opts.NeutralToolFailure {
		logToStderr("cite: %s concluded neutral (tool_failure_blocks: false); the job exits zero", v)
		return nil
	}
	return fmt.Errorf("gate: %s", v)
}

func concludeFailure(ctx context.Context, c *githubclient.Client, checkID int64, dryRun bool, gateOpts gate.Options, v model.Verdict, reason string) error {
	fmt.Printf("%s — %s\n", v, reason)
	reason = published.failure(reason)
	if !dryRun && checkID != 0 {
		if err := c.ConcludeCheckRun(ctx, checkID, gate.Conclusion(v, gateOpts), "Cite could not evaluate", reason); err != nil {
			return err
		}
	}
	return gateExit(v, gateOpts)
}

func containsID(ids []int64, id int64) bool {
	for _, i := range ids {
		if i == id {
			return true
		}
	}
	return false
}

// resolutionReply renders the one-line reason Cite posts on a thread before
// resolving it, so the trail shows why the stale thread was cleared. The
// basis is verified span-gone when the evidence can be checked, otherwise
// the re-review-adjudicated basis Reconcile resolved on. Threads without a
// parsed evidence entry (missing map key, nil entry) fall back to the
// re-review basis rather than dereferencing anything.
func resolutionReply(threadData map[int64]*threadFinding, id int64, post map[string][]byte, headSHA string) string {
	if data, ok := threadData[id]; ok && data != nil && len(data.Evidence) > 0 &&
		spanGoneFor(data, post)(publisher.LiveThread{}) {
		return "Cite resolved this thread: the quoted span is verified gone from the current file content."
	}
	return fmt.Sprintf("Cite resolved this thread: the file was re-reviewed at %.7s and this finding was no longer detected.", headSHA)
}

// rankForBudget orders findings for the assembly cap: blocking first, then
// confidence certain > likely > question, then category weight.
func rankForBudget(fs []model.ValidatedFinding) []model.ValidatedFinding {
	out := append([]model.ValidatedFinding(nil), fs...)
	confRank := map[model.Confidence]int{
		model.ConfidenceCertain: 0, model.ConfidenceLikely: 1, model.ConfidenceQuestion: 2,
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Blocks != b.Blocks {
			return a.Blocks
		}
		if confRank[a.Confidence] != confRank[b.Confidence] {
			return confRank[a.Confidence] < confRank[b.Confidence]
		}
		if a.Category.MayBlock() != b.Category.MayBlock() {
			return a.Category.MayBlock()
		}
		return a.Path < b.Path
	})
	return out
}

// carryIntoRecord re-adds previous findings whose files were not re-reviewed
// this run. They carry forward as candidates requiring verification — never
// silently dropped (§10: incremental fails toward re-review) — but a carried
// finding is re-anchored against the CURRENT diff before it may block
// (issue #47): the documented contract is that every finding intersects an
// added or modified line of this change (docs/noise.md Rule 1), and a
// finding whose file left the PR diff (force-push, revert, base change)
// intersects nothing. Re-arming it with Blocks = Category.MayBlock() — the
// old behaviour — let a stale, out-of-diff finding conclude the gate as
// FOUND on a file with no diff, and could even promote a previous run's
// non-blocking note to a blocker.
//
// This path decides blocking from what the sticky comment records, which is
// only what is needed to match a live thread: fingerprint, path, category,
// title and evidence lines. Four conjuncts of the §8 formula have no input
// here and are therefore not applied: the repository's blocking_categories,
// verified external claims, verified negative-existence claims, and certain
// confidence. The carried finding is recorded as ConfidenceLikely, which is
// what it is — nothing re-established certainty this run — so a carried
// finding that Blocks is a record §8 cannot produce on the fresh path, and
// a repository that removed a category from blocking_categories still sees
// it block through carry-forward. gate.Decide trusts the Blocks flag rather
// than re-deriving it, so the divergence reaches the verdict. Aligning the
// two needs the sticky state to carry confidence and the claim dispositions,
// and the repository configuration to be passed in here; neither is available
// at this call site. See cmd/cite/carry_blocking_test.go, which pins what
// both paths agree on and names what they do not.
func carryIntoRecord(rec *model.RunRecord, prev *stickyState, toReview []string, manifest map[string]bool, diffs map[string]*scope.DiffFile, blockingSet map[model.Category]bool) {
	reviewing := map[string]bool{}
	for _, p := range toReview {
		reviewing[p] = true
	}
	for _, tf := range prev.Findings {
		if reviewing[tf.Path] {
			continue
		}
		// The file is no longer part of this pull request's change: the
		// finding cannot intersect an added or modified line of this diff,
		// so it is dropped with a logged reason (§8 drop log), never re-armed.
		if !manifest[tf.Path] {
			rec.Drops = append(rec.Drops, model.DropEntry{
				Path:     tf.Path,
				Category: tf.Category,
				Title:    tf.Title,
				Reason:   model.DropAnchorNotAddedLine,
				Detail:   "carried finding's file is no longer in the pull request diff; its anchor intersects no added line",
			})
			continue
		}
		dup := false
		for _, f := range rec.Findings {
			if f.Fingerprint == tf.Fingerprint {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		// A carried finding blocks only when it blocked when posted, which
		// is where the confidence bar and the verifier were applied (issue
		// #153); when its category is still in this repository's blocking
		// set; and when one of its quoted evidence lines is an ADDED line of
		// this change (the same bar validateFindings applies to fresh
		// findings). Without a parsed diff for the file — patch missing or
		// unparsable — the intersection cannot be checked, so the finding
		// fails closed to a note: an unverifiable anchor never grounds a
		// block (§8).
		blocks := false
		if df := diffs[tf.Path]; df != nil && tf.Blocks && tf.Category.MayBlock() && blockingSet[tf.Category] {
			added := map[int]bool{}
			for _, n := range df.AddedLines() {
				added[n] = true
			}
			for _, ev := range tf.Evidence {
				if added[ev.Line] {
					blocks = true
					break
				}
			}
		}
		rec.Findings = append(rec.Findings, model.ValidatedFinding{
			Finding: model.Finding{
				ID: "carried-" + tf.Fingerprint[:8], Category: tf.Category, Title: tf.Title,
				Evidence: tf.Evidence, Confidence: model.ConfidenceLikely,
				IntroducedBy: model.IntroducedAddedLine,
			},
			Path: tf.Path, EvidenceLevel: model.EvidenceNormalized,
			Blocks: blocks, Fingerprint: tf.Fingerprint,
		})
	}
}

func nowClock() time.Time { return time.Now() }

// carryBlockingSet is the repository's blocking categories as the reviewer
// resolves them: the configured set, or the defaults when unset.
func carryBlockingSet(cfg *config.Config) map[model.Category]bool {
	cats := config.DefaultBlockingCategories()
	if cfg != nil && len(cfg.BlockingCategories) > 0 {
		cats = cfg.BlockingCategories
	}
	set := map[model.Category]bool{}
	for _, c := range cats {
		set[c] = true
	}
	return set
}

// headComparer is the slice of the GitHub client that deltaBasisHolds needs.
type headComparer interface {
	CompareStatus(ctx context.Context, base, head string) (string, error)
}

// deltaBasisHolds reports whether the earlier run's state may stand in for a
// review of the files it covers. It holds only when the state records a head
// and a merge base, the merge base is the one this run computed, and GitHub
// says the earlier head is an ancestor of the current one. A force push
// replaces history, and a rebase or a base change moves the merge base; both
// change what the reviewer is shown, so the answer is a full review. Every
// doubt, a failed comparison included, answers false (§10: fail toward
// re-review). Nothing here reads a value the pull request's author writes:
// the SHAs come from the trusted state comment and the GitHub API (§12).
func deltaBasisHolds(ctx context.Context, cmp headComparer, prev *stickyState, headSHA, mergeBase string) bool {
	if prev == nil || !prev.DeltaSafe || prev.HeadSHA == "" || prev.MergeBaseSHA == "" || mergeBase == "" || headSHA == "" {
		return false
	}
	if prev.MergeBaseSHA != mergeBase {
		return false
	}
	status, err := cmp.CompareStatus(ctx, prev.HeadSHA, headSHA)
	if err != nil {
		return false
	}
	return status == "ahead" || status == "identical"
}

// unchangedFiles names the files whose content equals what a completed
// earlier review recorded. A deleted file has no content to skip.
func unchangedFiles(entries []scope.ManifestEntry, extras map[string]githubclient.FileExtra, prev *stickyState) map[string]bool {
	out := map[string]bool{}
	for _, e := range entries {
		x, ok := extras[e.Path]
		if ok && e.Status != "D" && x.BlobSHA != "" && prev.BlobSHAs[e.Path] == x.BlobSHA {
			out[e.Path] = true
		}
	}
	if len(out) > 0 {
		logToStderr("delta: %d of %d files are unchanged since a completed review and carry their findings forward", len(out), len(entries))
	}
	return out
}

// forgetStaleFiles compares the saved findings with the head. A file's saved
// blob SHA says that the saved findings describe that blob. When the SHA still
// matches the head but the head's text no longer holds anything a finding
// quoted, the two disagree and the saved entry is wrong (issue #237). The
// finding is dropped, and the file's SHA is removed from the state so the file
// is reviewed again: a finding never disappears without a new review.
//
// A file is left alone unless the content read is the head's blob, byte for
// byte: GitHub answers a file over 1 MB with an empty body, and nothing can be
// called gone from that.
func forgetStaleFiles(prev *stickyState, extras map[string]githubclient.FileExtra, post map[string][]byte) []model.DropEntry {
	var drops []model.DropEntry
	stale := map[string]bool{}
	for i := range prev.Findings {
		tf := &prev.Findings[i]
		sha := extras[tf.Path].BlobSHA
		content, read := post[tf.Path]
		if !read || prev.BlobSHAs[tf.Path] != sha || gitBlobSHA(content) != sha {
			continue
		}
		if !spanGoneFor(tf, post)(publisher.LiveThread{}) {
			continue
		}
		stale[tf.Path] = true
		drops = append(drops, model.DropEntry{
			Path:     tf.Path,
			Category: tf.Category,
			Title:    tf.Title,
			Reason:   model.DropQuoteGone,
			Detail:   "the text this earlier finding quotes is not in the file at the current head; the file is reviewed again",
		})
	}
	for path := range stale {
		delete(prev.BlobSHAs, path)
	}
	return drops
}

// reviewedSHAs keeps the blob SHAs that name the content this run read. The
// content is read at the head the run started from, and the SHAs come from the
// pull request's live file list, so the two can name different versions of a
// file. Recording such a pair would carry one version's findings onto the other
// (issue #237).
func reviewedSHAs(listed map[string]string, post map[string][]byte) map[string]string {
	out := map[string]string{}
	for path, sha := range listed {
		if content, read := post[path]; read && gitBlobSHA(content) == sha {
			out[path] = sha
		}
	}
	return out
}

// completedSHAs keeps the blob SHA of each file whose review completed, or
// that an approved reason skipped, so the next run may treat it as
// unchanged. An errored file's SHA is left out: an incomplete review must
// be retried, never carried forward as if it had happened.
func completedSHAs(files []model.FileOutcome, cur map[string]string) map[string]string {
	out := map[string]string{}
	for _, f := range files {
		done := f.State == model.FileReviewed || (f.State == model.FileSkipped && scope.IsApprovedSkipReason(f.Reason))
		if sha, ok := cur[f.Path]; ok && done {
			out[f.Path] = sha
		}
	}
	return out
}

// standingFindings is what the sticky records for the next run to carry:
// every finding of this run, fresh or carried, except the ones a dismissal
// suppressed or a human-resolved thread absorbed. Recording only the
// comments posted this run lost a carried finding the moment its thread
// already existed, and with it the block it held on an unchanged file.
func standingFindings(findings []model.ValidatedFinding, plan publisher.ReconciliationPlan) []model.ValidatedFinding {
	gone := map[string]bool{}
	for _, f := range plan.SuppressedByLedger {
		gone[f.Fingerprint] = true
	}
	for _, f := range plan.MatchedResolved {
		gone[f.Fingerprint] = true
	}
	seen := map[string]bool{}
	var out []model.ValidatedFinding
	for _, f := range findings {
		if f.Fingerprint == "" || gone[f.Fingerprint] || seen[f.Fingerprint] {
			continue
		}
		seen[f.Fingerprint] = true
		out = append(out, f)
	}
	return out
}
