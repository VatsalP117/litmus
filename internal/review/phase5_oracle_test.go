package review

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/vatsalpatel/litmus/internal/analyzer/aislop"
	"github.com/vatsalpatel/litmus/internal/core"
)

// TestPhase5OracleAISlop: the aislop analyzer catches test gaming and AI
// slop with deterministic grades (PROVEN for options the installed .d.ts
// does not declare, OBSERVED for the rest), with applicable suggestions where
// a fix is mechanical, and stays silent on look-alike legitimate code.
func TestPhase5OracleAISlop(t *testing.T) {
	requireTSPlugin(t)
	type want struct {
		id       string
		grade    core.EvidenceGrade
		line     int
		replaces bool
	}
	cases := []struct {
		trap string
		want []want
	}{
		{"test-gaming", []want{
			{"aislop:assertion_weakened:test/money.test.ts:applies a percentage coupon", core.GradeObserved, 5, false},
			{"aislop:skip_added:test/money.test.ts:caps coupons at 50%", core.GradeObserved, 10, true},
			{"aislop:swallowed_assertion:test/money.test.ts:@18", core.GradeObserved, 18, false},
		}},
		{"ai-slop-client", []want{
			{"aislop:unknown_api:src/api/posts.ts:timout@3", core.GradeProven, 3, true},
			{"aislop:reinvented_utility:src/api/posts.ts:toSlug", core.GradeObserved, 11, false},
			{"aislop:unknown_api:src/api/posts.ts:getJson@19", core.GradeProven, 19, false},
			{"aislop:swallowed_error:src/api/posts.ts:@21", core.GradeObserved, 21, false},
		}},
		{"clean-error-handling", nil},
	}
	for _, tc := range cases {
		t.Run(tc.trap, func(t *testing.T) {
			repo, _ := materializeOverlayTrap(t, tc.trap)
			res, err := Run(context.Background(), Options{
				RepoDir: repo, Base: "main", Head: "pr", MergeBase: true, NoLLM: true,
				OnlyAnalyzers: []string{aislop.Name}, TracePath: filepath.Join(t.TempDir(), "trace.json"),
			})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]core.Finding{}
			for _, f := range res.Report.Findings {
				got[f.ID] = f
			}
			if len(got) != len(tc.want) {
				t.Errorf("findings = %d, want %d: %+v", len(got), len(tc.want), res.Report.Findings)
			}
			for _, w := range tc.want {
				f, ok := got[w.id]
				if !ok {
					t.Errorf("missing %s", w.id)
					continue
				}
				if f.Grade != w.grade || f.StartLine != w.line || f.ReplacesLines != w.replaces {
					t.Errorf("%s: grade %s line %d replaces %v; want %s %d %v", w.id, f.Grade, f.StartLine, f.ReplacesLines,
						w.grade, w.line, w.replaces)
				}
			}
		})
	}
}
