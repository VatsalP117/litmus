package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/github"
)

const pubDiff = `diff --git a/src/a.ts b/src/a.ts
--- a/src/a.ts
+++ b/src/a.ts
@@ -1,3 +1,4 @@
 export function f() {
-  return 1;
+  const x = 1;
+  return x;
 }
`

func pubFixture(t *testing.T) ([]core.FileDiff, *core.ReviewReport) {
	t.Helper()
	diffs, err := git.ParseUnified(strings.NewReader(pubDiff))
	if err != nil {
		t.Fatal(err)
	}
	rep := &core.ReviewReport{
		BaseRef: strings.Repeat("b", 40),
		Findings: []core.Finding{
			{ID: "p1", Analyzer: "openpr", Grade: core.GradeProven, Severity: core.SeverityHigh, File: "src/a.ts",
				StartLine: 2, EndLine: 3, Title: "Patch me", Body: "body", Proof: "has ``` fence inside",
				Suggestion: "  return 1;", ReplacesLines: true},
			{ID: "o1", Analyzer: "invariants", Grade: core.GradeObserved, Severity: core.SeverityMedium, File: "src/a.ts",
				StartLine: 1, EndLine: 4, Title: "Whole function", Body: "b", Suggestion: "add a test"},
			{ID: "x1", Analyzer: "openpr", Grade: core.GradeProven, Severity: core.SeverityHigh, File: "src/other.ts",
				StartLine: 9, EndLine: 9, Title: "Off diff", Body: "elsewhere", Proof: "p"},
		},
		UnverifiedIDs: []string{"o1"},
		SummaryLines:  []string{"note one"},
		Stats:         core.ReviewStats{OpenPRsChecked: 3, FindingsRaw: 4, FindingsDropped: 1},
	}
	return diffs, rep
}

func TestBuildReviewPlacement(t *testing.T) {
	diffs, rep := pubFixture(t)
	p := &GitHubPublisher{PR: 1, CommitSHA: strings.Repeat("c", 40), Diffs: diffs, PathPrefix: "web"}
	req := p.BuildReview(rep, nil)

	if req.Event != "COMMENT" || req.CommitID != p.CommitSHA || len(req.Comments) != 2 {
		t.Fatalf("review: %+v", req)
	}
	patch, whole := req.Comments[0], req.Comments[1]
	// Exact range + replacement => multi-line suggestion block.
	if patch.Path != "web/src/a.ts" || patch.StartLine != 2 || patch.Line != 3 || patch.Side != "RIGHT" || patch.StartSide != "RIGHT" {
		t.Errorf("patch placement: %+v", patch)
	}
	if !strings.Contains(patch.Body, "```suggestion\n  return 1;\n```") {
		t.Errorf("patch body lacks suggestion block:\n%s", patch.Body)
	}
	if !strings.Contains(patch.Body, "````text\nhas ``` fence inside\n````") {
		t.Errorf("proof fence not escaped:\n%s", patch.Body)
	}
	// No replacement => single-line comment at the range start, suggestion as plain code.
	if whole.StartLine != 0 || whole.Line != 1 || strings.Contains(whole.Body, "```suggestion") {
		t.Errorf("whole-function placement: %+v", whole)
	}
	if !strings.Contains(whole.Body, "Not cross-examined") {
		t.Errorf("unverified finding not marked:\n%s", whole.Body)
	}
	for _, c := range req.Comments {
		if !fingerprintRE.MatchString(c.Body) {
			t.Errorf("comment without fingerprint: %s", c.Body)
		}
	}
	// Off-diff finding goes to the body with a root-relative path.
	if !strings.Contains(req.Body, "Findings outside the diff** (1)") || !strings.Contains(req.Body, "`web/src/other.ts:9`") {
		t.Errorf("body lacks off-diff finding:\n%s", req.Body)
	}
	if !strings.Contains(req.Body, "note one") || !strings.Contains(req.Body, summaryMarker(p.CommitSHA)) {
		t.Errorf("body:\n%s", req.Body)
	}
}

func TestCardIsAtMostTenLines(t *testing.T) {
	for _, n := range []int{0, 1, 5, 6, 40} {
		rep := &core.ReviewReport{}
		for i := 0; i < n; i++ {
			rep.Findings = append(rep.Findings, core.Finding{ID: fmt.Sprint(i), Grade: core.GradeInferred,
				Severity: core.SeverityLow, File: "f.ts", StartLine: i, Title: "t\nwith newline"})
		}
		card := Card(rep, strings.Repeat("c", 40))
		if len(card) > MaxCardLines {
			t.Errorf("%d findings: card has %d lines", n, len(card))
		}
		for _, l := range card {
			if strings.Contains(l, "\n") {
				t.Errorf("card line contains a newline: %q", l)
			}
		}
	}
	_, rep := pubFixture(t)
	card := strings.Join(Card(rep, strings.Repeat("c", 40)), "\n")
	for _, s := range []string{"3 findings (2 PROVEN · 1 OBSERVED)", "open PRs merged: 3", "`cccccccccccc`"} {
		if !strings.Contains(card, s) {
			t.Errorf("card lacks %q:\n%s", s, card)
		}
	}
}

func TestBuildReviewSkipsPostedFingerprints(t *testing.T) {
	diffs, rep := pubFixture(t)
	p := &GitHubPublisher{CommitSHA: "c", Diffs: diffs}
	req := p.BuildReview(rep, map[string]bool{Fingerprint(rep.Findings[0]): true, Fingerprint(rep.Findings[2]): true})
	if len(req.Comments) != 1 || !strings.Contains(req.Comments[0].Body, "Whole function") {
		t.Fatalf("comments: %+v", req.Comments)
	}
	if strings.Contains(req.Body, "outside the diff") || !strings.Contains(req.Body, "2 finding(s) unchanged") {
		t.Errorf("body:\n%s", req.Body)
	}
}

func TestPublishFallsBackWhenInlineRejected(t *testing.T) {
	diffs, rep := pubFixture(t)
	var posts []github.ReviewRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing token")
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `[]`)
		case http.MethodPost:
			var req github.ReviewRequest
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			posts = append(posts, req)
			if len(req.Comments) > 0 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"message":"Unprocessable Entity","errors":["Line could not be resolved"]}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":1}`)
		}
	}))
	defer srv.Close()
	p := &GitHubPublisher{Client: &github.Client{BaseURL: srv.URL, Token: "tok", Owner: "o", Repo: "r", HTTP: srv.Client()},
		PR: 3, CommitSHA: "c", Diffs: diffs}
	if err := p.Publish(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 2 || len(posts[1].Comments) != 0 || !strings.Contains(posts[1].Body, "Findings outside the diff** (3)") {
		t.Fatalf("fallback not applied: %+v", posts)
	}
}

func TestPublishDryRun(t *testing.T) {
	diffs, rep := pubFixture(t)
	var out bytes.Buffer
	p := &GitHubPublisher{CommitSHA: "c", Diffs: diffs, DryRun: &out}
	if err := p.Publish(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	var req github.ReviewRequest
	if err := json.Unmarshal(out.Bytes(), &req); err != nil || len(req.Comments) != 2 {
		t.Fatalf("dry run output: %v\n%s", err, out.String())
	}
}

func TestSuggestedFileAndFixHint(t *testing.T) {
	f := core.Finding{ID: "mutation:x", Analyzer: "mutation", Grade: core.GradeProven, Severity: core.SeverityMedium,
		File: "src/a.ts", StartLine: 1, EndLine: 1, Title: "t", Body: "b",
		Suggestion: "test('x', () => {});", SuggestionFile: "test/litmus-kill-1.test.ts"}
	body := commentBody(f, false, false, Fingerprint(f))
	for _, want := range []string{"**Suggested file** `test/litmus-kill-1.test.ts`", "Reply `@litmus fix`"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if got := FingerprintsIn(body); len(got) != 1 || got[0] != Fingerprint(f) {
		t.Errorf("FingerprintsIn = %q", got)
	}
	obs := core.Finding{ID: "inv", Grade: core.GradeObserved, Title: "t"}
	if strings.Contains(commentBody(obs, false, false, Fingerprint(obs)), "@litmus fix") {
		t.Error("OBSERVED findings without a patch should not advertise @litmus fix")
	}
}
