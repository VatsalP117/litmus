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
	"sync"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/github"
	"github.com/vatsalpatel/litmus/internal/publisher"
)

type overlayManifest struct {
	Base    string   `json:"base"`
	PR      string   `json:"pr"`
	OpenPRs []string `json:"open_prs"`
	Expect  struct {
		Kept []struct {
			File, Analyzer, Grade string
			Line                  int
			CollidesWith          string `json:"collides_with"`
			Kind                  string `json:"kind"`
			Counterexample        string `json:"counterexample"`
			Error                 string `json:"error"`
		} `json:"kept"`
		TextConflicts []string `json:"text_conflicts"`
		NoFinding     []string `json:"no_finding"`
	} `json:"expect"`
}

// materializeOverlayTrap builds a git repo from an overlay trap: main = base/,
// branch pr = base/ + pr/, and one branch per open-prs/<name>/ overlay. The
// repo is left on branch pr.
func materializeOverlayTrap(t *testing.T, name string) (string, overlayManifest) {
	t.Helper()
	src := filepath.Join(repoRoot(t), "evals", "traps", name)
	var m overlayManifest
	data, err := os.ReadFile(filepath.Join(src, "trap.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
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
	overlay := func(dir string) {
		t.Helper()
		root := filepath.Join(src, dir)
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(root, p)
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
	}
	gitRun("init", "-q", "-b", "main")
	overlay(m.Base)
	gitRun("add", "-A")
	gitRun("commit", "-q", "-m", "base")
	for _, pr := range m.OpenPRs {
		gitRun("checkout", "-q", "-b", pr, "main")
		overlay(filepath.Join("open-prs", pr))
		gitRun("add", "-A")
		gitRun("commit", "-q", "-m", pr)
	}
	gitRun("checkout", "-q", "-b", "pr", "main")
	overlay(m.PR)
	gitRun("add", "-A")
	gitRun("commit", "-q", "-m", "change under review")
	return dst, m
}

func TestPhase2OracleOpenPRCollision(t *testing.T) {
	requireTSPlugin(t)
	repo, m := materializeOverlayTrap(t, "openpr-collision")

	res, err := Run(context.Background(), Options{
		RepoDir: repo, Base: "main", Head: "pr", MergeBase: true,
		OpenPRRefs: m.OpenPRs, NoLLM: true, Log: testWriter{t},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep := res.Report
	for _, l := range rep.SummaryLines {
		if strings.Contains(l, "failed") {
			t.Errorf("summary reports a failure: %s", l)
		}
	}
	var got []core.Finding
	for _, f := range rep.Findings {
		if f.Analyzer == "openpr" {
			got = append(got, f)
		}
	}
	if len(got) != len(m.Expect.Kept) {
		t.Fatalf("openpr findings = %+v, want %+v", got, m.Expect.Kept)
	}
	for i, want := range m.Expect.Kept {
		f := got[i]
		if f.File != want.File || f.StartLine != want.Line || f.Grade.String() != want.Grade {
			t.Fatalf("finding %d at %s:%d grade %s, want %+v", i, f.File, f.StartLine, f.Grade, want)
		}
		if !strings.Contains(f.Title, want.CollidesWith) {
			t.Errorf("title %q does not name %s", f.Title, want.CollidesWith)
		}
		for _, s := range []string{"src/invoice.ts:6", "TS2554", "Expected 2 arguments, but got 1.", "related src/money.ts:6",
			"typecheck head", ": pass"} {
			if !strings.Contains(f.Proof, s) {
				t.Errorf("proof lacks %q:\n%s", s, f.Proof)
			}
		}
	}
	if rep.Stats.OpenPRsChecked != len(m.OpenPRs) {
		t.Errorf("open PRs checked = %d, want %d", rep.Stats.OpenPRsChecked, len(m.OpenPRs))
	}

	// The trace records why every other PR produced no finding.
	data, err := os.ReadFile(res.TracePath)
	if err != nil {
		t.Fatal(err)
	}
	var tr struct {
		Events []struct {
			Component, Message string
			Meta               map[string]any
		} `json:"events"`
	}
	if err := json.Unmarshal(data, &tr); err != nil {
		t.Fatal(err)
	}
	outcome := map[string]string{}
	for _, e := range tr.Events {
		if e.Component == "openpr" {
			if pr, ok := e.Meta["pr"].(string); ok {
				outcome[pr] = e.Message
			}
		}
	}
	for _, pr := range m.Expect.TextConflicts {
		if outcome[pr] != "text merge conflict" {
			t.Errorf("%s: outcome %q, want text merge conflict", pr, outcome[pr])
		}
	}
	if outcome["greeting"] != "clean merge typechecks" {
		t.Errorf("greeting: outcome %q", outcome["greeting"])
	}
	if outcome["broken-alone"] != "merge fails typecheck, but not because of the merge" {
		t.Errorf("broken-alone: outcome %q", outcome["broken-alone"])
	}

	// The user's checkout is untouched and no worktrees are left registered.
	out, _ := exec.Command("git", "-C", repo, "status", "--porcelain=v1", "--branch", "--untracked-files=no").Output()
	if strings.TrimSpace(string(out)) != "## pr" {
		t.Errorf("user repo state changed: %q", out)
	}
	wts, _ := exec.Command("git", "-C", repo, "worktree", "list").Output()
	if n := strings.Count(strings.TrimSpace(string(wts)), "\n"); n != 0 {
		t.Errorf("worktrees left behind:\n%s", wts)
	}

	// Publishing to GitHub places the PROVEN finding inline on the changed
	// signature line (RIGHT side) of the PR diff.
	gh := &fakeGitHub{}
	srv := httptest.NewServer(gh)
	defer srv.Close()
	pub := &publisher.GitHubPublisher{
		Client:    &github.Client{BaseURL: srv.URL, Token: "t", Owner: "o", Repo: "r", HTTP: srv.Client()},
		PR:        7,
		CommitSHA: strings.Repeat("a", 40),
		Diffs:     res.Diffs,
	}
	if err := pub.Publish(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	if len(gh.reviews) != 1 {
		t.Fatalf("reviews posted: %d", len(gh.reviews))
	}
	r := gh.reviews[0]
	if r.Event != "COMMENT" || len(r.Comments) != 1 {
		t.Fatalf("review: %+v", r)
	}
	c := r.Comments[0]
	if c.Path != "src/money.ts" || c.Line != 6 || c.Side != "RIGHT" || c.StartLine != 0 {
		t.Fatalf("inline comment placement: %+v", c)
	}
	if !strings.Contains(c.Body, "**PROVEN · high**") || !strings.Contains(c.Body, "invoice-export") {
		t.Errorf("comment body: %s", c.Body)
	}
	// A second run on the same commit posts nothing new.
	if err := pub.Publish(context.Background(), rep); err != nil {
		t.Fatal(err)
	}
	if len(gh.reviews) != 1 {
		t.Fatalf("re-run posted a duplicate review")
	}
}

// fakeGitHub records posted reviews and serves them back on list calls.
type fakeGitHub struct {
	mu      sync.Mutex
	reviews []github.ReviewRequest
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
		var req github.ReviewRequest
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		g.reviews = append(g.reviews, req)
		_, _ = io.WriteString(w, `{"id":1}`)
	case strings.HasSuffix(r.URL.Path, "/reviews"):
		var out []github.Review
		for i, rv := range g.reviews {
			out = append(out, github.Review{ID: int64(i + 1), Body: rv.Body})
		}
		_ = json.NewEncoder(w).Encode(out)
	case strings.HasSuffix(r.URL.Path, "/comments"):
		var out []github.ReviewComment
		for _, rv := range g.reviews {
			out = append(out, rv.Comments...)
		}
		_ = json.NewEncoder(w).Encode(out)
	default:
		http.NotFound(w, r)
	}
}
