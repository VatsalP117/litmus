package publisher

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
)

func TestGitHubPublisherPositionsSuggestionsAndSummaryCard(t *testing.T) {
	rawDiff := `diff --git a/src/routes/refund.ts b/src/routes/refund.ts
new file mode 100644
--- /dev/null
+++ b/src/routes/refund.ts
@@ -0,0 +1,5 @@
+import { billingService, Request, Response } from "../lib/auth.js";
+export function handleRefund(req: Request): Response {
+  const amount = Number(req.body.amount ?? 0);
+  return { status: 200, json: billingService.refund("1", amount) };
+}
`
	diffs, err := git.ParseUnifiedDiff(rawDiff)
	if err != nil {
		t.Fatal(err)
	}

	var received GitHubReviewPayload
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode review payload: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id": 123}`))
	}))
	defer srv.Close()

	pub := &GitHubPublisher{
		Owner:     "acme",
		Repo:      "billing",
		PRNumber:  42,
		CommitSHA: "abc123",
		Token:     "ghp_test",
		BaseURL:   srv.URL,
		Diffs:     diffs,
	}

	report := &core.ReviewReport{
		BaseRef: "main",
		HeadRef: "HEAD",
		Findings: []core.Finding{
			{
				ID:         "inv-1",
				Analyzer:   "invariants",
				Grade:      core.GradeObserved,
				Severity:   core.SeverityHigh,
				File:       "src/routes/refund.ts",
				StartLine:  2,
				Title:      "Missing requireAuth()",
				Body:       "Omits auth guard.",
				Proof:      "5/6 sibling routes call requireAuth()",
				Suggestion: "export function handleRefund(req: Request): Response {\n  const userId = requireAuth(req);",
			},
			{
				ID:        "openpr-1",
				Analyzer:  "openpr",
				Grade:     core.GradeProven,
				Severity:  core.SeverityHigh,
				File:      "src/invoice.ts", // not in current PR diff -> goes into summary card!
				StartLine: 3,
				Title:     "Clean-merge collision with pr-42",
				Body:      "Breaks tsc.",
				Proof:     "src/invoice.ts(3,10): error TS2554",
			},
		},
		Stats: core.ReviewStats{
			Duration:       250 * time.Millisecond,
			OpenPRsChecked: 2,
		},
	}

	if err := pub.Publish(context.Background(), report); err != nil {
		t.Fatalf("Publish error: %v", err)
	}

	if gotPath != "/repos/acme/billing/pulls/42/reviews" {
		t.Fatalf("unexpected endpoint: %q", gotPath)
	}
	if gotAuth != "Bearer ghp_test" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if len(received.Comments) != 1 {
		t.Fatalf("expected 1 inline comment, got %d: %+v", len(received.Comments), received.Comments)
	}
	if received.Comments[0].Position != 2 {
		t.Fatalf("expected exact GitHub diff position 2 for line 2, got %d", received.Comments[0].Position)
	}
	if !strings.Contains(received.Comments[0].Body, "```suggestion") {
		t.Fatalf("expected suggestion block in comment body: %s", received.Comments[0].Body)
	}
	summaryLines := strings.Split(received.Body, "\n")
	if len(summaryLines) > 10 {
		t.Fatalf("expected summary card <= 10 lines, got %d:\n%s", len(summaryLines), received.Body)
	}
	if !strings.Contains(received.Body, "src/invoice.ts:3") {
		t.Fatalf("expected unanchored openpr finding in summary card:\n%s", received.Body)
	}
}
