package main

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/elecnix/cite/internal/config"
	"github.com/elecnix/cite/internal/gate"
	"github.com/elecnix/cite/internal/githubclient"
	"github.com/elecnix/cite/internal/model"
	"github.com/elecnix/cite/internal/publisher"
	"github.com/elecnix/cite/internal/reviewer"
	"github.com/elecnix/cite/internal/scope"
)

const (
	privateModel    = "internal-model-x"
	privateFallback = "internal-model-y"
	privateBaseURL  = "https://gateway.internal.example/v1"
)

// applyModelSettings resolves and applies the settings of a run against a
// private gateway, and returns what that wrote to stdout.
func applyModelSettings(t *testing.T, displayName string) string {
	t.Helper()
	chdirTempWithFile(t, "x.txt", "x\n")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("MODEL_ID", privateModel)
	t.Setenv("CITE_FALLBACK_MODELS", privateFallback)
	t.Setenv("MODEL_BASE_URL", privateBaseURL)
	t.Setenv("CITE_MODEL_DISPLAY_NAME", displayName)
	t.Setenv("GITHUB_ACTIONS", "true")
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	op := newOperatorFlags(fs, groupConfig|groupEndpoint)
	var st *settings
	var err error
	out := captureStderr(t, func() { st, err = op.resolve(givenFlags(fs)) })
	if err != nil {
		t.Fatal(err)
	}
	st.apply()
	// The settings live for the life of the process; drop them after the test.
	t.Cleanup(func() { (&settings{}).apply() })
	return out
}

// gatewayFailure reviews one file against a gateway that answers every call
// with a long 404, and returns the record the gate judged. Cite's own hint after
// the gateway's text adds the model id, and the length of that text puts the cut
// of the file's Detail inside the id.
func gatewayFailure(t *testing.T, id string) *model.RunRecord {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"` + strings.Repeat("no route ", 14) + `"}}`))
	}))
	t.Cleanup(srv.Close)
	diff, err := scope.ParseUnifiedDiff("diff --git a/pkg/encoder.go b/pkg/encoder.go\n--- a/pkg/encoder.go\n+++ b/pkg/encoder.go\n@@ -1 +1 @@\n-a\n+b\n")
	if err != nil {
		t.Fatal(err)
	}
	manifest := scope.ManifestFromDiff(diff)
	cfg := config.Default()
	r := reviewer.New(reviewer.Options{
		Cfg:    cfg,
		Client: &model.OpenAICompatClient{BaseURL: srv.URL + "/v1", APIKey: "k", Model: id},
		Logger: func(string, ...any) {},
	})
	rec, err := r.Run(context.Background(), reviewer.Inputs{
		Manifest:  manifest,
		Diffs:     map[string]*scope.DiffFile{"pkg/encoder.go": diff.Files[0]},
		PostImage: map[string][]byte{"pkg/encoder.go": []byte("b\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec.Coverage = scope.ComputeCoverage(rec.Files, len(manifest))
	rec.Verdict, rec.VerdictReason = gate.Decide(rec, cfg, gate.Options{})
	if detail := rec.Files[0].Detail; !strings.Contains(detail, "internal-mo") {
		t.Fatalf("the fixture's error does not reach the model id: %q", detail)
	}
	return rec
}

// unreachable is the record of a run whose gateway did not answer, carrying the
// transport's own error, which names an address no setting does.
func unreachable(t *testing.T, id string) *model.RunRecord {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	client := &model.OpenAICompatClient{BaseURL: srv.URL + "/v1", APIKey: "k", Model: id}
	_, err := client.Complete(context.Background(), model.CompletionRequest{System: "s", User: "u"})
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("want a transport error naming the address, got %v", err)
	}
	rec := &model.RunRecord{
		Model:    id,
		Samples:  1,
		Coverage: model.Coverage{APIFiles: 1, Errored: 1},
		Files:    []model.FileOutcome{{Path: "pkg/encoder.go", State: model.FileErrored, Reason: "model_error", Detail: err.Error()}},
	}
	rec.Verdict, rec.VerdictReason = gate.Decide(rec, config.Default(), gate.Options{})
	return rec
}

// publishedBodies runs the writers that carry a run to GitHub and returns
// everything they sent, the state blob left out.
func publishedBodies(t *testing.T, rec *model.RunRecord) string {
	t.Helper()
	var sent strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Body   string `json:"body"`
			Output struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
			} `json:"output"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		for _, line := range strings.Split(payload.Body, "\n") {
			if !strings.HasPrefix(line, "<!-- cite-state=") {
				sent.WriteString(line + "\n")
			}
		}
		sent.WriteString(payload.Output.Title + "\n" + payload.Output.Summary + "\n")
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	t.Cleanup(srv.Close)
	c := githubclient.New("token", srv.URL, nil).WithRepo("o", "r")
	captureStdout(t, func() {
		writeSticky(context.Background(), c, 7, stickyMarker, rec, publisher.DismissalLedger{}, nil, nil)
		title, summary := checkRunPayload(rec, rec.Verdict, rec.VerdictReason)
		_ = c.ConcludeCheckRun(context.Background(), 1, "failure", title, summary)
		_ = concludeFailure(context.Background(), c, 1, false, gate.Options{}, model.VerdictCouldNotEvaluate,
			"publish failed: "+privateBaseURL+" "+privateModel)
	})
	return sent.String()
}

// Issue #246: with a display name set, nothing Cite posts names the model or
// the gateway that serves it, however the failure spells them.
func TestModelDisplayNameReplacesModelIDOnPublicSurfaces(t *testing.T) {
	long := "vendor/" + strings.Repeat("internal-model-x-", 6)
	for name, run := range map[string]func(*testing.T, string) *model.RunRecord{"long 404": gatewayFailure, "connection refused": unreachable} {
		t.Run(name, func(t *testing.T) {
			applyModelSettings(t, "Team reviewer")
			rec := run(t, long)
			rec.ContextError = privateModel + " timed out"
			rec.Usage.InputTokens = 10
			sent := publishedBodies(t, rec)
			for _, private := range []string{"internal-mo", "127.0.0.1", "gateway.internal"} {
				if strings.Contains(sent, private) {
					t.Errorf("published text names %q:\n%s", private, sent)
				}
			}
			for _, want := range []string{"Last run: Team reviewer on", "· Team reviewer ·", "pkg/encoder.go (", withheld} {
				if !strings.Contains(sent, want) {
					t.Errorf("published text lacks %q:\n%s", want, sent)
				}
			}
			if rec.Model != long || rec.Files[0].Detail == "" {
				t.Errorf("the run record lost the real id or the error: %+v", rec)
			}
		})
	}
}

// A command that stops on an invalid configuration has masked the ids first.
func TestModelDisplayNameMasksWhenTheConfigIsInvalid(t *testing.T) {
	chdirTempWithFile(t, "bad.yml", "gate: nonsense\n")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("MODEL_ID", privateModel)
	t.Setenv("CITE_MODEL_DISPLAY_NAME", "Team reviewer")
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	op := newOperatorFlags(fs, groupConfig|groupEndpoint)
	if err := op.config.addArgument("bad.yml"); err != nil {
		t.Fatal(err)
	}
	var err error
	out := captureStderr(t, func() { _, err = op.resolve(nil) })
	if err == nil || !strings.Contains(out, "::add-mask::"+privateModel+"\n") {
		t.Errorf("err %v, output %q", err, out)
	}
}

// The job log is covered by the runner's own masking.
func TestModelDisplayNameMasksTheJobLog(t *testing.T) {
	out := applyModelSettings(t, "Team reviewer")
	for _, private := range []string{privateModel, privateFallback, privateBaseURL, "gateway.internal.example"} {
		if want := "::add-mask::" + private + "\n"; !strings.Contains(out, want) {
			t.Errorf("no mask for %q in:\n%s", private, out)
		}
	}
}

// Ids the configuration names are masked too, and a configuration that does not
// load leaves the variables' ids private.
func TestModelDisplayNameMasksConfiguredAndUnloadedIDs(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	s := &settings{ModelDisplayName: "Team reviewer", Config: &config.Loaded{Config: config.Default()}}
	s.Config.Config.Fallback = []string{privateFallback}
	s.Config.Config.Roles = map[model.Role]config.RoleSpec{model.RoleContext: {Model: privateModel}}
	out := captureStderr(t, func() { maskJobLog(s) })
	for _, private := range []string{privateModel, privateFallback} {
		if !strings.Contains(out, "::add-mask::"+private+"\n") {
			t.Errorf("no mask for %q in:\n%s", private, out)
		}
	}
	t.Setenv("MODEL_ID", privateModel)
	t.Setenv("CITE_MODEL_DISPLAY_NAME", "Team reviewer")
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	op := newOperatorFlags(fs, groupEndpoint)
	var st *settings
	out = captureStderr(t, func() { st = op.unloaded(nil) })
	if st.ModelDisplayName == "" || !strings.Contains(out, "::add-mask::"+privateModel+"\n") {
		t.Errorf("unloaded settings: %+v, output %q", st, out)
	}
}

func TestActionPassesModelDisplayName(t *testing.T) {
	action, err := os.ReadFile("../../action.yml")
	if err != nil {
		t.Fatal(err)
	}
	if want := "CITE_MODEL_DISPLAY_NAME: ${{ inputs.model_display_name }}"; !strings.Contains(string(action), want) {
		t.Errorf("action.yml lacks %q", want)
	}
}

// A repository that sets no display name sees no change.
func TestNoModelDisplayNameChangesNothing(t *testing.T) {
	if out := applyModelSettings(t, ""); strings.Contains(out, "::add-mask::") {
		t.Errorf("unexpected output without a display name:\n%s", out)
	}
	rec := gatewayFailure(t, privateModel)
	sent := publishedBodies(t, rec)
	for _, want := range []string{"Last run: " + privateModel + " on", rec.Files[0].Detail, "publish failed: " + privateBaseURL} {
		if !strings.Contains(sent, want) {
			t.Errorf("published text lacks %q:\n%s", want, sent)
		}
	}
}
