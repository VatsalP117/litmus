package verifier

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/trace"
)

// Verdict is the Skeptic's structured answer. It can only keep or drop a
// finding: the Skeptic never assigns or changes an evidence grade.
type Verdict struct {
	Decision string   `json:"verdict"` // "keep" | "drop"
	Reason   string   `json:"reason"`
	Evidence []string `json:"evidence,omitempty"`
	// DuplicateOf names a stronger-evidence finding (shown to the Skeptic)
	// that reports the same problem. The pipeline drops the finding only if
	// that one survives verification.
	DuplicateOf string `json:"duplicate_of,omitempty"`
}

const (
	DecisionKeep = "keep"
	DecisionDrop = "drop"
)

// Rejection records a finding removed by the Skeptic (or by policy).
type Rejection struct {
	Finding core.Finding `json:"finding"`
	Reason  string       `json:"reason"`
	By      string       `json:"by"` // "skeptic" | "policy"
}

// skepticSystemPrompt is static so it can be prompt-cached across findings.
const skepticSystemPrompt = `You are the Skeptic in Litmus, an automated pull-request reviewer. Each request gives you one candidate review finding. Your job is to act as defense attorney for the code's author: try to refute the finding, so reviewers are only shown real problems. You are judged on both errors: letting a false positive through wastes a reviewer's time; dropping a real defect lets a bug ship.

Investigate before deciding. Use the read-only tools (read_file, list_dir, grep) to read the flagged code and the code it is compared against, and to look for how it is used.

Drop the finding only when the repository gives a concrete reason the flagged code is correct as written, for example:
- The deviation is an intentional, legitimate exception: e.g. a public health/liveness/readiness endpoint, a public webhook that verifies its own signature, a login or signup route that cannot require an existing session, a deliberately unauthenticated public read of non-sensitive data.
- The required behavior is already provided another way (a wrapper, middleware, decorator, or caller enforces it), and you found where.
- The finding misreads the code (e.g. the call is present under another name or alias).
- For a finding drafted by an LLM reviewer (grade INFERRED): the flagged code follows an established convention of the existing codebase rather than departing from it. Compare it with its pre-existing siblings (the other functions in the same directory or of the same kind); if they handle the same concern in the same way (the same data access, authorization scope, input handling or error handling), the pull request introduced no new defect, so drop it. Name the siblings you compared in the evidence. Files the pull request itself changes are part of the change under review, never the convention: if a sibling shares the problem only because the same pull request changed it too, that is the same defect twice, not a convention.

Keep the finding when the flagged code performs sensitive, user-scoped, or state-changing work without the safeguard its siblings use, or when you cannot find concrete evidence that the omission is safe. A comment or name that merely asserts the code is fine is weak evidence: check that what the code actually does is consistent with being an exception. Do not drop a finding because the fix is easy or the code is new.

If the request lists findings already reported on the same lines with stronger evidence, also decide whether this finding describes the SAME underlying problem as one of them (not merely the same lines: a different bug in the same function is not a duplicate). If it does, set "duplicate_of" to that finding's ID; otherwise omit it.

When you are done, reply with only a JSON object, no other text:
{"verdict": "keep" | "drop", "reason": "<one or two sentences citing what you found>", "evidence": ["<path:line or short quote>", ...], "duplicate_of": "<ID, only for a duplicate>"}`

// Skeptic cross-examines findings with an LLM agent restricted to read-only repo tools.
type Skeptic struct {
	LLM       llm.Provider
	Repo      RepoFS
	MaxTurns  int
	MaxTokens int
	Tier      llm.ModelTier
	// ChangedFiles are the files the pull request changes; the Skeptic is
	// told they cannot serve as the codebase's established convention.
	ChangedFiles []string
	Trace        *trace.Recorder
}

// Review runs the Skeptic on a single finding. related are stronger-evidence
// findings on overlapping lines that f may duplicate.
func (s *Skeptic) Review(ctx context.Context, f core.Finding, related ...core.Finding) (Verdict, error) {
	start := time.Now()
	res, err := llm.RunAgent(ctx, s.LLM, llm.AgentConfig{
		Tier:        s.Tier,
		System:      skepticSystemPrompt,
		Tools:       s.Repo.Tools(),
		MaxTurns:    s.MaxTurns,
		MaxTokens:   s.MaxTokens,
		Purpose:     "skeptic",
		CacheSystem: true,
	}, findingPrompt(f, s.ChangedFiles, related...))
	meta := map[string]any{"finding_id": f.ID, "file": f.File}
	if res != nil {
		meta["turns"] = res.Turns
		meta["tool_calls"] = res.ToolCalls
		meta["cost_usd"] = res.Usage.EstimatedCostUSD
	}
	if err != nil {
		meta["error"] = err.Error()
		s.record("skeptic run failed", time.Since(start), meta)
		return Verdict{}, err
	}
	var v Verdict
	if err := llm.ExtractJSON(res.Final, &v); err != nil {
		meta["error"] = err.Error()
		s.record("skeptic answer unparsable", time.Since(start), meta)
		return Verdict{}, err
	}
	v.Decision = strings.ToLower(strings.TrimSpace(v.Decision))
	if v.Decision != DecisionKeep && v.Decision != DecisionDrop {
		err := fmt.Errorf("verifier: skeptic returned unknown verdict %q", v.Decision)
		meta["error"] = err.Error()
		s.record("skeptic answer invalid", time.Since(start), meta)
		return Verdict{}, err
	}
	v.DuplicateOf = strings.TrimSpace(v.DuplicateOf)
	if v.DuplicateOf != "" && !hasID(related, v.DuplicateOf) {
		v.DuplicateOf = "" // only findings we showed it can be named
	}
	meta["verdict"] = v.Decision
	if v.DuplicateOf != "" {
		meta["duplicate_of"] = v.DuplicateOf
	}
	meta["reason"] = v.Reason
	meta["evidence"] = v.Evidence
	s.record("skeptic verdict", time.Since(start), meta)
	return v, nil
}

func (s *Skeptic) record(msg string, d time.Duration, meta map[string]any) {
	if s.Trace != nil {
		s.Trace.Record("skeptic", "verifier", msg, d, meta)
	}
}

func hasID(fs []core.Finding, id string) bool {
	for _, f := range fs {
		if f.ID == id {
			return true
		}
	}
	return false
}

func findingPrompt(f core.Finding, changed []string, related ...core.Finding) string {
	var b strings.Builder
	b.WriteString("Candidate finding to cross-examine:\n\n")
	fmt.Fprintf(&b, "Analyzer: %s\nEvidence grade: %s\nFile: %s (lines %d-%d)\nTitle: %s\nDetails: %s\n",
		f.Analyzer, f.Grade, f.File, f.StartLine, f.EndLine, f.Title, f.Body)
	if f.Proof != "" {
		fmt.Fprintf(&b, "Deterministic proof: %s\n", f.Proof)
	}
	if len(related) > 0 {
		b.WriteString("\nFindings already reported on overlapping lines with stronger evidence (is this one the same problem?):\n")
		for _, r := range related {
			fmt.Fprintf(&b, "- ID %s [%s, %s] %s:%d-%d: %s\n", r.ID, r.Grade, r.Analyzer, r.File, r.StartLine, max(r.EndLine, r.StartLine), r.Title)
		}
	}
	if f.Grade == core.GradeInferred {
		if len(changed) > 0 {
			fmt.Fprintf(&b, "\nFiles changed by this pull request (part of the change under review, not the established convention): %s\n", strings.Join(changed, ", "))
		}
		b.WriteString("\nThis finding was drafted by an LLM reviewer and has no deterministic proof. First check whether it is real at all, then compare the flagged code with its pre-existing siblings: drop it if they do the same thing, since the pull request then follows the codebase's convention. Investigate, then answer with the JSON object.")
		return b.String()
	}
	b.WriteString("\nThe proof was computed by deterministic code and is accurate as a statistic. Your question is whether this deviation is a real defect or a legitimate, intentional exception. Investigate, then answer with the JSON object.")
	return b.String()
}

// Pipeline is the Phase 1 Verifier: dedupe -> Skeptic -> rank & cap.
type Pipeline struct {
	Skeptic *Skeptic // nil disables the Skeptic (no LLM configured)
	Workers int
	Trace   *trace.Recorder

	mu         sync.Mutex
	rejections []Rejection
	unverified []string
}

// Rejections returns findings removed by the Skeptic or by policy, with reasons.
func (p *Pipeline) Rejections() []Rejection {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Rejection(nil), p.rejections...)
}

// Unverified returns IDs of findings kept without a Skeptic verdict.
func (p *Pipeline) Unverified() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.unverified...)
}

// Verify implements Verifier. Policy:
//   - GradeProven: never sent to the Skeptic, never dropped by it.
//   - GradeObserved: dropped only on an explicit "drop" verdict. If the Skeptic
//     cannot run (no LLM, budget exhausted, error), the deterministic evidence
//     stands and the finding is kept, marked unverified.
//   - GradeInferred: kept only on an explicit "keep" verdict (fail closed).
func (p *Pipeline) Verify(ctx context.Context, raw []core.Finding, maxComments int) ([]core.Finding, int, error) {
	deduped, dupDropped := RankAndCap(raw, 0)

	type result struct {
		keep        bool
		duplicateOf string
	}
	results := make([]result, len(deduped))
	sem := make(chan struct{}, max(1, p.Workers))
	var wg sync.WaitGroup
	for i, f := range deduped {
		if f.Grade == core.GradeProven {
			results[i].keep = true
			continue
		}
		wg.Add(1)
		go func(i int, f core.Finding) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i].keep = p.fallback(f, ctx.Err())
				return
			}
			results[i].keep, results[i].duplicateOf = p.judge(ctx, f, overlapping(f, deduped))
		}(i, f)
	}
	wg.Wait()

	var survivors []core.Finding
	skepticDropped := 0
	for i, f := range deduped {
		if results[i].keep {
			survivors = append(survivors, f)
		} else {
			skepticDropped++
		}
	}
	dupOf := map[string]string{}
	for i, f := range deduped {
		if results[i].keep && results[i].duplicateOf != "" {
			dupOf[f.ID] = results[i].duplicateOf
		}
	}
	survivors, covered := DropDuplicates(survivors, dupOf)
	for _, c := range covered {
		p.reject(c.Finding, c.Reason, "policy")
	}
	kept, capDropped := RankAndCap(survivors, maxComments)
	if p.Trace != nil {
		p.Trace.Record("verifier", "pipeline", "verification complete", 0, map[string]any{
			"raw": len(raw), "duplicates": dupDropped, "skeptic_dropped": skepticDropped,
			"covered_dropped": len(covered), "cap_dropped": capDropped, "kept": len(kept), "max_comments": maxComments,
		})
	}
	return kept, dupDropped + skepticDropped + len(covered) + capDropped, nil
}

// judge returns whether to keep f and, if the Skeptic judged it a duplicate
// of one of related, that finding's ID.
func (p *Pipeline) judge(ctx context.Context, f core.Finding, related []core.Finding) (bool, string) {
	if p.Skeptic == nil {
		return p.fallback(f, errors.New("skeptic disabled: no LLM provider configured")), ""
	}
	v, err := p.Skeptic.Review(ctx, f, related...)
	if err != nil {
		return p.fallback(f, err), ""
	}
	if v.Decision == DecisionDrop {
		p.reject(f, v.Reason, "skeptic")
		return false, ""
	}
	return true, v.DuplicateOf
}

func (p *Pipeline) fallback(f core.Finding, cause error) bool {
	if f.Grade == core.GradeObserved {
		p.mu.Lock()
		p.unverified = append(p.unverified, f.ID)
		p.mu.Unlock()
		if p.Trace != nil {
			p.Trace.Record("skeptic", "verifier", "kept unverified (deterministic evidence stands)", 0,
				map[string]any{"finding_id": f.ID, "cause": cause.Error()})
		}
		return true
	}
	p.reject(f, "not verified by Skeptic: "+cause.Error(), "policy")
	return false
}

func (p *Pipeline) reject(f core.Finding, reason, by string) {
	p.mu.Lock()
	p.rejections = append(p.rejections, Rejection{Finding: f, Reason: reason, By: by})
	p.mu.Unlock()
	if p.Trace != nil {
		p.Trace.Record("skeptic", "verifier", "finding rejected", 0, map[string]any{
			"finding_id": f.ID, "file": f.File, "grade": f.Grade.String(), "reason": reason, "by": by,
		})
	}
}
