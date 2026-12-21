package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
)

type GitHubReviewComment struct {
	Path     string `json:"path"`
	Position int    `json:"position"`
	Body     string `json:"body"`
}

type GitHubReviewPayload struct {
	CommitID string                `json:"commit_id,omitempty"`
	Body     string                `json:"body"`
	Event    string                `json:"event"`
	Comments []GitHubReviewComment `json:"comments,omitempty"`
}

// GitHubPublisher posts a single batched PR review with verified hunk positions,
// evidence badges, suggestion blocks, and a compact <=10-line summary card.
type GitHubPublisher struct {
	Owner      string
	Repo       string
	PRNumber   int
	CommitSHA  string
	Token      string
	BaseURL    string
	Diffs      []core.FileDiff
	DryRun     bool
	DryRunOut  io.Writer
	HTTPClient *http.Client
}

func (p *GitHubPublisher) BuildPayload(report *core.ReviewReport) GitHubReviewPayload {
	diffByPath := make(map[string]core.FileDiff, len(p.Diffs))
	for _, fd := range p.Diffs {
		diffByPath[fd.Path] = fd
	}

	var inlineComments []GitHubReviewComment
	var unanchored []core.Finding

	for _, f := range report.Findings {
		fd, inPR := diffByPath[f.File]
		if !inPR {
			unanchored = append(unanchored, f)
			continue
		}
		targetLine, ok := git.NearestDiffLine(fd, f.StartLine)
		if !ok {
			unanchored = append(unanchored, f)
			continue
		}
		pos, ok := git.MapLineToGitHubPosition(fd, targetLine)
		if !ok {
			unanchored = append(unanchored, f)
			continue
		}
		inlineComments = append(inlineComments, GitHubReviewComment{
			Path:     f.File,
			Position: pos,
			Body:     formatGitHubComment(f),
		})
	}

	body := formatGitHubSummaryCard(report, unanchored)
	return GitHubReviewPayload{
		CommitID: p.CommitSHA,
		Body:     body,
		Event:    "COMMENT",
		Comments: inlineComments,
	}
}

func (p *GitHubPublisher) Publish(ctx context.Context, report *core.ReviewReport) error {
	payload := p.BuildPayload(report)
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("github publisher: marshal review: %w", err)
	}

	if p.DryRun {
		if p.DryRunOut != nil {
			_, _ = p.DryRunOut.Write(append(encoded, '\n'))
		}
		return nil
	}

	if p.Owner == "" || p.Repo == "" || p.PRNumber <= 0 {
		return fmt.Errorf("github publisher: owner, repo, and pr number are required")
	}
	baseURL := strings.TrimRight(p.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews", baseURL, p.Owner, p.Repo, p.PRNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("github publisher: build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if p.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.Token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("github publisher: http post: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("github publisher: status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func formatGitHubComment(f core.Finding) string {
	var b strings.Builder
	badge := "🔵 INFERRED"
	switch f.Grade {
	case core.GradeProven:
		badge = "🟢 PROVEN"
	case core.GradeObserved:
		badge = "🟡 OBSERVED"
	}
	fmt.Fprintf(&b, "**[%s · %s]** %s (`%s`)\n\n", badge, strings.ToUpper(string(f.Severity)), f.Title, f.Analyzer)
	b.WriteString(f.Body + "\n")
	if f.Proof != "" {
		fmt.Fprintf(&b, "\n**Evidence:** `%s`\n", strings.ReplaceAll(f.Proof, "`", "'"))
	}
	if f.Suggestion != "" {
		trimmed := strings.TrimRight(f.Suggestion, "\n")
		if strings.Contains(trimmed, "```") {
			fmt.Fprintf(&b, "\n%s\n", trimmed)
		} else {
			fmt.Fprintf(&b, "\n```suggestion\n%s\n```\n", trimmed)
		}
	}
	return b.String()
}

// formatGitHubSummaryCard produces a concise <=10-line evidence triage card.
func formatGitHubSummaryCard(report *core.ReviewReport, unanchored []core.Finding) string {
	var proven, observed, inferred int
	for _, f := range report.Findings {
		switch f.Grade {
		case core.GradeProven:
			proven++
		case core.GradeObserved:
			observed++
		case core.GradeInferred:
			inferred++
		}
	}

	lines := []string{
		"### Litmus Evidence Review",
		fmt.Sprintf("- **Findings:** %d kept (`%d PROVEN` · `%d OBSERVED` · `%d INFERRED`) · %d filtered by Skeptic/cap", len(report.Findings), proven, observed, inferred, report.Stats.FindingsDropped),
		fmt.Sprintf("- **Telemetry:** Duration `%s` · Cost `$%.4f` · Mutants `%d/%d survived` · Open PRs `%d` · Fuzz inputs `%d`",
			report.Stats.Duration.Round(time.Millisecond),
			report.Stats.TotalCostUSD,
			report.Stats.MutantsSurvived,
			report.Stats.MutantsTested,
			report.Stats.OpenPRsChecked,
			report.Stats.FuzzInputsRun,
		),
	}

	if len(unanchored) > 0 {
		lines = append(lines, "- **Cross-file / repo-level findings:**")
		for _, f := range unanchored {
			if len(lines) >= 9 {
				break
			}
			lines = append(lines, fmt.Sprintf("  - `[%s]` `%s:%d` — %s (`%s`)", f.Grade.String(), f.File, f.StartLine, f.Title, f.Proof))
		}
	}
	if len(lines) > 10 {
		lines = lines[:10]
	}
	return strings.Join(lines, "\n")
}
