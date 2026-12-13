package publisher

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
)

func TestTerminalPublisher(t *testing.T) {
	tests := []struct {
		name   string
		report core.ReviewReport
		want   []string
	}{
		{
			name:   "empty",
			report: core.ReviewReport{BaseRef: "main", HeadRef: "HEAD", SummaryLines: []string{"No changed files to review."}},
			want:   []string{"main -> HEAD", "No changed files to review.", "No verified issues found."},
		},
		{
			name: "finding",
			report: core.ReviewReport{Findings: []core.Finding{{
				Grade: core.GradeObserved, Severity: core.SeverityHigh, File: "src/routes/refund.ts", StartLine: 4, EndLine: 8,
				Title: "handleRefund does not call requireAuth()", Analyzer: "invariants", Body: "body", Proof: "5/5",
			}}, Stats: core.ReviewStats{FindingsDropped: 1}},
			want: []string{"[OBSERVED][high] src/routes/refund.ts:4", "Lines 4-8", "Proof: 5/5", "1 dropped"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := NewTerminalPublisher(&buf).Publish(context.Background(), &tt.report); err != nil {
				t.Fatal(err)
			}
			for _, w := range tt.want {
				if !strings.Contains(buf.String(), w) {
					t.Errorf("output missing %q:\n%s", w, buf.String())
				}
			}
		})
	}
}
