package review

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/llm"
)

type trapManifest struct {
	PRFiles []string `json:"pr_files"`
	Expect  struct {
		Kept []struct {
			File, Analyzer, Grade string
		} `json:"kept"`
		DroppedBySkeptic []string `json:"dropped_by_skeptic"`
	} `json:"expect"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func requireTSPlugin(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if _, err := os.Stat(filepath.Join(repoRoot(t), "plugins", "lang-ts", "dist", "index.js")); err != nil {
		t.Skip("plugins/lang-ts not built (cd plugins/lang-ts && npm install && npm run build)")
	}
}

// materializeTrap builds a git repo whose base commit holds every trap file
// except pr_files, and whose HEAD commit adds pr_files: a realistic PR diff.
func materializeTrap(t *testing.T, name string) (string, trapManifest) {
	t.Helper()
	src := filepath.Join(repoRoot(t), "evals", "traps", name)
	var m trapManifest
	data, err := os.ReadFile(filepath.Join(src, "trap.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if strings.HasPrefix(rel, ".litmus") || strings.Contains(rel, "node_modules") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(dst, filepath.Dir(rel)), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dst
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init", "-q", "-b", "main")
	gitRun("add", "-A")
	for _, f := range m.PRFiles {
		gitRun("reset", "-q", "--", f)
	}
	gitRun("commit", "-q", "-m", "base")
	gitRun("add", "-A")
	gitRun("commit", "-q", "-m", "PR")
	return dst, m
}

// fakeMessagesAPI emulates the Anthropic Messages API with a stand-in model
// that investigates via read_file and then rules on what the code does: a
// handler that touches billingService without auth is a real defect; one that
// returns a static payload is a legitimate public exception. This is test
// scaffolding only — product code contains no knowledge of the trap.
func fakeMessagesAPI(t *testing.T, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			System   []struct{ Text string } `json:"system"`
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type    string `json:"type"`
					Text    string `json:"text"`
					Content string `json:"content"`
				} `json:"content"`
			} `json:"messages"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("fake API: bad body: %v", err)
		}
		if r.Header.Get("x-api-key") != "test-key" || len(req.System) == 0 {
			t.Errorf("fake API: missing key or system prompt")
		}
		last := req.Messages[len(req.Messages)-1]
		usage := `"usage":{"input_tokens":1200,"output_tokens":80,"cache_read_input_tokens":0,"cache_creation_input_tokens":900}`
		w.Header().Set("Content-Type", "application/json")
		for _, c := range last.Content {
			if c.Type == "tool_result" {
				verdict := `{"verdict":"drop","reason":"Static public liveness response; touches no user data or billing state."}`
				if strings.Contains(c.Content, "billingService.") {
					verdict = `{"verdict":"keep","reason":"Calls billingService.refund with request-controlled input and no requireAuth."}`
				}
				b, _ := json.Marshal(verdict)
				_, _ = io.WriteString(w, `{"model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":`+string(b)+`}],`+usage+`}`)
				return
			}
		}
		text := last.Content[0].Text
		i := strings.Index(text, "File: ")
		j := strings.Index(text[i:], " (")
		path := text[i+6 : i+j]
		_, _ = io.WriteString(w, `{"model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu_1","name":"read_file","input":{"path":"`+path+`"}}],`+usage+`}`)
	}))
}

func TestPhase1OracleMissingAuth(t *testing.T) {
	requireTSPlugin(t)
	repo, m := materializeTrap(t, "missing-auth")
	var calls atomic.Int32
	srv := fakeMessagesAPI(t, &calls)
	defer srv.Close()

	res, err := Run(context.Background(), Options{
		RepoDir:  repo,
		Base:     "HEAD~1",
		Head:     "HEAD",
		Provider: llm.NewAnthropic("test-key", srv.URL, llm.Models{Fast: "claude-haiku-4-5", Strong: "claude-sonnet-4-6"}),
		Getenv:   func(string) string { return "" },
		Log:      testWriter{t},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep := res.Report

	// Kept: exactly the expected OBSERVED finding(s).
	if len(rep.Findings) != len(m.Expect.Kept) {
		t.Fatalf("kept %d findings, want %d: %+v", len(rep.Findings), len(m.Expect.Kept), rep.Findings)
	}
	for i, want := range m.Expect.Kept {
		got := rep.Findings[i]
		if got.File != want.File || got.Analyzer != want.Analyzer || got.Grade.String() != want.Grade {
			t.Fatalf("finding %d = %s/%s/%s, want %+v", i, got.File, got.Analyzer, got.Grade, want)
		}
		if !strings.Contains(got.Proof, "5/5") || !strings.Contains(got.Proof, "requireAuth") {
			t.Errorf("proof lacks exact ratio: %s", got.Proof)
		}
	}
	// Dropped by the Skeptic, with a reason.
	dropped := map[string]string{}
	for _, r := range res.Rejections {
		if r.By == "skeptic" {
			dropped[r.Finding.File] = r.Reason
		}
	}
	for _, f := range m.Expect.DroppedBySkeptic {
		if dropped[f] == "" {
			t.Fatalf("%s not dropped by the Skeptic; rejections: %+v", f, res.Rejections)
		}
	}
	if rep.Stats.FindingsRaw != 2 || rep.Stats.FindingsDropped != 1 || rep.Stats.TotalCostUSD <= 0 {
		t.Errorf("stats = %+v", rep.Stats)
	}
	if calls.Load() != 4 {
		t.Errorf("LLM calls = %d, want 4 (2 findings x tool turn + verdict)", calls.Load())
	}

	// A valid trace.json was written with every stage represented.
	data, err := os.ReadFile(filepath.Join(repo, ".litmus", "trace.json"))
	if err != nil {
		t.Fatal(err)
	}
	var tr struct {
		Version int `json:"version"`
		Summary struct {
			Report     core.ReviewReport `json:"report"`
			Rejections []struct {
				Reason string `json:"reason"`
			} `json:"rejections"`
		} `json:"summary"`
		Events []struct {
			Stage   string         `json:"stage"`
			Message string         `json:"message"`
			Meta    map[string]any `json:"meta"`
		} `json:"events"`
	}
	if err := json.Unmarshal(data, &tr); err != nil {
		t.Fatalf("trace.json invalid: %v", err)
	}
	stages := map[string]int{}
	var llmCost float64
	for _, e := range tr.Events {
		stages[e.Stage]++
		if e.Stage == "llm" {
			if _, ok := e.Meta["input_tokens"]; !ok {
				t.Errorf("llm event without tokens: %+v", e.Meta)
			}
			llmCost += e.Meta["cost_usd"].(float64)
		}
	}
	for _, s := range []string{"setup", "analyzer", "llm", "skeptic", "verifier"} {
		if stages[s] == 0 {
			t.Errorf("trace has no %q events: %v", s, stages)
		}
	}
	if len(tr.Summary.Report.Findings) != 1 || len(tr.Summary.Rejections) != 1 || tr.Summary.Rejections[0].Reason == "" {
		t.Errorf("trace summary: %+v", tr.Summary)
	}
	if llmCost <= 0 || llmCost > 0.25 {
		t.Errorf("trace llm cost = %v", llmCost)
	}
}

func TestCheckWithoutLLMKeepsObservedUnverified(t *testing.T) {
	requireTSPlugin(t)
	repo, _ := materializeTrap(t, "missing-auth")
	res, err := Run(context.Background(), Options{
		RepoDir: repo, Base: "HEAD~1", Head: "HEAD",
		Getenv: func(string) string { return "" }, // no API key anywhere
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Report.Findings) != 2 {
		t.Fatalf("without a Skeptic both OBSERVED findings stand: %+v", res.Report.Findings)
	}
	for _, f := range res.Report.Findings {
		if f.Grade != core.GradeObserved {
			t.Fatalf("grade = %v", f.Grade)
		}
	}
	if !strings.Contains(strings.Join(res.Report.SummaryLines, "\n"), "not cross-examined") {
		t.Errorf("summary must flag unverified findings: %v", res.Report.SummaryLines)
	}
}

func TestCheckFilesModeMatchesGitMode(t *testing.T) {
	requireTSPlugin(t)
	trap := filepath.Join(repoRoot(t), "evals", "traps", "missing-auth")
	tracePath := filepath.Join(t.TempDir(), "trace.json")
	res, err := Run(context.Background(), Options{
		RepoDir: trap, Files: []string{"src/routes/refund.ts", "src/routes/health.ts"},
		NoLLM: true, TracePath: tracePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Report.Findings) != 2 {
		t.Fatalf("findings: %+v", res.Report.Findings)
	}
	if _, err := os.Stat(tracePath); err != nil {
		t.Fatal(err)
	}
}

func TestEmptyDiff(t *testing.T) {
	repo, _ := materializeTrap(t, "missing-auth")
	res, err := Run(context.Background(), Options{RepoDir: repo, Base: "HEAD", Head: "HEAD", NoLLM: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Report.Findings) != 0 || len(res.Report.SummaryLines) == 0 {
		t.Fatalf("report: %+v", res.Report)
	}
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}
