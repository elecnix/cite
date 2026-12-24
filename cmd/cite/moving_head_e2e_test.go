package main

// End-to-end tests for issue #237: a pull request whose head moves while Cite
// works on it. A run reads the head once and then makes many API calls, so a
// push can land between any two of them. Whatever the timing, a finding must
// stay attached to the text it quotes.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/elecnix/cite/internal/model"
)

const (
	badQuote = `"status": "pending_review_by_nobody"`
	badData  = "{\n  \"id\": 7,\n  " + badQuote + "\n}\n"
	goodData = "{\n  \"id\": 7,\n  \"status\": \"approved\"\n}\n"
)

// postedComment is one inline comment as the fake GitHub received it.
type postedComment struct {
	id       int64
	commit   string // commit_id of the review request; "" when it named none
	path     string
	line     int
	body     string
	resolved bool
}

// movingPR is a fake GitHub holding one pull request, and a fake model that
// reports badQuote in any file it is shown that contains it.
type movingPR struct {
	t  *testing.T
	mu sync.Mutex

	heads []map[string]string // file contents of each pushed head, oldest first

	afterGetPR   func() // runs once, after the next read of the pull request
	afterListing func() // runs once, after the second read of the file list
	duringModel  func() // runs once, during the next review call of a file
	unreadable   map[string]bool

	sticky      string
	comments    []*postedComment
	conclusions []string        // check run conclusions, in order
	checkHeads  []string        // the commit each check run was created on, in order
	removed     map[string]bool // commits a force push took out of the pull request
	listings    int             // reads of the file list
	confidence  string          // the confidence the model gives; "certain" when empty
	reviewed    []string        // files the model was asked to review, in order
}

func sha(n int) string { return fmt.Sprintf("%040d", n) }

func (p *movingPR) push(files map[string]string) { p.heads = append(p.heads, files) }
func (p *movingPR) head() string                 { return sha(len(p.heads)) }

func once(f *func()) {
	if *f != nil {
		g := *f
		*f = nil
		g()
	}
}

func newMovingPR(t *testing.T, files map[string]string) *movingPR {
	t.Helper()
	p := &movingPR{t: t, heads: []map[string]string{files}, unreadable: map[string]bool{}, removed: map[string]bool{}}
	modelSrv := httptest.NewServer(http.HandlerFunc(p.serveModel))
	t.Cleanup(modelSrv.Close)
	setFakeModelEnv(t, modelSrv.URL)
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Setenv("GITHUB_STEP_SUMMARY", "")

	saved := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.github.com" {
			return http.DefaultTransport.RoundTrip(r)
		}
		w := httptest.NewRecorder()
		p.serveGitHub(w, r)
		return w.Result(), nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = saved })
	return p
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (p *movingPR) serveModel(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	p.mu.Lock()
	defer p.mu.Unlock()
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &req)
	var prompt strings.Builder
	for _, m := range req.Messages {
		var s string
		if json.Unmarshal(m.Content, &s) != nil {
			s = string(m.Content)
		}
		prompt.WriteString(s + "\n")
	}
	text := prompt.String()

	answer := "not json" // triage falls back to reviewing every file
	if !strings.Contains(text, "You are the triage stage") {
		for _, path := range []string{"data.json", "other.json"} {
			if !strings.Contains(text, fmt.Sprintf("<file_under_review path=%q", path)) {
				continue
			}
			p.reviewed = append(p.reviewed, path)
			findings := []map[string]any{}
			if strings.Contains(text, badQuote) {
				confidence := p.confidence
				if confidence == "" {
					confidence = "certain"
				}
				findings = append(findings, map[string]any{
					"id": "f1", "category": "logic-inversion",
					"anchor": map[string]any{"start_line": 3, "end_line": 3},
					"title":  "The status value is wrong", "body": "It names no reviewer.",
					"impact":          "The record is never picked up.",
					"evidence":        []map[string]any{{"line": 3, "quote": badQuote}},
					"external_claims": []any{}, "introduced_by": "added_line",
					"confidence": confidence, "fix": nil,
				})
			}
			b, _ := json.Marshal(map[string]any{
				"schema_version": model.SchemaVersion, "path": path,
				"outcome": "reviewed", "findings": findings,
			})
			answer = string(b)
			once(&p.duringModel)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": answer}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
	})
}

func (p *movingPR) serveGitHub(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	var in map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	path := strings.TrimPrefix(r.URL.Path, "/repos/octo/hello/")
	switch {
	case path == "pulls/7":
		reply(map[string]any{
			"number": 7, "head": map[string]any{"sha": p.head()},
			"base": map[string]any{"ref": "main", "sha": sha(0)},
			"user": map[string]any{"login": "author"},
		})
		once(&p.afterGetPR)
	case path == "pulls/7/files":
		var out []map[string]any
		for name, content := range p.heads[len(p.heads)-1] {
			lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
			out = append(out, map[string]any{
				"filename": name, "status": "added", "additions": len(lines),
				"sha":   gitBlobSHA([]byte(content)),
				"patch": fmt.Sprintf("@@ -0,0 +1,%d @@\n+%s", len(lines), strings.Join(lines, "\n+")),
			})
		}
		reply(out)
		if p.listings++; p.listings == 2 {
			once(&p.afterListing)
		}
	case strings.HasPrefix(path, "compare/"):
		from, _, _ := strings.Cut(strings.TrimPrefix(path, "compare/"), "...")
		status := "ahead"
		if p.removed[from] {
			status = "diverged"
		}
		reply(map[string]any{"status": status, "merge_base_commit": map[string]any{"sha": sha(0)}})
	case strings.HasPrefix(path, "git/trees/"):
		reply(map[string]any{"sha": "t", "tree": []any{}})
	case strings.HasPrefix(path, "contents/"):
		name := strings.TrimPrefix(path, "contents/")
		for i, files := range p.heads {
			if content, ok := files[name]; ok && r.URL.Query().Get("ref") == sha(i+1) && !p.unreadable[name] {
				reply(map[string]any{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(content))})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case path == "check-runs":
		p.checkHeads = append(p.checkHeads, in["head_sha"].(string))
		reply(map[string]any{"id": 1})
	case strings.HasPrefix(path, "check-runs/"):
		if c, _ := in["conclusion"].(string); c != "" {
			p.conclusions = append(p.conclusions, c)
		}
		reply(map[string]any{"id": 1})
	case path == "pulls/7/reviews":
		commit, _ := in["commit_id"].(string)
		if p.removed[commit] {
			w.WriteHeader(http.StatusUnprocessableEntity)
			reply(map[string]any{"message": "Validation Failed"})
			return
		}
		list, _ := in["comments"].([]any)
		for _, raw := range list {
			m := raw.(map[string]any)
			p.comments = append(p.comments, &postedComment{
				id: int64(len(p.comments) + 1), commit: commit, path: m["path"].(string),
				line: int(m["line"].(float64)), body: m["body"].(string),
			})
		}
		reply(map[string]any{"id": 1})
	case strings.HasPrefix(path, "pulls/7/comments/"): // a reply on a thread
		reply(map[string]any{"id": 1})
	case path == "issues/7/comments" && r.Method == http.MethodGet:
		out := []map[string]any{}
		if p.sticky != "" {
			out = append(out, map[string]any{"id": 1, "body": p.sticky, "user": map[string]any{"login": "cite[bot]", "type": "Bot"}})
		}
		reply(out)
	case strings.HasPrefix(path, "issues/"):
		p.sticky, _ = in["body"].(string)
		reply(map[string]any{"id": 1})
	case r.URL.Path == "/graphql":
		p.serveGraphQL(in, reply)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (p *movingPR) serveGraphQL(in map[string]any, reply func(any)) {
	query, _ := in["query"].(string)
	vars, _ := in["variables"].(map[string]any)
	if strings.Contains(query, "resolveReviewThread(") {
		for _, c := range p.comments {
			if fmt.Sprint("T", c.id) == vars["threadId"] {
				c.resolved = true
			}
		}
		reply(map[string]any{"data": map[string]any{"resolveReviewThread": map[string]any{"thread": map[string]any{"isResolved": true}}}})
		return
	}
	nodes := []map[string]any{}
	for _, c := range p.comments {
		nodes = append(nodes, map[string]any{
			"id": fmt.Sprint("T", c.id), "isResolved": c.resolved,
			"comments": map[string]any{"nodes": []map[string]any{{
				"databaseId": c.id, "body": c.body, "path": c.path, "line": c.line,
				"author": map[string]any{"login": "cite[bot]"},
			}}},
		})
	}
	reply(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": map[string]any{"nodes": nodes}}}}})
}

// review runs `cite review --pr` once and returns the check run's conclusion
// and what the run printed.
func (p *movingPR) review() (conclusion, stdout string) {
	p.t.Helper()
	p.reviewed = nil
	before := len(p.conclusions)
	st := mustSettings(p.t, writeFiles(p.t, "cite.yml", "require_parameters: false\nverify: false\nrelated_code: false\npr_context: off\n")...)
	stdout = captureStdout(p.t, func() {
		_ = reviewPR("octo/hello#7", st, nil, false, false, true, model.StructuredOutputResponseFormat, nil, defaultReviewerID)
	})
	if len(p.conclusions) != before+1 {
		p.t.Fatalf("the run concluded %d check run(s), want 1\n%s", len(p.conclusions)-before, stdout)
	}
	return p.conclusions[before], stdout
}

// savedState decodes the state block of the pinned comment.
func (p *movingPR) savedState() stickyState {
	p.t.Helper()
	_, rest, ok := strings.Cut(p.sticky, "<!-- cite-state=")
	blob, _, closed := strings.Cut(rest, " -->")
	raw, err := base64.StdEncoding.DecodeString(blob)
	var st stickyState
	if !ok || !closed || err != nil || json.Unmarshal(raw, &st) != nil {
		p.t.Fatalf("no readable state in the pinned comment: %.120q", p.sticky)
	}
	return st
}

func (p *movingPR) openComments() int {
	n := 0
	for _, c := range p.comments {
		if !c.resolved {
			n++
		}
	}
	return n
}

// A push that lands while the model is reading must not move the finding:
// GitHub anchors a review that names no commit at the newest head, where the
// quoted text may no longer exist.
func TestPushDuringReviewKeepsTheFindingOnTheReviewedCommit(t *testing.T) {
	p := newMovingPR(t, map[string]string{"data.json": badData})
	reviewedHead := p.head()
	p.duringModel = func() { p.push(map[string]string{"data.json": goodData}) }

	p.review()
	if len(p.comments) != 1 {
		t.Fatalf("posted %d comment(s), want 1", len(p.comments))
	}
	if got := p.comments[0].commit; got != reviewedHead {
		t.Errorf("the review was posted with commit_id %q, want the reviewed head %q", got, reviewedHead)
	}

	if got := p.checkHeads[0]; got != reviewedHead {
		t.Errorf("the verdict landed on %q, want the reviewed head %q", got, reviewedHead)
	}

	// The corrected head is re-reviewed, passes, and closes the thread.
	if conclusion, out := p.review(); conclusion != "success" {
		t.Errorf("the corrected head concluded %q, want success\n%s", conclusion, out)
	}
	if n := p.openComments(); n != 0 {
		t.Errorf("%d thread(s) still open on the corrected head, want 0", n)
	}
}

// A force push during the review removes the reviewed commit. GitHub then
// refuses the review, and the run must say so on its own check run rather than
// post the old quotes on the new head.
func TestForcePushDuringReviewFailsVisiblyAndPostsNothing(t *testing.T) {
	p := newMovingPR(t, map[string]string{"data.json": badData})
	reviewedHead := p.head()
	p.duringModel = func() {
		p.removed[reviewedHead] = true
		p.push(map[string]string{"data.json": goodData})
	}

	conclusion, out := p.review()
	if conclusion != "failure" || !strings.Contains(out, "no longer part of the pull request") {
		t.Errorf("concluded %q without naming the cause\n%s", conclusion, out)
	}
	if len(p.comments) != 0 {
		t.Errorf("posted %d comment(s) from a commit that left the pull request, want 0", len(p.comments))
	}
	if got := p.checkHeads[0]; got != reviewedHead {
		t.Errorf("the verdict landed on %q, want the reviewed head %q", got, reviewedHead)
	}
	if conclusion, out := p.review(); conclusion != "success" {
		t.Errorf("the corrected head concluded %q, want success\n%s", conclusion, out)
	}
}

// The same force push must not turn green when the verdict was a pass: the
// notes the review carried never reached a reader.
func TestForcePushDuringReviewIsNotAPassWhenOnlyNotesWereLost(t *testing.T) {
	p := newMovingPR(t, map[string]string{"data.json": badData})
	p.confidence = "likely" // a note, never a block
	reviewedHead := p.head()
	p.duringModel = func() {
		p.removed[reviewedHead] = true
		p.push(map[string]string{"data.json": goodData})
	}
	if conclusion, out := p.review(); conclusion != "failure" {
		t.Errorf("concluded %q with the review unpublished, want failure\n%s", conclusion, out)
	}
}

// A push that lands between reading the pull request and listing its files
// would mix two commits in one review. The run stops and says so, and the
// push's own run reviews the new head.
func TestPushBeforeFileListingStopsTheRun(t *testing.T) {
	p := newMovingPR(t, map[string]string{"data.json": badData})
	p.afterGetPR = func() { p.push(map[string]string{"data.json": goodData}) }

	conclusion, out := p.review()
	if conclusion != "failure" || !strings.Contains(out, "the head moved from") {
		t.Errorf("concluded %q without saying the head moved\n%s", conclusion, out)
	}
	if len(p.comments) != 0 || len(p.reviewed) != 0 {
		t.Errorf("posted %d comment(s) and reviewed %v, want nothing from a mix of two commits", len(p.comments), p.reviewed)
	}
	if conclusion, out := p.review(); conclusion != "success" {
		t.Errorf("the corrected head concluded %q, want success\n%s", conclusion, out)
	}
}

// The branch is pushed and then set back while the files are listed, so the
// head looks unmoved and the list is another commit's. The saved state must not
// pair the text that was read with the other commit's blob.
func TestStateNeverPairsAFindingWithABlobThatWasNotRead(t *testing.T) {
	p := newMovingPR(t, map[string]string{"data.json": badData})
	p.afterGetPR = func() { p.push(map[string]string{"data.json": goodData}) }
	p.afterListing = func() { p.heads = p.heads[:1] }

	p.review()
	if st := p.savedState(); len(st.BlobSHAs) != 0 {
		t.Errorf("the saved state pairs the old text's finding with the new blob: %v", st.BlobSHAs)
	}
}

// A saved finding quotes text that the head does not contain, though the state
// says this very blob was reviewed. The run drops the finding, logs it, and
// reviews the file again.
func TestSavedFindingWithAGoneQuoteIsReviewedAgainNotCarried(t *testing.T) {
	for _, tc := range []struct {
		name, content, conclusion string
		reviewed, dropped         bool
	}{
		{"the quote is gone", goodData, "success", true, true},
		{"the quote stands", badData, "failure", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newMovingPR(t, map[string]string{"data.json": tc.content})
			raw, err := json.Marshal(stickyState{
				BlobSHAs: map[string]string{"data.json": gitBlobSHA([]byte(tc.content))},
				Findings: []threadFinding{{
					Fingerprint: "abcd12345678", Path: "data.json", Category: model.CategoryLogicInversion,
					Title: "The status value is wrong", Blocks: true,
					Evidence: []model.Evidence{{Line: 3, Quote: badQuote}},
				}},
				DeltaSafe: true, HeadSHA: p.head(), MergeBaseSHA: sha(0),
			})
			if err != nil {
				t.Fatal(err)
			}
			p.sticky = "<!-- cite-state=" + base64.StdEncoding.EncodeToString(raw) + " -->\n" + stickyMarker + "\n"

			conclusion, out := p.review()
			if conclusion != tc.conclusion {
				t.Errorf("concluded %q, want %s\n%s", conclusion, tc.conclusion, out)
			}
			if got := len(p.reviewed) > 0; got != tc.reviewed {
				t.Errorf("file reviewed again = %v, want %v", got, tc.reviewed)
			}
			if got := strings.Contains(out, "reason="+string(model.DropQuoteGone)); got != tc.dropped {
				t.Errorf("drop logged = %v, want %v\n%s", got, tc.dropped, out)
			}
		})
	}
}

// A read that fails proves nothing about the quoted text, so the thread stays.
func TestThreadStaysOpenWhenItsFileCannotBeRead(t *testing.T) {
	p := newMovingPR(t, map[string]string{"data.json": badData})
	p.review()
	p.push(map[string]string{"data.json": badData, "other.json": goodData})
	p.unreadable["data.json"] = true
	p.review()
	if n := p.openComments(); n != 1 {
		t.Errorf("%d thread(s) open after a failed read, want the 1 that was there", n)
	}
}
