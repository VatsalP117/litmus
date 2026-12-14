// Package llmreview is the always-on LLM review pass (SPEC 4): a bounded,
// read-only tool-calling agent that looks for defects in the changed lines
// that the deterministic analyzers have no oracle for (logic errors, missed
// edge cases, misuse of APIs, security slips).
//
// Everything it reports is GradeInferred: the grade is stamped here, never by
// the model, and every finding must then survive the Skeptic. The model's
// answer is treated as untrusted input: findings outside the changed lines,
// with an unknown file, or below the confidence floor are dropped.
package llmreview

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
	"github.com/vatsalpatel/litmus/internal/verifier"
)

const Name = "llmreview"

const (
	// MinConfidence is the floor below which model findings are discarded.
	MinConfidence = 0.6
	// MaxFindings caps what one review pass may report.
	MaxFindings = 5
	// maxSpan rejects findings that cite implausibly large ranges.
	maxSpan = 60
	// maxPromptDiff bounds the diff text sent to the model (bytes).
	maxPromptDiff = 60 << 10
	maxTitle      = 120
	maxBody       = 2000
)

type Analyzer struct {
	// MaxTokens per model call; 0 uses the provider default.
	MaxTokens int
}

func New() *Analyzer { return &Analyzer{} }

func (*Analyzer) Name() string                { return Name }
func (*Analyzer) Requires() []lang.Capability { return nil }

// systemPrompt is static so it is prompt-cached across reviews.
const systemPrompt = `You are the reviewer in Litmus, an automated pull-request reviewer. You are given the diff of a pull request. Find real defects introduced by the ADDED lines: logic errors, wrong conditions or off-by-one mistakes, unhandled edge cases (empty input, null/undefined, zero, NaN, negative numbers), incorrect use of an API or a dependency, race conditions, resource leaks, and security problems (missing authorization, injection, secrets, unsafe input handling).

Other Litmus analyzers already check, deterministically: missing auth/validation calls compared to sibling handlers, type errors against other open PRs, weak tests (mutation testing), new crashes found by fuzzing, skipped or weakened tests, swallowed errors, and hallucinated APIs. Do not spend effort on those; report them only if you are certain and they are severe.

Do NOT report: style, naming, formatting, missing comments or docs, missing tests, performance without a concrete impact, speculative "consider" advice, or anything in unchanged code. A reviewer's time is precious: report at most 5 findings, and none if the change looks correct. Silence is a good answer.

Investigate before deciding. Use the read-only tools: read_file (full file context), find_references (callers and other uses of a symbol), git_blame (history of nearby lines), read_pkg_types (installed type declarations of a dependency, to check how an API really behaves). Every finding must cite the exact new-file line numbers shown in the diff (the number before "+").

When you are done, reply with only a JSON object, no other text:
{"findings": [{"file": "<path as shown in the diff>", "start_line": <int>, "end_line": <int>, "severity": "critical" | "high" | "medium" | "low", "title": "<one line, under 100 characters>", "body": "<what is wrong, a concrete input or scenario that triggers it, and the consequence>", "evidence": ["<path:line or short quote you checked>"], "confidence": <0.0-1.0>}]}`

// Run implements analyzer.Analyzer. It is a no-op without an LLM provider.
func (a *Analyzer) Run(ctx context.Context, rc *analyzer.ReviewContext) ([]core.Finding, error) {
	if rc.LLM == nil || !rc.Config.Analyzers.LLMReview.Enabled {
		return nil, nil
	}
	prompt, files := buildPrompt(rc.Diffs)
	if len(files) == 0 {
		return nil, nil
	}
	tools := Tools(rc.RepoRoot, rc.HeadRef)
	start := time.Now()
	res, err := llm.RunAgent(ctx, rc.LLM, llm.AgentConfig{
		Tier:        llm.TierStrong,
		System:      systemPrompt,
		Tools:       tools,
		MaxTurns:    max(1, rc.Config.Analyzers.LLMReview.MaxToolTurns),
		MaxTokens:   a.MaxTokens,
		Purpose:     Name,
		CacheSystem: true,
	}, prompt)
	meta := map[string]any{"files": len(files)}
	if res != nil {
		meta["turns"] = res.Turns
		meta["tool_calls"] = res.ToolCalls
		meta["cost_usd"] = res.Usage.EstimatedCostUSD
	}
	if err != nil && !(errors.Is(err, llm.ErrTurnCap) && res != nil && res.Final != "") {
		meta["error"] = err.Error()
		rc.Trace.Record("analyzer", Name, "review pass failed", time.Since(start), meta)
		return nil, fmt.Errorf("llmreview: %w", err)
	}

	var out struct {
		Findings []rawFinding `json:"findings"`
	}
	if perr := llm.ExtractJSON(res.Final, &out); perr != nil {
		meta["error"] = "unparseable answer: " + perr.Error()
		rc.Trace.Record("analyzer", Name, "review pass failed", time.Since(start), meta)
		return nil, fmt.Errorf("llmreview: parse answer: %w", perr)
	}
	findings, rejected := Validate(out.Findings, files)
	for _, r := range rejected {
		rc.Trace.Record("analyzer", Name, "model finding discarded", 0, map[string]any{
			"file": r.Finding.File, "start_line": r.Finding.StartLine, "title": r.Finding.Title, "reason": r.Reason,
		})
	}
	meta["proposed"] = len(out.Findings)
	meta["kept"] = len(findings)
	rc.Trace.Record("analyzer", Name, "review pass complete", time.Since(start), meta)
	return findings, nil
}

// rawFinding is the model's answer for one finding (untrusted).
type rawFinding struct {
	File       string   `json:"file"`
	StartLine  int      `json:"start_line"`
	EndLine    int      `json:"end_line"`
	Severity   string   `json:"severity"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Evidence   []string `json:"evidence"`
	Confidence float64  `json:"confidence"`
}

// Rejected is a model finding that failed validation.
type Rejected struct {
	Finding rawFinding
	Reason  string
}

// changedFile is a reviewable file and the new-file lines the PR added.
type changedFile struct {
	diff  core.FileDiff
	added map[int]bool
}

// Validate turns model output into findings: graded INFERRED, confined to
// lines the PR added, deduplicated, ranked and capped. It is deterministic.
func Validate(raw []rawFinding, files map[string]*changedFile) ([]core.Finding, []Rejected) {
	var out []core.Finding
	var rejected []Rejected
	seen := map[string]bool{}
	for _, r := range raw {
		reject := func(reason string) { rejected = append(rejected, Rejected{r, reason}) }
		r.File = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(r.File), "./"), "b/")
		cf, ok := files[r.File]
		switch {
		case !ok:
			reject("file is not part of the reviewed diff")
			continue
		case r.StartLine < 1:
			reject("missing start_line")
			continue
		}
		if r.EndLine < r.StartLine {
			r.EndLine = r.StartLine
		}
		title := oneLine(r.Title)
		switch {
		case r.EndLine-r.StartLine > maxSpan:
			reject(fmt.Sprintf("range spans more than %d lines", maxSpan))
			continue
		case !touchesAdded(cf, r.StartLine, r.EndLine):
			reject("cited lines were not added by this change")
			continue
		case title == "" || strings.TrimSpace(r.Body) == "":
			reject("missing title or body")
			continue
		case r.Confidence < MinConfidence || r.Confidence > 1:
			reject(fmt.Sprintf("confidence %.2f outside [%.2f, 1]", r.Confidence, MinConfidence))
			continue
		}
		sev := core.Severity(strings.ToLower(strings.TrimSpace(r.Severity)))
		if sev.Weight() == 0 {
			sev = core.SeverityMedium
		}
		key := fmt.Sprintf("%s:%d", r.File, r.StartLine)
		if seen[key] {
			reject("duplicate of another finding on the same line")
			continue
		}
		seen[key] = true
		f := core.Finding{
			// Stable across runs (the model's wording is not), so publishers
			// can recognise an already-posted finding.
			ID:         fmt.Sprintf("%s:%s:%d", Name, r.File, r.StartLine),
			Analyzer:   Name,
			Grade:      core.GradeInferred, // never taken from the model
			Severity:   sev,
			File:       r.File,
			StartLine:  r.StartLine,
			EndLine:    r.EndLine,
			Title:      truncate(title, maxTitle),
			Body:       truncate(strings.TrimSpace(r.Body), maxBody),
			Confidence: r.Confidence,
		}
		if ev := cleanEvidence(r.Evidence); ev != "" {
			f.Proof = "Model reasoning, not executed. Checked: " + ev
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if wi, wj := out[i].Severity.Weight(), out[j].Severity.Weight(); wi != wj {
			return wi > wj
		}
		return out[i].Confidence > out[j].Confidence
	})
	if len(out) > MaxFindings {
		for _, f := range out[MaxFindings:] {
			rejected = append(rejected, Rejected{rawFinding{File: f.File, StartLine: f.StartLine, Title: f.Title}, "over the per-review cap"})
		}
		out = out[:MaxFindings]
	}
	return out, rejected
}

func touchesAdded(cf *changedFile, start, end int) bool {
	for l := start; l <= end; l++ {
		if cf.added[l] {
			return true
		}
	}
	return false
}

// skipPath lists files whose diffs are noise for a semantic review.
var skipPath = regexp.MustCompile(`(^|/)(package-lock\.json|npm-shrinkwrap\.json|yarn\.lock|pnpm-lock\.yaml|bun\.lockb?)$|\.(min\.js|map|snap|svg|png|jpe?g|gif|ico|lock)$|(^|/)(node_modules|dist|build|vendor)/`)

// buildPrompt renders the diff with new-file line numbers so the model can
// cite them, and returns the files findings may point at.
// RenderDiff returns the pull-request diff exactly as the llmreview analyzer
// shows it to the model (new-file line numbers, size-capped). The eval
// harness uses it so a plain-LLM baseline sees the same input.
func RenderDiff(diffs []core.FileDiff) (prompt string, files []string) {
	p, m := buildPrompt(diffs)
	for f := range m {
		files = append(files, f)
	}
	sort.Strings(files)
	return p, files
}

func buildPrompt(diffs []core.FileDiff) (string, map[string]*changedFile) {
	files := map[string]*changedFile{}
	var b strings.Builder
	b.WriteString("Review this pull request. Lines are shown as `<new line number> <+| > <text>`; removed lines as `     - <text>`.\n\n")
	omitted := 0
	for _, fd := range diffs {
		if fd.IsDeleted || skipPath.MatchString(fd.Path) {
			continue
		}
		added := git.AddedLines(fd)
		if len(added) == 0 {
			continue
		}
		var fb strings.Builder
		fmt.Fprintf(&fb, "=== %s", fd.Path)
		if fd.IsNew {
			fb.WriteString(" (new file)")
		} else if fd.OldPath != "" && fd.OldPath != fd.Path {
			fmt.Fprintf(&fb, " (renamed from %s)", fd.OldPath)
		}
		fb.WriteString("\n")
		for _, h := range fd.Hunks {
			fmt.Fprintf(&fb, "@@ -%d,%d +%d,%d @@\n", h.OldStart, h.OldLines, h.NewStart, h.NewLines)
			n := h.NewStart
			for _, l := range h.Lines {
				switch {
				case strings.HasPrefix(l, "+"):
					fmt.Fprintf(&fb, "%5d + %s\n", n, l[1:])
					n++
				case strings.HasPrefix(l, "-"):
					fmt.Fprintf(&fb, "      - %s\n", l[1:])
				case strings.HasPrefix(l, `\`):
				default:
					fmt.Fprintf(&fb, "%5d   %s\n", n, strings.TrimPrefix(l, " "))
					n++
				}
			}
		}
		fb.WriteString("\n")
		if b.Len()+fb.Len() > maxPromptDiff {
			omitted++
			continue
		}
		b.WriteString(fb.String())
		set := make(map[int]bool, len(added))
		for _, l := range added {
			set[l] = true
		}
		files[fd.Path] = &changedFile{diff: fd, added: set}
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "(%d more changed file(s) omitted for size; you cannot report on them.)\n", omitted)
	}
	return b.String(), files
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - 1
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

func cleanEvidence(ev []string) string {
	var parts []string
	for _, e := range ev {
		if e = oneLine(e); e != "" {
			parts = append(parts, truncate(e, 160))
		}
		if len(parts) == 5 {
			break
		}
	}
	return strings.Join(parts, "; ")
}

// repoFS is shared with the Skeptic: read-only and confined to the repo.
func repoFS(root string) verifier.RepoFS { return verifier.RepoFS{Root: root} }
