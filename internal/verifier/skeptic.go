package verifier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// SkepticVerifier implements the Defense Attorney verification gate:
//   - GradeProven:   NEVER dropped by Skeptic.
//   - GradeObserved: Skeptic checks whether the statistical deviation is an intentional exception
//     (using LLM + repo tools when configured, or deterministic public/liveness exception rules offline).
//   - GradeInferred: Skeptic cross-examines with repo tools to refute false positives.
//
// Every rejection (and keep verdict) is recorded in Trace for full auditability.
type SkepticVerifier struct {
	RepoRoot string
	LLM      llm.Provider
	Trace    *trace.Recorder
}

func NewSkepticVerifier(repoRoot string, provider llm.Provider, rec *trace.Recorder) *SkepticVerifier {
	return &SkepticVerifier{
		RepoRoot: repoRoot,
		LLM:      provider,
		Trace:    rec,
	}
}

const skepticSystemPrompt = `You are the Defense Attorney (Skeptic) in an evidence-first code review harness.
Your job is to refute false positives and identify intentional exceptions.
Use read_file / find_references / git_blame to inspect the code in question.
- For OBSERVED sibling-invariant anomalies (e.g., missing requireAuth), DROP the finding if the route/handler is clearly an intentional public/liveness/health/webhook/read-only-status endpoint, and KEEP it if it performs privileged or user/billing operations without the sibling guard.
- For INFERRED findings, DROP unless the bug is concretely supported by code evidence.
Respond strictly with JSON: {"verdict":"keep"|"drop","reason":"concise justification"}`

type skepticDecision struct {
	Verdict string `json:"verdict"` // "keep" | "drop"
	Reason  string `json:"reason"`
}

func (v *SkepticVerifier) Verify(ctx context.Context, raw []core.Finding, maxComments int) ([]core.Finding, int, error) {
	if len(raw) == 0 {
		return nil, 0, nil
	}

	survivors := make([]core.Finding, 0, len(raw))
	skepticDropped := 0

	for _, f := range raw {
		start := time.Now()
		// INVARIANT: GradeProven findings are deterministically execution-verified and NEVER dropped by Skeptic.
		if f.Grade == core.GradeProven {
			survivors = append(survivors, f)
			if v.Trace != nil {
				v.Trace.Record("skeptic", "verifier", "kept PROVEN finding (bypassed Skeptic)", time.Since(start), map[string]any{
					"finding_id": f.ID,
					"file":       f.File,
					"line":       f.StartLine,
					"grade":      f.Grade.String(),
					"verdict":    "keep",
					"reason":     "execution-proven findings cannot be dropped by Skeptic",
				})
			}
			continue
		}

		dec := v.crossExamine(ctx, f)
		if strings.EqualFold(dec.Verdict, "drop") {
			skepticDropped++
			if v.Trace != nil {
				v.Trace.Record("skeptic", "verifier", "dropped finding", time.Since(start), map[string]any{
					"finding_id": f.ID,
					"analyzer":   f.Analyzer,
					"file":       f.File,
					"line":       f.StartLine,
					"grade":      f.Grade.String(),
					"verdict":    "drop",
					"reason":     dec.Reason,
				})
			}
			continue
		}

		survivors = append(survivors, f)
		if v.Trace != nil {
			v.Trace.Record("skeptic", "verifier", "kept finding after Skeptic check", time.Since(start), map[string]any{
				"finding_id": f.ID,
				"analyzer":   f.Analyzer,
				"file":       f.File,
				"line":       f.StartLine,
				"grade":      f.Grade.String(),
				"verdict":    "keep",
				"reason":     dec.Reason,
			})
		}
	}

	kept, rankDropped := RankAndCap(survivors, maxComments)
	return kept, skepticDropped + rankDropped, nil
}

func (v *SkepticVerifier) crossExamine(ctx context.Context, f core.Finding) skepticDecision {
	// If an LLM provider is configured, run the Defense Attorney cross-examination loop.
	if v.LLM != nil {
		snippet := v.readContextSnippet(f.File, f.StartLine, f.EndLine)
		prompt := fmt.Sprintf(
			"Candidate Finding:\n- ID: %s\n- Analyzer: %s\n- Grade: %s\n- File: %s:%d-%d\n- Title: %s\n- Body: %s\n- Proof: %s\n\nCode Context:\n```\n%s\n```\n\nShould this finding be kept or dropped? Return JSON {\"verdict\":\"keep\"|\"drop\",\"reason\":\"...\"}.",
			f.ID, f.Analyzer, f.Grade.String(), f.File, f.StartLine, f.EndLine, f.Title, f.Body, f.Proof, snippet,
		)
		out, _, err := llm.RunAgentLoop(ctx, llm.AgentConfig{
			Provider:    v.LLM,
			Toolbox:     &llm.RepoToolbox{RepoRoot: v.RepoRoot, Trace: v.Trace},
			Tier:        llm.TierStrong,
			System:      skepticSystemPrompt,
			UserPrompt:  prompt,
			MaxTurns:    3,
			MaxTokens:   400,
			CacheSystem: true,
		})
		if err == nil {
			if dec, ok := parseSkepticDecision(out); ok {
				return dec
			}
		} else if !errors.Is(err, llm.ErrBudgetExceeded) && v.Trace != nil {
			v.Trace.Record("skeptic", "verifier", "LLM skeptic error; using deterministic fallback", 0, map[string]any{
				"finding_id": f.ID,
				"error":      err.Error(),
			})
		}
	}

	// Deterministic offline Skeptic fallback (no live LLM keys or budget exceeded).
	return v.offlineSkepticCheck(f)
}

func (v *SkepticVerifier) offlineSkepticCheck(f core.Finding) skepticDecision {
	snippet := v.readContextSnippet(f.File, 1, 200)
	lowFile := strings.ToLower(f.File)
	lowTitle := strings.ToLower(f.Title)
	lowBody := strings.ToLower(f.Body)
	lowSnippet := strings.ToLower(snippet)

	// Intentional public / liveness / readiness exception check for missing auth invariants.
	if f.Grade == core.GradeObserved && strings.Contains(lowTitle+lowBody, "auth") {
		publicNames := []string{"health", "healthz", "readyz", "livez", "ping", "metrics", "status", "public", "webhook", "openapi", "swagger"}
		base := strings.TrimSuffix(filepath.Base(lowFile), filepath.Ext(lowFile))
		for _, kw := range publicNames {
			if base == kw || strings.Contains(lowFile, "/"+kw) || strings.Contains(lowTitle, "handle"+kw) {
				return skepticDecision{
					Verdict: "drop",
					Reason:  fmt.Sprintf("intentional public/liveness endpoint (%s) does not require user authentication", base),
				}
			}
		}
		if strings.Contains(lowSnippet, "intentional exception") ||
			strings.Contains(lowSnippet, "public liveness") ||
			strings.Contains(lowSnippet, "@public") ||
			strings.Contains(lowSnippet, "litmus:ignore") {
			return skepticDecision{
				Verdict: "drop",
				Reason:  "explicitly documented public/intentional exception in source file",
			}
		}
		return skepticDecision{
			Verdict: "keep",
			Reason:  "non-public handler omits sibling auth guard without documented exception",
		}
	}

	if f.Grade == core.GradeInferred && f.Confidence < 0.6 {
		return skepticDecision{
			Verdict: "drop",
			Reason:  fmt.Sprintf("inferred finding confidence %.2f below threshold 0.60", f.Confidence),
		}
	}
	return skepticDecision{
		Verdict: "keep",
		Reason:  "no refuting evidence found in offline check",
	}
}

func (v *SkepticVerifier) readContextSnippet(relFile string, startLine, endLine int) string {
	if v.RepoRoot == "" || relFile == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(v.RepoRoot, filepath.FromSlash(relFile)))
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if startLine < 1 {
		startLine = 1
	}
	if endLine < startLine || endLine > len(lines) {
		endLine = len(lines)
	}
	lo := startLine - 5
	if lo < 1 {
		lo = 1
	}
	hi := endLine + 5
	if hi > len(lines) {
		hi = len(lines)
	}
	var b strings.Builder
	for i := lo; i <= hi && i <= len(lines); i++ {
		fmt.Fprintf(&b, "%d: %s\n", i, lines[i-1])
	}
	return b.String()
}

func parseSkepticDecision(raw string) (skepticDecision, bool) {
	s := strings.TrimSpace(raw)
	if start := strings.IndexByte(s, '{'); start >= 0 {
		if end := strings.LastIndexByte(s, '}'); end > start {
			s = s[start : end+1]
		}
	}
	var dec skepticDecision
	if err := json.Unmarshal([]byte(s), &dec); err != nil {
		return skepticDecision{}, false
	}
	v := strings.ToLower(strings.TrimSpace(dec.Verdict))
	if v != "keep" && v != "drop" {
		return skepticDecision{}, false
	}
	dec.Verdict = v
	return dec, true
}
