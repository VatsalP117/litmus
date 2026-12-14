package eval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SchemaVersion identifies the scorecard JSON format.
const SchemaVersion = "litmus.eval/v1"

// Settings records what the run was configured with.
type Settings struct {
	// LLM is "off" (deterministic analyzers only), "auto" (the Skeptic and
	// LLM-assisted steps run when credentials are present) or "baseline" (a
	// plain-LLM reviewer instead of Litmus, scored on location only).
	LLM       string `json:"llm"`
	Tolerance int    `json:"tolerance_lines"`
	Offline   bool   `json:"offline"`
}

// Metrics aggregates scores over a set of cases.
type Metrics struct {
	Cases   int `json:"cases"`
	Scored  int `json:"scored"`  // status ok or error
	Skipped int `json:"skipped"` // replay sources unavailable
	Errors  int `json:"errors"`
	Score
	Recall    *float64 `json:"recall"`
	Precision *float64 `json:"precision"`
	// CleanCases expect zero comments; CleanSilent is how many got none.
	CleanCases  int `json:"clean_cases"`
	CleanSilent int `json:"clean_silent"`

	// Non-deterministic measurements over scored cases.
	TotalCostUSD float64 `json:"total_cost_usd"`
	AvgCostUSD   float64 `json:"avg_cost_usd"`
	AvgLatencyMS int64   `json:"avg_latency_ms"`
	P50LatencyMS int64   `json:"p50_latency_ms"`
	P95LatencyMS int64   `json:"p95_latency_ms"`
}

// AnalyzerMetrics scores one analyzer: its findings' precision, and recall
// over the expectations that name it.
type AnalyzerMetrics struct {
	Analyzer  string   `json:"analyzer"`
	Expected  int      `json:"expected"`
	Caught    int      `json:"caught"`
	Findings  int      `json:"findings"`
	Correct   int      `json:"correct"`
	Recall    *float64 `json:"recall"`
	Precision *float64 `json:"precision"`
}

// Scorecard is the output of `litmus eval`.
type Scorecard struct {
	Schema        string   `json:"schema"`
	LitmusVersion string   `json:"litmus_version"`
	Suite         string   `json:"suite"`
	Settings      Settings `json:"settings"`
	// Fingerprint hashes every deterministic field (cases, SHAs, findings,
	// verdicts; not cost, latency or trace paths). Two runs of the same
	// suite with the LLM off produce the same fingerprint.
	Fingerprint string             `json:"fingerprint"`
	Summary     map[string]Metrics `json:"summary"` // "all", "synthetic", "replay"
	ByAnalyzer  []AnalyzerMetrics  `json:"by_analyzer"`
	Cases       []CaseResult       `json:"cases"`
}

func (sc *Scorecard) finish() {
	sc.Summary = map[string]Metrics{
		"all":       aggregate(sc.Cases, ""),
		"synthetic": aggregate(sc.Cases, "synthetic"),
		"replay":    aggregate(sc.Cases, "replay"),
	}
	sc.ByAnalyzer = byAnalyzer(sc.Cases)
	sc.Fingerprint = fingerprint(sc)
}

func aggregate(cases []CaseResult, kind string) Metrics {
	var m Metrics
	var lat []int64
	for _, c := range cases {
		if kind != "" && c.Kind != kind {
			continue
		}
		m.Cases++
		switch c.Status {
		case StatusSkipped:
			m.Skipped++
			continue
		case StatusError:
			m.Errors++
		}
		m.Scored++
		m.Score.Add(c.Score)
		if c.Clean {
			m.CleanCases++
			if c.Status == StatusOK && c.Score.Findings == 0 {
				m.CleanSilent++
			}
		}
		m.TotalCostUSD += c.CostUSD
		lat = append(lat, c.LatencyMS)
	}
	m.Recall, m.Precision = m.Score.Recall(), m.Score.Precision()
	if m.Scored > 0 {
		m.AvgCostUSD = m.TotalCostUSD / float64(m.Scored)
		var sum int64
		for _, l := range lat {
			sum += l
		}
		m.AvgLatencyMS = sum / int64(len(lat))
		sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
		m.P50LatencyMS = percentile(lat, 0.50)
		m.P95LatencyMS = percentile(lat, 0.95)
	}
	return m
}

// percentile uses the nearest-rank method on sorted values.
func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(0, min(rank, len(sorted)-1))]
}

func byAnalyzer(cases []CaseResult) []AnalyzerMetrics {
	ms := map[string]*AnalyzerMetrics{}
	get := func(name string) *AnalyzerMetrics {
		if ms[name] == nil {
			ms[name] = &AnalyzerMetrics{Analyzer: name}
		}
		return ms[name]
	}
	for _, c := range cases {
		if c.Status == StatusSkipped {
			continue
		}
		for _, e := range c.Expected {
			name := e.Analyzer
			if name == "" {
				name = "(any)"
			}
			m := get(name)
			m.Expected++
			if e.Matched {
				m.Caught++
			}
		}
		for _, f := range c.Findings {
			m := get(f.Analyzer)
			m.Findings++
			if f.Correct {
				m.Correct++
			}
		}
	}
	out := make([]AnalyzerMetrics, 0, len(ms))
	for _, m := range ms {
		m.Recall = ratio(m.Caught, m.Expected)
		m.Precision = ratio(m.Correct, m.Findings)
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Analyzer < out[j].Analyzer })
	return out
}

func fingerprint(sc *Scorecard) string {
	type det struct {
		Name, Status, Error, BaseSHA, HeadSHA string
		Score                                 Score
		Expected                              []ExpectResult
		Findings                              []FindingResult
		SkepticDropped, Unverified            int
		Notes                                 []string
	}
	cases := make([]det, len(sc.Cases))
	for i, c := range sc.Cases {
		cases[i] = det{c.Name, c.Status, c.Error, c.BaseSHA, c.HeadSHA, c.Score, c.Expected, c.Findings,
			c.SkepticDropped, c.Unverified, c.Notes}
	}
	b, _ := json.Marshal(struct {
		Schema, Version string
		Settings        Settings
		Cases           []det
	}{sc.Schema, sc.LitmusVersion, sc.Settings, cases})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// WriteFiles writes scorecard.json and scorecard.md into dir.
func (sc *Scorecard) WriteFiles(dir string) (jsonPath, mdPath string, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("eval: %w", err)
	}
	jsonPath = filepath.Join(dir, "scorecard.json")
	mdPath = filepath.Join(dir, "scorecard.md")
	b, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		return "", "", fmt.Errorf("eval: encode scorecard: %w", err)
	}
	if err := os.WriteFile(jsonPath, append(b, '\n'), 0o644); err != nil {
		return "", "", fmt.Errorf("eval: %w", err)
	}
	f, err := os.Create(mdPath)
	if err != nil {
		return "", "", fmt.Errorf("eval: %w", err)
	}
	defer f.Close()
	if err := sc.WriteMarkdown(f); err != nil {
		return "", "", err
	}
	return jsonPath, mdPath, f.Close()
}

func pct(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.0f%%", *p*100)
}

func usd(v float64) string { return fmt.Sprintf("$%.4f", v) }

func ms(v int64) string {
	if v >= 10000 {
		return fmt.Sprintf("%.1fs", float64(v)/1000)
	}
	return fmt.Sprintf("%dms", v)
}

func mdEscape(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.ReplaceAll(s, "\n", " ")
}

// WriteMarkdown renders the scorecard for humans.
func (sc *Scorecard) WriteMarkdown(w io.Writer) error {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	p("# Litmus eval scorecard\n\n")
	p("Suite `%s` · Litmus %s · LLM %s · line tolerance ±%d · fingerprint `%s`\n\n",
		sc.Suite, sc.LitmusVersion, sc.Settings.LLM, sc.Settings.Tolerance, sc.Fingerprint)
	p("Recall = expected findings caught / expected. Precision = kept findings that match ground truth / kept findings. ")
	p("Clean PRs must get zero comments. Cost and latency vary between runs; every other number is reproducible with the LLM off (same fingerprint).\n\n")
	if sc.Settings.LLM == "baseline" {
		p("**Baseline, not Litmus:** each case was reviewed by one plain LLM call (same model and diff as Litmus's llmreview, no tools, analyzers or Skeptic, capped at review.max_comments). Expectations are matched on file and lines only, ignoring the analyzer and grade they name.\n\n")
	}
	if sc.Settings.LLM == "off" {
		p("The LLM was off, so the Skeptic did not run: findings it would cross-examine are kept unverified, and intentional exceptions it would drop count as false positives.\n\n")
	}

	p("## Summary\n\n")
	p("| Scope | Cases | Caught / expected | Recall | Correct / findings | Precision | Clean PRs silent | Avg cost | Avg latency | p95 latency |\n")
	p("| :-- | --: | --: | --: | --: | --: | --: | --: | --: | --: |\n")
	for _, k := range []string{"synthetic", "replay", "all"} {
		m := sc.Summary[k]
		if m.Cases == 0 {
			continue
		}
		cases := fmt.Sprintf("%d", m.Scored)
		if m.Skipped > 0 {
			cases += fmt.Sprintf(" (+%d skipped)", m.Skipped)
		}
		if m.Errors > 0 {
			cases += fmt.Sprintf(", %d error", m.Errors)
		}
		p("| %s | %s | %d / %d | %s | %d / %d | %s | %d / %d | %s | %s | %s |\n", k, cases,
			m.Caught, m.Expected, pct(m.Recall), m.Correct, m.Findings, pct(m.Precision),
			m.CleanSilent, m.CleanCases, usd(m.AvgCostUSD), ms(m.AvgLatencyMS), ms(m.P95LatencyMS))
	}

	p("\n## By analyzer\n\n")
	p("| Analyzer | Caught / expected | Recall | Correct / findings | Precision |\n")
	p("| :-- | --: | --: | --: | --: |\n")
	for _, a := range sc.ByAnalyzer {
		p("| %s | %d / %d | %s | %d / %d | %s |\n", a.Analyzer, a.Caught, a.Expected, pct(a.Recall),
			a.Correct, a.Findings, pct(a.Precision))
	}
	for _, a := range sc.ByAnalyzer {
		if a.Analyzer == "(any)" {
			p("\n`(any)` holds expectations that do not name an analyzer, such as replay ground truth derived from a later fix commit.\n")
			break
		}
	}

	p("\n## Cases\n\n")
	p("| Case | Kind | Status | Caught / expected | Findings | False positives | Cost | Latency |\n")
	p("| :-- | :-- | :-- | --: | --: | --: | --: | --: |\n")
	for _, c := range sc.Cases {
		name := c.Name
		if c.Clean {
			name += " (clean)"
		}
		p("| %s | %s | %s | %d / %d | %d | %d | %s | %s |\n", mdEscape(name), c.Kind, c.Status,
			c.Score.Caught, c.Score.Expected, c.Score.Findings, c.Score.FalsePos, usd(c.CostUSD), ms(c.LatencyMS))
	}

	var details []string
	for _, c := range sc.Cases {
		var lines []string
		if c.Error != "" {
			lines = append(lines, fmt.Sprintf("- %s: %s", c.Status, mdEscape(c.Error)))
		}
		for _, e := range c.Expected {
			if !e.Matched {
				loc := e.File
				if e.Line > 0 {
					loc += fmt.Sprintf(":%d", e.Line)
					if e.EndLine > e.Line {
						loc += fmt.Sprintf("-%d", e.EndLine)
					}
				}
				what := e.Analyzer
				if what == "" {
					what = "any analyzer"
				}
				lines = append(lines, fmt.Sprintf("- missed: `%s` (%s)", loc, what))
			}
		}
		for _, f := range c.Findings {
			if !f.Correct {
				lines = append(lines, fmt.Sprintf("- false positive: `%s:%d` %s %s — %s (%s)", f.File, f.StartLine,
					f.Analyzer, f.Grade, mdEscape(f.Title), f.Reason))
			}
		}
		if len(lines) > 0 && c.Source != nil {
			src := c.Source.Repo
			if c.Source.PR > 0 {
				src += fmt.Sprintf(" PR #%d", c.Source.PR)
			}
			lines = append([]string{fmt.Sprintf("- source: %s (`%.12s..%.12s`)", src, c.Source.Base, c.Source.Head)}, lines...)
		}
		if len(lines) > 0 {
			details = append(details, fmt.Sprintf("### %s\n\n%s\n", c.Name, strings.Join(lines, "\n")))
		}
	}
	if len(details) > 0 {
		p("\n## Misses, false positives and errors\n\n%s", strings.Join(details, "\n"))
	}
	_, err := io.WriteString(w, b.String())
	return err
}
