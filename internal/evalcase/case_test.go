package evalcase

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestValidate(t *testing.T) {
	sha := strings.Repeat("a", 40)
	ok := func() Case {
		return Case{Name: "x", Description: "d", Base: "base", PR: "pr"}
	}
	for _, tc := range []struct {
		name string
		mut  func(*Case)
		want string // substring of the error; "" means valid
	}{
		{"overlay ok", func(c *Case) {}, ""},
		{"bad name", func(c *Case) { c.Name = "Has Space" }, "name"},
		{"no description", func(c *Case) { c.Description = "" }, "description"},
		{"overlay without pr", func(c *Case) { c.PR = "" }, "base and pr"},
		{"escaping overlay", func(c *Case) { c.OpenPRs = []string{"../x"} }, "relative path"},
		{"files without pr_files", func(c *Case) { c.Base, c.PR = "", "" }, "pr_files"},
		{"files ok", func(c *Case) { c.Base, c.PR, c.PRFiles = "", "", []string{"src/a.ts"} }, ""},
		{"absolute pr file", func(c *Case) { c.Base, c.PR, c.PRFiles = "", "", []string{"/etc/passwd"} }, "relative path"},
		{"expectation without file", func(c *Case) { c.Expect.Kept = []Expectation{{Line: 3}} }, "file is required"},
		{"bad grade", func(c *Case) { c.Expect.Kept = []Expectation{{File: "a.ts", Grade: "SURE"}} }, "unknown grade"},
		{"inverted range", func(c *Case) { c.Expect.Kept = []Expectation{{File: "a.ts", Line: 5, EndLine: 2}} }, "end_line"},
		{"replay ok", func(c *Case) {
			c.Base, c.PR = "", ""
			c.Source = &Source{Repo: "https://github.com/o/r", Base: sha, Head: sha, Fix: sha, Tools: []string{"vitest@2.1.9", "@types/node@22.0.0"}}
		}, ""},
		{"replay short sha", func(c *Case) {
			c.Base, c.PR = "", ""
			c.Source = &Source{Repo: "https://github.com/o/r", Base: "abc123", Head: sha}
		}, "40-hex"},
		{"replay http", func(c *Case) {
			c.Base, c.PR = "", ""
			c.Source = &Source{Repo: "git@github.com:o/r", Base: sha, Head: sha}
		}, "https"},
		{"replay unpinned tool", func(c *Case) {
			c.Base, c.PR = "", ""
			c.Source = &Source{Repo: "https://github.com/o/r", Base: sha, Head: sha, Tools: []string{"vitest@^2"}}
		}, "exact version"},
		{"replay tool flag injection", func(c *Case) {
			c.Base, c.PR = "", ""
			c.Source = &Source{Repo: "https://github.com/o/r", Base: sha, Head: sha, Tools: []string{"--registry=http://evil@1.0.0"}}
		}, "exact version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ok()
			tc.mut(&c)
			err := c.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

func TestLayoutKindClean(t *testing.T) {
	sha := strings.Repeat("b", 40)
	for _, tc := range []struct {
		c            Case
		layout, kind string
		clean        bool
	}{
		{Case{PRFiles: []string{"a"}}, LayoutFiles, "synthetic", true},
		{Case{Base: "b", PR: "p", Expect: Expect{Kept: []Expectation{{File: "a"}}}}, LayoutOverlay, "synthetic", false},
		{Case{Source: &Source{Base: sha, Head: sha}}, LayoutReplay, "replay", true},
		{Case{Source: &Source{Base: sha, Head: sha, Fix: sha}}, LayoutReplay, "replay", false},
	} {
		if got := tc.c.Layout(); got != tc.layout {
			t.Errorf("layout = %s, want %s", got, tc.layout)
		}
		if got := tc.c.Kind(); got != tc.kind {
			t.Errorf("kind = %s, want %s", got, tc.kind)
		}
		if got := tc.c.Clean(); got != tc.clean {
			t.Errorf("%+v clean = %v, want %v", tc.c, got, tc.clean)
		}
	}
}

// The checked-in suite must load: every manifest valid, names unique, and
// both clean and bug cases present for each kind.
func TestLoadRepoSuite(t *testing.T) {
	cases, err := LoadSuite(filepath.Join(repoRoot(t), "evals"))
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, c := range cases {
		key := c.Kind() + "/bug"
		if c.Clean() {
			key = c.Kind() + "/clean"
		}
		count[key]++
	}
	for _, k := range []string{"synthetic/bug", "synthetic/clean", "replay/bug", "replay/clean"} {
		if count[k] == 0 {
			t.Errorf("suite has no %s case (%v)", k, count)
		}
	}
	// Synthetic cases sort before replays, by name within a kind.
	for i := 1; i < len(cases); i++ {
		a, b := cases[i-1], cases[i]
		if a.Kind() == b.Kind() && a.Name >= b.Name || a.Kind() == "replay" && b.Kind() == "synthetic" {
			t.Errorf("suite order: %s (%s) before %s (%s)", a.Name, a.Kind(), b.Name, b.Kind())
		}
	}
	// A single case directory is a suite of one.
	one, err := LoadSuite(filepath.Join(repoRoot(t), "evals", "traps", "weak-tests"))
	if err != nil || len(one) != 1 || one[0].Name != "weak-tests" {
		t.Fatalf("single-case suite: %v %v", one, err)
	}
}

func TestLoadSuiteRejectsDuplicatesAndUnknownFields(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a/trap.json", `{"name":"same","description":"d","pr_files":["x.ts"]}`)
	write("b/trap.json", `{"name":"same","description":"d","pr_files":["x.ts"]}`)
	if _, err := LoadSuite(dir); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("err = %v, want duplicate", err)
	}
	write("b/trap.json", `{"name":"other","description":"d","pr_files":["x.ts"],"expectt":{}}`)
	if _, err := LoadSuite(dir); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("err = %v, want unknown field", err)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitOut(context.Background(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMaterializeFilesAndOverlay(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"missing-auth", "openpr-collision"} {
		c, err := LoadCase(filepath.Join(repoRoot(t), "evals", "traps", name))
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(t.TempDir(), "repo")
		r, err := Materialize(ctx, c, dst, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := gitIn(t, dst, "rev-parse", "--abbrev-ref", "HEAD"); got != HeadBranch {
			t.Errorf("%s: checked out %s", name, got)
		}
		if gitIn(t, dst, "rev-parse", "pr~1") != r.BaseSHA {
			t.Errorf("%s: pr is not one commit on top of main", name)
		}
		changed := gitIn(t, dst, "diff", "--name-only", "main", "pr")
		switch name {
		case "missing-auth":
			if changed != "src/routes/health.ts\nsrc/routes/refund.ts" {
				t.Errorf("missing-auth PR diff = %q", changed)
			}
			if _, err := os.Stat(filepath.Join(dst, "trap.json")); err == nil {
				t.Error("trap.json was copied into the repo")
			}
		case "openpr-collision":
			if changed != "src/cart.ts\nsrc/money.ts" {
				t.Errorf("openpr PR diff = %q", changed)
			}
			if len(r.OpenPRRefs) != 4 {
				t.Errorf("open PR refs = %v", r.OpenPRRefs)
			}
			for _, pr := range r.OpenPRRefs {
				if gitIn(t, dst, "merge-base", pr, "main") != r.BaseSHA {
					t.Errorf("open PR %s does not branch from main", pr)
				}
			}
		}
		// Materialization is deterministic: same content, dates and
		// identity give the same commit SHAs every time.
		r2, err := Materialize(ctx, c, filepath.Join(t.TempDir(), "repo"), Options{})
		if err != nil {
			t.Fatal(err)
		}
		if r2.HeadSHA != r.HeadSHA || r2.BaseSHA != r.BaseSHA {
			t.Errorf("%s: SHAs differ between materializations", name)
		}
	}
}

func TestMaterializeRefusesNonEmptyDst(t *testing.T) {
	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "x"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Case{Name: "x", Description: "d", PRFiles: []string{"a"}, Dir: t.TempDir()}
	if _, err := Materialize(context.Background(), c, dst, Options{}); err == nil {
		t.Fatal("materialized into a non-empty directory")
	}
}

// upstream builds a local "upstream" repo: the PR introduces a bug on line 3,
// a later unrelated commit rewrites line 6, and the fix rewrites both lines 3
// and 6 (plus a test). Only line 3 is the PR's fault.
func upstream(t *testing.T) (dir string, src *Source) {
	t.Helper()
	dir = t.TempDir()
	ctx := context.Background()
	write := func(rel, body string) {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) string {
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-q", "-m", msg)
		return gitIn(t, dir, "rev-parse", "HEAD")
	}
	if err := gitRun(ctx, dir, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	write("pkg/src/m.ts", "export function f(xs: number[]) {\n  let best = -Infinity;\n  for (let i = 0; i < xs.length; i++) {\n    if (xs[i]! > best) best = xs[i]!;\n  }\n  return best; // v1\n}\n")
	base := commit("base")
	write("pkg/src/m.ts", "export function f(xs: number[]) {\n  let best = -Infinity;\n  for (let i = 1; i < xs.length; i++) {\n    if (xs[i]! > best) best = xs[i]!;\n  }\n  return best; // v1\n}\n")
	write("pkg/test/m.test.ts", "// test\n")
	head := commit("PR: start at 1")
	write("pkg/src/m.ts", "export function f(xs: number[]) {\n  let best = -Infinity;\n  for (let i = 1; i < xs.length; i++) {\n    if (xs[i]! > best) best = xs[i]!;\n  }\n  return best; // v2\n}\n")
	commit("later unrelated edit")
	write("pkg/src/m.ts", "export function f(xs: number[]) {\n  let best = -Infinity;\n  for (let i = 0; i < xs.length; i++) {\n    if (xs[i]! > best) best = xs[i]!;\n  }\n  return best; // v3\n}\n")
	write("pkg/test/m.test.ts", "// test, now with the regression\n")
	fix := commit("fix")
	return dir, &Source{Repo: dir, Base: base, Head: head, Fix: fix, Subdir: "pkg"}
}

func TestMaterializeReplayDerivesGroundTruthFromFix(t *testing.T) {
	ctx := context.Background()
	up, src := upstream(t)
	c := &Case{Name: "replay", Description: "d", Source: src}
	cache := t.TempDir()
	dst := filepath.Join(t.TempDir(), "repo")
	r, err := Materialize(ctx, c, dst, Options{CacheDir: cache})
	if err != nil {
		t.Fatal(err)
	}
	if r.Dir != filepath.Join(dst, "pkg") || r.BaseSHA != src.Base || r.HeadSHA != src.Head {
		t.Fatalf("repo = %+v", r)
	}
	if got := gitIn(t, dst, "rev-parse", "--abbrev-ref", "HEAD"); got != HeadBranch {
		t.Errorf("checked out %s", got)
	}
	if len(r.Expect.Kept) != 1 {
		t.Fatalf("expectations = %+v, want exactly the PR's line", r.Expect.Kept)
	}
	e := r.Expect.Kept[0]
	if e.File != "src/m.ts" || e.Line != 3 || e.EndLine != 3 || !strings.Contains(e.Note, src.Fix[:12]) {
		t.Errorf("expectation = %+v, want src/m.ts:3", e)
	}

	// The bare clone is cached: a second, offline materialization works
	// even with the upstream gone.
	if err := os.RemoveAll(up); err != nil {
		t.Fatal(err)
	}
	if _, err := Materialize(ctx, c, filepath.Join(t.TempDir(), "repo"), Options{CacheDir: cache, Offline: true}); err != nil {
		t.Fatalf("cached offline replay: %v", err)
	}
	// Offline without a cache is unavailable (skipped), not an error.
	_, err = Materialize(ctx, c, filepath.Join(t.TempDir(), "repo"), Options{CacheDir: t.TempDir(), Offline: true})
	if err == nil || !strings.Contains(err.Error(), ErrUnavailable.Error()) {
		t.Fatalf("offline uncached: %v, want ErrUnavailable", err)
	}
}

func TestIsTestPath(t *testing.T) {
	for p, want := range map[string]bool{
		"src/a.ts": false, "src/a.test.ts": true, "src/a.spec.tsx": true, "test/a.ts": true,
		"src/__tests__/a.ts": true, "tests/fixtures/x.json": true, "src/testing.ts": false, "src/latest/a.ts": false,
	} {
		if got := IsTestPath(p); got != want {
			t.Errorf("IsTestPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestCachePath(t *testing.T) {
	got := CachePath("/c", "https://github.com/toss/es-toolkit.git")
	if got != filepath.Join("/c", "github.com_toss_es-toolkit.git") {
		t.Errorf("CachePath = %s", got)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

func TestFixtureModules(t *testing.T) {
	for in, want := range map[string]string{
		"_node_modules/fake-http/index.d.ts": "node_modules/fake-http/index.d.ts",
		"pkg/_node_modules/x/package.json":   "pkg/node_modules/x/package.json",
		"src/my_node_modules_helper.ts":      "src/my_node_modules_helper.ts",
		"src/a.ts":                           "src/a.ts",
	} {
		if got := fixtureModules(in); got != want {
			t.Errorf("fixtureModules(%q) = %q, want %q", in, got, want)
		}
	}
	if !hasSegment("a/node_modules/b", "node_modules") || hasSegment("a/_node_modules/b", "node_modules") {
		t.Error("hasSegment must match whole path segments only")
	}
}

// Two eval runs may share a cache (e.g. Litmus and --baseline in parallel):
// concurrent first-time clones must all succeed.
func TestMaterializeConcurrentSharedCache(t *testing.T) {
	ctx := context.Background()
	_, src := upstream(t)
	c := &Case{Name: "replay", Description: "d", Source: src}
	cache := t.TempDir()
	const n = 4
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		dst := filepath.Join(t.TempDir(), "repo")
		go func() {
			_, err := Materialize(ctx, c, dst, Options{CacheDir: cache})
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Errorf("concurrent materialize: %v", err)
		}
	}
	leftovers, _ := filepath.Glob(filepath.Join(cache, "*.tmp-*"))
	if len(leftovers) != 0 {
		t.Errorf("temp clones left behind: %v", leftovers)
	}
}
