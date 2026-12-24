package main

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/elecnix/cite/internal/gate"
	"github.com/elecnix/cite/internal/githubclient"
	"github.com/elecnix/cite/internal/model"
	"github.com/elecnix/cite/internal/publisher"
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
	st, err := op.resolve(givenFlags(fs))
	if err != nil {
		t.Fatal(err)
	}
	out := captureStdout(t, st.apply)
	// The settings live for the life of the process; drop them after the test.
	t.Cleanup(func() { (&settings{}).apply() })
	return out
}

// publishedBodies runs the two writers that carry a run's error text to GitHub
// and returns everything they sent, the state blob left out.
func publishedBodies(t *testing.T) string {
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
		sent.WriteString(payload.Output.Summary + "\n")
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

	cause := `HTTP 404: the endpoint at ` + privateBaseURL + ` does not serve model "` + privateModel +
		`"; ` + privateFallback + ` failed too: dial tcp: lookup gateway.internal.example`
	rec := &model.RunRecord{
		Model:         privateModel,
		HeadSHA:       "59a5c93",
		Verdict:       model.VerdictCouldNotEvaluate,
		VerdictReason: cause,
		Files:         []model.FileOutcome{{Path: "a.go", State: model.FileErrored, Reason: cause}},
	}
	captureStdout(t, func() {
		writeSticky(context.Background(), c, 7, stickyMarker, rec, publisher.DismissalLedger{}, nil, nil)
		_ = concludeFailure(context.Background(), c, 1, false, gate.Options{}, model.VerdictCouldNotEvaluate, cause)
	})
	return sent.String()
}

// Issue #246: with a display name set, nothing Cite posts names the model or
// the gateway that serves it.
func TestModelDisplayNameReplacesModelIDOnPublicSurfaces(t *testing.T) {
	applyModelSettings(t, "Team reviewer")
	sent := publishedBodies(t)
	for _, private := range []string{privateModel, privateFallback, "gateway.internal.example"} {
		if strings.Contains(sent, private) {
			t.Errorf("published text names %q:\n%s", private, sent)
		}
	}
	if want := "Last run: Team reviewer on 59a5c93."; !strings.Contains(sent, want) {
		t.Errorf("published text lacks %q:\n%s", want, sent)
	}
}

// The check run of a completed review prints the model on its cost line.
func TestModelDisplayNameOnTheCheckRunSummary(t *testing.T) {
	applyModelSettings(t, "Team reviewer")
	rec := &model.RunRecord{
		Model:        privateModel,
		Usage:        model.Usage{InputTokens: 10},
		ContextError: privateModel + " timed out",
	}
	_, summary := checkRunPayload(rec, model.VerdictPass, "ok")
	if strings.Contains(summary, privateModel) || !strings.Contains(summary, "· Team reviewer ·") {
		t.Errorf("check run summary:\n%s", summary)
	}
	if rec.Model != privateModel {
		t.Errorf("the run record lost the real model id: %q", rec.Model)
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

// A repository that sets no display name sees no change.
func TestNoModelDisplayNameChangesNothing(t *testing.T) {
	if out := applyModelSettings(t, ""); out != "" {
		t.Errorf("unexpected output without a display name:\n%s", out)
	}
	sent := publishedBodies(t)
	for _, want := range []string{"Last run: " + privateModel + " on 59a5c93.", privateBaseURL} {
		if !strings.Contains(sent, want) {
			t.Errorf("published text lacks %q:\n%s", want, sent)
		}
	}
}
