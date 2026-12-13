package publisher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/github"
)

// MaxCardLines bounds the evidence summary card at the top of the review.
const MaxCardLines = 10

// cardFindings is how many findings the card lists by title.
const cardFindings = 5

// GitHubPublisher posts a report as one PR review (event COMMENT: Litmus
// never approves or requests changes): an evidence summary card plus one
// inline comment per finding that lands on the PR diff. Findings outside the
// diff are listed in the review body instead.
//
// Re-runs are idempotent: every comment carries a hidden fingerprint of its
// finding ID, and findings already commented on are not posted again; the
// summary is posted once per head commit.
type GitHubPublisher struct {
	Client    *github.Client // may be nil with DryRun
	PR        int
	CommitSHA string
	// Diffs is the PR diff the report was computed from (git.DiffMergeBase),
	// with paths relative to the reviewed directory.
	Diffs []core.FileDiff
	// PathPrefix is the reviewed directory relative to the repository root
	// ("" at the root): GitHub wants root-relative paths.
	PathPrefix string
	// DryRun, when set, receives the review JSON instead of posting it.
	DryRun io.Writer
	// Log receives warnings; nil discards.
	Log io.Writer
}

func (p *GitHubPublisher) Publish(ctx context.Context, report *core.ReviewReport) error {
	logw := p.Log
	if logw == nil {
		logw = io.Discard
	}
	posted := map[string]bool{}
	if p.DryRun == nil {
		if p.Client == nil {
			return errors.New("publisher: github: no client")
		}
		reviews, err := p.Client.ListReviews(ctx, p.PR, 1000)
		if err != nil {
			return fmt.Errorf("publisher: github: list reviews: %w", err)
		}
		for _, r := range reviews {
			if strings.Contains(r.Body, summaryMarker(p.CommitSHA)) {
				fmt.Fprintf(logw, "litmus: review for %s already posted; nothing to do\n", p.CommitSHA)
				return nil
			}
			for _, m := range fingerprintRE.FindAllStringSubmatch(r.Body, -1) {
				posted[m[1]] = true
			}
		}
		comments, err := p.Client.ListReviewComments(ctx, p.PR, 3000)
		if err != nil {
			return fmt.Errorf("publisher: github: list comments: %w", err)
		}
		for _, c := range comments {
			for _, m := range fingerprintRE.FindAllStringSubmatch(c.Body, -1) {
				posted[m[1]] = true
			}
		}
	}

	req := p.BuildReview(report, posted)
	if p.DryRun != nil {
		enc := json.NewEncoder(p.DryRun)
		enc.SetIndent("", "  ")
		return enc.Encode(req)
	}
	err := p.Client.CreateReview(ctx, p.PR, req)
	var apiErr *github.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity && len(req.Comments) > 0 {
		// GitHub rejected a placement (e.g. the local diff and the PR diff
		// disagree). Retry with every finding in the body rather than lose them.
		fmt.Fprintf(logw, "litmus: warning: inline comments rejected (%v); posting findings in the review body\n", err)
		req = p.buildReview(report, posted, false)
		err = p.Client.CreateReview(ctx, p.PR, req)
	}
	if err != nil {
		return fmt.Errorf("publisher: github: %w", err)
	}
	return nil
}

// BuildReview renders the review: inline comments for findings on the diff
// (skipping fingerprints in posted) and the summary body.
func (p *GitHubPublisher) BuildReview(report *core.ReviewReport, posted map[string]bool) github.ReviewRequest {
	return p.buildReview(report, posted, true)
}

func (p *GitHubPublisher) buildReview(report *core.ReviewReport, posted map[string]bool, inline bool) github.ReviewRequest {
	lm := git.NewLineMap(p.Diffs)
	unverified := map[string]bool{}
	for _, id := range report.UnverifiedIDs {
		unverified[id] = true
	}
	req := github.ReviewRequest{CommitID: p.CommitSHA, Event: "COMMENT"}
	var offDiff []string
	repeated := 0
	for _, f := range report.Findings {
		fp := Fingerprint(f)
		if posted[fp] {
			repeated++
			continue
		}
		a, ok := lm.Anchor(f.File, f.StartLine, f.EndLine)
		if !inline || !ok {
			offDiff = append(offDiff, offDiffEntry(f, unverified[f.ID], p.PathPrefix))
			continue
		}
		patch := f.Suggestion != "" && f.ReplacesLines && a.Exact
		c := github.ReviewComment{Path: p.repoPath(f.File), Side: "RIGHT", Line: a.StartLine}
		if patch && a.Line > a.StartLine {
			c.StartLine, c.StartSide, c.Line = a.StartLine, "RIGHT", a.Line
		}
		c.Body = commentBody(f, unverified[f.ID], patch, fp)
		req.Comments = append(req.Comments, c)
	}

	var b strings.Builder
	b.WriteString(strings.Join(Card(report, p.CommitSHA), "\n"))
	b.WriteString("\n")
	if len(offDiff) > 0 {
		fmt.Fprintf(&b, "\n**Findings outside the diff** (%d)\n\n%s\n", len(offDiff), strings.Join(offDiff, "\n\n"))
	}
	if repeated > 0 {
		fmt.Fprintf(&b, "\n_%d finding(s) unchanged since an earlier Litmus comment; not repeated._\n", repeated)
	}
	if len(report.SummaryLines) > 0 {
		b.WriteString("\n<details><summary>Run notes</summary>\n\n")
		for _, l := range report.SummaryLines {
			fmt.Fprintf(&b, "- %s\n", oneLine(l))
		}
		b.WriteString("\n</details>\n")
	}
	b.WriteString("\n" + summaryMarker(p.CommitSHA) + "\n")
	req.Body = b.String()
	return req
}

// Card renders the evidence summary card: at most MaxCardLines lines.
func Card(report *core.ReviewReport, commit string) []string {
	counts := map[core.EvidenceGrade]int{}
	for _, f := range report.Findings {
		counts[f.Grade]++
	}
	var grades []string
	for _, g := range []core.EvidenceGrade{core.GradeProven, core.GradeObserved, core.GradeInferred} {
		if counts[g] > 0 {
			grades = append(grades, fmt.Sprintf("%d %s", counts[g], g))
		}
	}
	head := fmt.Sprintf("### Litmus · %d finding%s", len(report.Findings), pluralS(len(report.Findings)))
	if len(grades) > 0 {
		head += " (" + strings.Join(grades, " · ") + ")"
	}
	s := report.Stats
	lines := []string{
		head,
		fmt.Sprintf("Reviewed `%s` against `%s` · open PRs merged: %d · mutants survived: %d/%d · fuzz inputs: %d",
			shortSHA(commit), shortSHA(report.BaseRef), s.OpenPRsChecked, s.MutantsSurvived, s.MutantsTested, s.FuzzInputsRun),
		fmt.Sprintf("Raw findings: %d · dropped (Skeptic, dedupe, cap): %d · LLM cost: $%.4f · time: %s",
			s.FindingsRaw, s.FindingsDropped, s.TotalCostUSD, s.Duration.Round(100*time.Millisecond)),
	}
	if len(report.Findings) == 0 {
		lines = append(lines, "No verified issues found.")
	}
	for i, f := range report.Findings {
		if i == cardFindings {
			lines = append(lines, fmt.Sprintf("- …and %d more", len(report.Findings)-i))
			break
		}
		lines = append(lines, fmt.Sprintf("- **%s** %s · `%s:%d` · %s", f.Grade, f.Severity, f.File, f.StartLine, oneLine(f.Title)))
	}
	lines = append(lines, "<sub>PROVEN = reproduced by execution · OBSERVED = deterministic analysis · INFERRED = LLM, survived the Skeptic</sub>")
	return lines
}

func commentBody(f core.Finding, unverified, patch bool, fp string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**%s · %s** · `%s` — %s\n\n%s\n", f.Grade, f.Severity, f.Analyzer, oneLine(f.Title), f.Body)
	if unverified {
		b.WriteString("\n_Not cross-examined by the Skeptic (no LLM available); the deterministic evidence below stands on its own._\n")
	}
	if f.Proof != "" {
		fence := fenceFor(f.Proof)
		fmt.Fprintf(&b, "\n<details><summary>Proof</summary>\n\n%stext\n%s\n%s\n\n</details>\n", fence, f.Proof, fence)
	}
	if f.Suggestion != "" {
		fence := fenceFor(f.Suggestion)
		if patch {
			fmt.Fprintf(&b, "\n%ssuggestion\n%s\n%s\n", fence, f.Suggestion, fence)
		} else if f.SuggestionFile != "" {
			fmt.Fprintf(&b, "\n**Suggested file** `%s`\n\n%s\n%s\n%s\n", f.SuggestionFile, fence, f.Suggestion, fence)
		} else {
			fmt.Fprintf(&b, "\n**Suggestion**\n\n%s\n%s\n%s\n", fence, f.Suggestion, fence)
		}
	}
	if f.Suggestion != "" || f.Grade == core.GradeProven {
		b.WriteString("\n<sub>Reply `@litmus fix` to get a verified patch.</sub>\n")
	}
	fmt.Fprintf(&b, "\n<!-- litmus:finding %s -->", fp)
	return b.String()
}

func offDiffEntry(f core.Finding, unverified bool, prefix string) string {
	loc := path.Join(prefix, f.File)
	if f.StartLine > 0 {
		loc = fmt.Sprintf("%s:%d", loc, f.StartLine)
	}
	s := fmt.Sprintf("- **%s · %s** · `%s` — %s (`%s`)\n  %s", f.Grade, f.Severity, f.Analyzer, oneLine(f.Title), loc, oneLine(f.Body))
	if unverified {
		s += " _(not cross-examined by the Skeptic)_"
	}
	if f.Proof != "" {
		fence := fenceFor(f.Proof)
		s += fmt.Sprintf("\n  <details><summary>Proof</summary>\n\n%stext\n%s\n%s\n\n  </details>", fence, f.Proof, fence)
	}
	s += fmt.Sprintf("\n  <!-- litmus:finding %s -->", Fingerprint(f))
	return s
}

func (p *GitHubPublisher) repoPath(file string) string {
	if p.PathPrefix == "" {
		return file
	}
	return path.Join(p.PathPrefix, file)
}

// Fingerprint identifies a finding across runs (its ID is stable).
func Fingerprint(f core.Finding) string {
	sum := sha256.Sum256([]byte(f.ID))
	return hex.EncodeToString(sum[:8])
}

var fingerprintRE = regexp.MustCompile(`<!-- litmus:finding ([0-9a-f]{16}) -->`)

// FingerprintsIn returns the finding fingerprints embedded in a comment body.
func FingerprintsIn(body string) []string {
	var out []string
	for _, m := range fingerprintRE.FindAllStringSubmatch(body, -1) {
		out = append(out, m[1])
	}
	return out
}

func summaryMarker(commit string) string { return "<!-- litmus:summary " + commit + " -->" }

// fenceFor returns a backtick fence longer than any run inside s.
func fenceFor(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func shortSHA(s string) string {
	if len(s) == 40 {
		return s[:12]
	}
	return s
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
