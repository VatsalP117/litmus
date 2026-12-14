package core

import (
	"fmt"
	"time"
)

// EvidenceGrade represents how strongly a Finding is backed by objective evidence.
// INVARIANT: Only deterministic Go code may assign GradeProven or GradeObserved.
// All LLM-originated findings must be stamped GradeInferred.
type EvidenceGrade int

const (
	GradeInferred EvidenceGrade = 1 // LLM reasoning — must survive Skeptic cross-exam
	GradeObserved EvidenceGrade = 2 // Deterministic AST/stat anomaly — Skeptic checks intent
	GradeProven   EvidenceGrade = 3 // Verified by execution (mutant, fuzz crash, tsc/test fail)
)

func (g EvidenceGrade) String() string {
	switch g {
	case GradeProven:
		return "PROVEN"
	case GradeObserved:
		return "OBSERVED"
	case GradeInferred:
		return "INFERRED"
	default:
		return "UNKNOWN"
	}
}

type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
)

func (s Severity) Weight() int {
	switch s {
	case SeverityCritical:
		return 4
	case SeverityHigh:
		return 3
	case SeverityMedium:
		return 2
	case SeverityLow:
		return 1
	default:
		return 0
	}
}

// Finding is the uniform output contract emitted by every Analyzer plugin.
type Finding struct {
	ID         string        `json:"id"`
	Analyzer   string        `json:"analyzer"`
	Grade      EvidenceGrade `json:"grade"`
	Severity   Severity      `json:"severity"`
	File       string        `json:"file"`
	StartLine  int           `json:"start_line"`
	EndLine    int           `json:"end_line"`
	Title      string        `json:"title"`
	Body       string        `json:"body"`
	Proof      string        `json:"proof,omitempty"`      // Objective proof (mutant diff, fuzz input, tsc error, stat ratio)
	Suggestion string        `json:"suggestion,omitempty"` // Optional verified patch or missing test
	// ReplacesLines marks Suggestion as the exact replacement text for
	// File:StartLine-EndLine, so publishers may render it as an applicable
	// patch (a GitHub ```suggestion block). Otherwise it is shown as-is.
	ReplacesLines bool `json:"replaces_lines,omitempty"`
	// SuggestionFile marks Suggestion as the complete content of a new file
	// at this path (relative to the reviewed dir), e.g. a verified test.
	SuggestionFile string  `json:"suggestion_file,omitempty"`
	Confidence     float64 `json:"confidence"`
}

// FileDiff represents parsed changes for a single file in a PR or branch diff.
type FileDiff struct {
	Path      string     `json:"path"`
	OldPath   string     `json:"old_path,omitempty"`
	IsNew     bool       `json:"is_new,omitempty"`
	IsDeleted bool       `json:"is_deleted,omitempty"`
	Hunks     []DiffHunk `json:"hunks"`
}

type DiffHunk struct {
	OldStart int      `json:"old_start"`
	OldLines int      `json:"old_lines"`
	NewStart int      `json:"new_start"`
	NewLines int      `json:"new_lines"`
	Lines    []string `json:"lines"`
}

// PullRequest is another open change request that may collide with the one
// under review (SPEC 4, openpr).
type PullRequest struct {
	Number  int      `json:"number,omitempty"` // 0 for local refs
	Ref     string   `json:"ref,omitempty"`    // branch name
	Title   string   `json:"title,omitempty"`
	URL     string   `json:"url,omitempty"`
	HeadSHA string   `json:"head_sha"`
	Files   []string `json:"files,omitempty"` // changed paths, relative to the reviewed repo dir
}

// Label is a short human name: "#12" or the ref.
func (p PullRequest) Label() string {
	if p.Number > 0 {
		return fmt.Sprintf("#%d", p.Number)
	}
	if p.Ref != "" {
		return p.Ref
	}
	if len(p.HeadSHA) > 12 {
		return p.HeadSHA[:12]
	}
	return p.HeadSHA
}

// ReviewStats summarizes harness activity for the compact triage card & trace.
type ReviewStats struct {
	Duration        time.Duration `json:"duration_ns"`
	TotalCostUSD    float64       `json:"total_cost_usd"`
	MutantsTested   int           `json:"mutants_tested"`
	MutantsSurvived int           `json:"mutants_survived"`
	OpenPRsChecked  int           `json:"open_prs_checked"`
	FuzzInputsRun   int           `json:"fuzz_inputs_run"`
	FindingsRaw     int           `json:"findings_raw"`
	FindingsDropped int           `json:"findings_dropped"`
	// LLMErrors counts LLM calls the provider failed (rate/usage limits, HTTP
	// errors); LLMFirstError is the first. Nonzero means the review ran degraded.
	LLMErrors     int    `json:"llm_errors,omitempty"`
	LLMFirstError string `json:"llm_first_error,omitempty"`
}

// ReviewReport is the final verified output passed to a Publisher.
type ReviewReport struct {
	RepoRoot     string    `json:"repo_root"`
	BaseRef      string    `json:"base_ref"`
	HeadRef      string    `json:"head_ref"`
	SummaryLines []string  `json:"summary_lines,omitempty"`
	Findings     []Finding `json:"findings"`
	// UnverifiedIDs lists kept findings the Skeptic could not cross-examine.
	UnverifiedIDs []string    `json:"unverified_ids,omitempty"`
	Stats         ReviewStats `json:"stats"`
}
