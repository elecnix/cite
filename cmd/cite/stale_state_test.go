package main

// Unit tests for the saved state's side of issue #237: which files a later run
// may treat as already reviewed, and which saved findings it may carry.

import (
	"strings"
	"testing"

	"github.com/elecnix/cite/internal/githubclient"
	"github.com/elecnix/cite/internal/model"
	"github.com/elecnix/cite/internal/scope"
)

// carryFrom runs the steps reviewPR takes on a saved state whose one finding,
// on data.json, quotes quote, when the head's data.json holds content and the
// state claims that very blob was reviewed.
func carryFrom(t *testing.T, content, quote string, post map[string][]byte) (rec *model.RunRecord, unchanged map[string]bool) {
	t.Helper()
	sha := gitBlobSHA([]byte(content))
	prev := &stickyState{
		BlobSHAs: map[string]string{"data.json": sha},
		Findings: []threadFinding{{
			Fingerprint: "abcd12345678", Path: "data.json", Category: model.CategoryLogicInversion,
			Title: "The status value is wrong", Evidence: []model.Evidence{{Line: 3, Quote: quote}}, Blocks: true,
		}},
	}
	extras := map[string]githubclient.FileExtra{"data.json": {BlobSHA: sha}}
	entries := []scope.ManifestEntry{{Path: "data.json", Status: "A"}}
	df, err := scope.ParseFilePatch("data.json", "A", "@@ -0,0 +1,4 @@\n+"+strings.Join(strings.Split(strings.TrimSuffix(content, "\n"), "\n"), "\n+"))
	if err != nil {
		t.Fatal(err)
	}

	rec = &model.RunRecord{}
	rec.Drops = forgetStaleFiles(prev, extras, post)
	unchanged = unchangedFiles(entries, extras, prev)
	var toReview []string
	if !unchanged["data.json"] {
		toReview = []string{"data.json"}
	}
	carryIntoRecord(rec, prev, toReview, map[string]bool{"data.json": true},
		map[string]*scope.DiffFile{"data.json": df}, carryBlockingSet(nil))
	return rec, unchanged
}

func TestSavedFindingWhoseQuoteIsGoneIsDroppedAndTheFileReviewedAgain(t *testing.T) {
	rec, unchanged := carryFrom(t, goodData, badQuote, map[string][]byte{"data.json": []byte(goodData)})
	if len(rec.Findings) != 0 {
		t.Errorf("carried %d finding(s) quoting text the head does not hold, want 0", len(rec.Findings))
	}
	if unchanged["data.json"] {
		t.Error("the file is skipped as already reviewed; dropping its finding needs a new review")
	}
	if len(rec.Drops) != 1 || rec.Drops[0].Reason != model.DropQuoteGone {
		t.Errorf("drops = %+v, want one %s", rec.Drops, model.DropQuoteGone)
	}
}

// Everything short of proof that the quote is gone keeps the finding and its
// block.
func TestSavedFindingStaysUnlessItsQuoteIsProvenGone(t *testing.T) {
	nbsp := strings.Replace(badData, `"status": `, "\"status\":\u00a0", 1)
	for _, c := range []struct {
		name, content, quote string
		post                 map[string][]byte
	}{
		{"the quote stands", badData, badQuote, map[string][]byte{"data.json": []byte(badData)}},
		{"only case and punctuation differ", strings.ToUpper(badData), badQuote, map[string][]byte{"data.json": []byte(strings.ToUpper(badData))}},
		{"the quote is elided", badData, `"id": 7 ... pending_review_by_nobody`, map[string][]byte{"data.json": []byte(badData)}},
		{"the file has a non-breaking space", nbsp, badQuote, map[string][]byte{"data.json": []byte(nbsp)}},
		{"the file could not be read", goodData, badQuote, map[string][]byte{}},
		{"the content is not the head's blob", goodData, badQuote, map[string][]byte{"data.json": {}}},
		{"the quote is only punctuation", goodData, "***", map[string][]byte{"data.json": []byte(goodData)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec, unchanged := carryFrom(t, c.content, c.quote, c.post)
			if len(rec.Findings) != 1 || !rec.Findings[0].Blocks {
				t.Errorf("findings = %+v, want the one saved finding, still blocking", rec.Findings)
			}
			if !unchanged["data.json"] || len(rec.Drops) != 0 {
				t.Errorf("unchanged=%v drops=%+v, want the file left alone", unchanged, rec.Drops)
			}
		})
	}
}

func TestSpanGoneReadsAnElidedQuoteAsTheReviewerDoes(t *testing.T) {
	if spanGone(t, []model.Evidence{{Line: 2, Quote: `"id": 7 ... pending_review_by_nobody`}}, badData) {
		t.Error("an elided quote whose parts still stand in order counts as gone")
	}
}

// The text moved down a line, and its file uses a non-breaking space.
func TestSpanGoneFindsAMovedQuoteAcrossANonBreakingSpace(t *testing.T) {
	moved := "\n\n" + strings.Replace(badData, `"status": `, "\"status\":\u00a0", 1)
	if spanGone(t, []model.Evidence{{Line: 3, Quote: badQuote}}, moved) {
		t.Error("a quote that only moved counts as gone")
	}
}

func TestReviewedSHAsKeepsOnlyTheBlobsThatWereRead(t *testing.T) {
	got := reviewedSHAs(
		map[string]string{"same": gitBlobSHA([]byte("a\n")), "moved": gitBlobSHA([]byte("new\n")), "unread": gitBlobSHA([]byte("b\n"))},
		map[string][]byte{"same": []byte("a\n"), "moved": []byte("old\n")})
	if len(got) != 1 || got["same"] == "" {
		t.Errorf("kept %v, want only the file whose content was read", got)
	}
}
