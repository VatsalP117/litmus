package eval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vatsalpatel/litmus/internal/evalcase"
	"github.com/vatsalpatel/litmus/internal/review"
)

// Case statuses.
const (
	StatusOK      = "ok"
	StatusSkipped = "skipped" // replay source unavailable; excluded from metrics
	StatusError   = "error"   // setup or review failed; expectations count as missed
)

// Options configures an eval run.
type Options struct {
	// Suite is a directory of cases (or a single case directory).
	Suite string
	// Cases, when set, runs only cases with these names.
	Cases []string
	// Kind, when "synthetic" or "replay", runs only cases of that kind.
	Kind string
	// OutDir receives per-case traces (OutDir/traces/<case>.json). Empty
	// keeps traces in each case's temporary repo (discarded).
	OutDir string
	// CacheDir holds bare clones of replay sources.
	CacheDir string
	// Offline forbids fetching replay sources that are not cached.
	Offline bool
	// NoLLM disables the LLM (Skeptic and LLM-assisted analyzer steps).
	NoLLM bool
	// Baseline replaces the Litmus pipeline with a plain-LLM reviewer (one
	// call, same model and diff, no tools/analyzers/Skeptic) and scores it on
	// location only, for comparison.
	Baseline bool
	// Tolerance is the line slack for matching (default DefaultTolerance).
	Tolerance int
	// CaseTimeout bounds one case's review (default 10m).
	CaseTimeout time.Duration
	// Version is the Litmus version recorded in the scorecard.
	Version string
	// Log receives progress lines; nil discards.
	Log io.Writer

	// ReviewTemplate supplies review.Options fields shared by every case
	// (Provider, Getenv, PluginCommand). Repo, refs, trace path and NoLLM
	// are set per case.
	ReviewTemplate review.Options
	// Parallel is how many cases run at once (values below 1 mean 1).
	// Latency is measured per case, so contention shows up in it.
	Parallel int
	// RunReview replaces review.Run (tests).
	RunReview func(context.Context, review.Options) (*review.Result, error)
}

// CaseResult is one case's outcome.
type CaseResult struct {
	Name        string           `json:"name"`
	Kind        string           `json:"kind"`
	Layout      string           `json:"layout"`
	Description string           `json:"description"`
	Tags        []string         `json:"tags,omitempty"`
	Clean       bool             `json:"clean"`
	Status      string           `json:"status"`
	Error       string           `json:"error,omitempty"`
	Source      *evalcase.Source `json:"source,omitempty"`
	BaseSHA     string           `json:"base_sha,omitempty"`
	HeadSHA     string           `json:"head_sha,omitempty"`
	Score       Score            `json:"score"`
	Expected    []ExpectResult   `json:"expected"`
	Findings    []FindingResult  `json:"findings"`
	// SkepticDropped counts findings the Skeptic refuted; Unverified counts
	// kept findings it could not cross-examine.
	SkepticDropped int      `json:"skeptic_dropped"`
	Unverified     int      `json:"unverified"`
	Notes          []string `json:"notes,omitempty"`

	// Non-deterministic measurements (excluded from the fingerprint).
	CostUSD   float64 `json:"cost_usd"`
	LatencyMS int64   `json:"latency_ms"`
	TracePath string  `json:"trace_path,omitempty"`
}

// Run executes the suite and returns its scorecard. Case failures are
// recorded in the scorecard; only an unusable suite returns an error.
func Run(ctx context.Context, opt Options) (*Scorecard, error) {
	if opt.Tolerance <= 0 {
		opt.Tolerance = DefaultTolerance
	}
	if opt.CaseTimeout <= 0 {
		opt.CaseTimeout = 10 * time.Minute
	}
	if opt.Baseline && opt.NoLLM {
		return nil, errors.New("eval: --baseline needs the LLM; drop --no-llm")
	}
	runReview := opt.RunReview
	if runReview == nil {
		runReview = review.Run
		if opt.Baseline {
			runReview = BaselineReview
		}
	}
	logw := opt.Log
	if logw == nil {
		logw = io.Discard
	}
	cases, err := evalcase.LoadSuite(opt.Suite)
	if err != nil {
		return nil, err
	}
	cases, err = filterCases(cases, opt.Cases, opt.Kind)
	if err != nil {
		return nil, err
	}
	if opt.CacheDir == "" {
		if dir, cerr := os.UserCacheDir(); cerr == nil {
			opt.CacheDir = filepath.Join(dir, "litmus", "eval")
		}
	}
	var traceDir string
	if opt.OutDir != "" {
		traceDir = filepath.Join(opt.OutDir, "traces")
		if err := os.MkdirAll(traceDir, 0o755); err != nil {
			return nil, fmt.Errorf("eval: %w", err)
		}
	}

	sc := &Scorecard{
		Schema: SchemaVersion, LitmusVersion: opt.Version, Suite: filepath.ToSlash(opt.Suite),
		Settings: Settings{LLM: llmSetting(opt.NoLLM, opt.Baseline), Tolerance: opt.Tolerance, Offline: opt.Offline},
	}
	// Cases are independent (each materializes into its own temp dir), so they
	// run concurrently. Replay cases share the clone cache, whose git fetches
	// must not overlap, so they take turns.
	parallel := max(1, min(opt.Parallel, len(cases)))
	results := make([]CaseResult, len(cases))
	var (
		next, done        int
		mu, logMu, replay sync.Mutex
		wg                sync.WaitGroup
	)
	for w := 0; w < parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				mu.Lock()
				i := next
				next++
				mu.Unlock()
				if i >= len(cases) {
					return
				}
				c := cases[i]
				if c.Kind() == "replay" {
					replay.Lock()
				}
				cr := runCase(ctx, c, opt, traceDir, runReview)
				if c.Kind() == "replay" {
					replay.Unlock()
				}
				results[i] = cr
				logMu.Lock()
				done++
				fmt.Fprintf(logw, "[%d/%d] %s (%s) ... ", done, len(cases), c.Name, c.Kind())
				switch cr.Status {
				case StatusOK:
					fmt.Fprintf(logw, "caught %d/%d, %d finding(s), %d false positive(s), %dms\n",
						cr.Score.Caught, cr.Score.Expected, cr.Score.Findings, cr.Score.FalsePos, cr.LatencyMS)
				default:
					fmt.Fprintf(logw, "%s: %s\n", cr.Status, cr.Error)
				}
				logMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	sc.Cases = results
	sc.finish()
	return sc, nil
}

func llmSetting(noLLM, baseline bool) string {
	if baseline {
		return "baseline"
	}
	if noLLM {
		return "off"
	}
	return "auto"
}

func filterCases(cases []*evalcase.Case, names []string, kind string) ([]*evalcase.Case, error) {
	switch kind {
	case "", "all", "synthetic", "replay":
	default:
		return nil, fmt.Errorf("eval: unknown case kind %q (want synthetic, replay or all)", kind)
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	found := map[string]bool{}
	var out []*evalcase.Case
	for _, c := range cases {
		if len(want) > 0 && !want[c.Name] {
			continue
		}
		found[c.Name] = true
		if kind != "" && kind != "all" && c.Kind() != kind {
			continue
		}
		out = append(out, c)
	}
	var missing []string
	for n := range want {
		if !found[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("eval: no such case(s): %s", strings.Join(missing, ", "))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("eval: no cases selected")
	}
	return out, nil
}

func runCase(ctx context.Context, c *evalcase.Case, opt Options, traceDir string,
	runReview func(context.Context, review.Options) (*review.Result, error)) CaseResult {
	cr := CaseResult{
		Name: c.Name, Kind: c.Kind(), Layout: c.Layout(), Description: c.Description, Tags: c.Tags,
		Clean: c.Clean(), Source: c.Source, Expected: []ExpectResult{}, Findings: []FindingResult{},
	}
	tmp := ""
	clean := func(s string) string {
		if tmp == "" {
			return s
		}
		return strings.ReplaceAll(s, tmp, "$CASE_TMP")
	}
	fail := func(status string, err error, exp []evalcase.Expectation) CaseResult {
		cr.Status, cr.Error = status, clean(err.Error())
		if status == StatusError {
			// A broken case still owes its expectations.
			cr.Score, cr.Expected, cr.Findings = ScoreCase(exp, nil, nil, nil, opt.Tolerance)
		}
		return cr
	}

	tmp, err := os.MkdirTemp("", "litmus-eval-"+c.Name+"-")
	if err != nil {
		tmp = ""
		return fail(StatusError, err, c.Expect.Kept)
	}
	defer os.RemoveAll(tmp)

	cctx, cancel := context.WithTimeout(ctx, opt.CaseTimeout)
	defer cancel()
	repo, err := evalcase.Materialize(cctx, c, filepath.Join(tmp, "repo"),
		evalcase.Options{CacheDir: opt.CacheDir, Offline: opt.Offline})
	if err != nil {
		if errors.Is(err, evalcase.ErrUnavailable) {
			return fail(StatusSkipped, err, nil)
		}
		return fail(StatusError, err, c.Expect.Kept)
	}
	cr.BaseSHA, cr.HeadSHA = repo.BaseSHA, repo.HeadSHA
	for _, e := range repo.Expect.Kept {
		if e.Note != "" {
			cr.Notes = append(cr.Notes, fmt.Sprintf("expect %s:%d-%d (%s)", e.File, e.Line, max(e.EndLine, e.Line), e.Note))
		}
	}

	ro := opt.ReviewTemplate
	ro.RepoDir = repo.Dir
	ro.Base, ro.Head = repo.Base, repo.Head
	ro.MergeBase = true
	ro.Files = nil
	ro.OpenPRs = nil
	ro.OpenPRRefs = repo.OpenPRRefs
	ro.NoLLM = opt.NoLLM || ro.NoLLM
	if traceDir != "" {
		ro.TracePath = filepath.Join(traceDir, c.Name+".json")
		cr.TracePath = filepath.ToSlash(filepath.Join("traces", c.Name+".json"))
	} else {
		ro.TracePath = filepath.Join(tmp, "trace.json")
	}

	start := time.Now()
	res, err := runReview(cctx, ro)
	cr.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		return fail(StatusError, fmt.Errorf("review: %w", err), repo.Expect.Kept)
	}
	rep := res.Report
	cr.Status = StatusOK
	cr.CostUSD = rep.Stats.TotalCostUSD
	cr.SkepticDropped = len(res.Rejections)
	cr.Unverified = len(rep.UnverifiedIDs)
	for _, l := range rep.SummaryLines {
		if strings.HasPrefix(l, "Analyzer ") || strings.Contains(l, "unavailable") || strings.Contains(l, "disabled") {
			cr.Notes = append(cr.Notes, clean(l))
		}
	}
	exp := repo.Expect.Kept
	if opt.Baseline {
		exp = locationOnly(exp)
	}
	cr.Score, cr.Expected, cr.Findings = ScoreCase(exp, c.Expect.DroppedBySkeptic,
		rep.Findings, rep.UnverifiedIDs, opt.Tolerance)
	if n := rep.Stats.LLMErrors; n > 0 && !ro.NoLLM {
		// The review "succeeded" without the LLM steps that failed (e.g. a
		// provider usage limit); scoring it as an LLM run would be misleading.
		cr.Status = StatusError
		cr.Error = clean(fmt.Sprintf("%d LLM call(s) failed (review ran degraded): %s", n, rep.Stats.LLMFirstError))
	}
	return cr
}
