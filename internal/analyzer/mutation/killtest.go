package mutation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/analyzer"
	"github.com/vatsalpatel/litmus/internal/lang"
	"github.com/vatsalpatel/litmus/internal/llm"
)

// KillTest is a generated test verified to pass on HEAD and fail on the mutant.
type KillTest struct {
	Path string // where it was verified, relative to the reviewed dir
	Code string
}

type testGenerator struct {
	rc      *analyzer.ReviewContext
	head    string
	timeout time.Duration
	runner  string
}

const killSystem = `You write one minimal, deterministic unit test that pins down existing behavior.
A mutation-testing tool changed one line of the code under test and the existing tests still pass.
Write a test that PASSES on the original code and FAILS on the mutated code, using the same test
framework and import style as the example test. Test observable behavior through the module's
exports only; no network, filesystem, timers or randomness. Reply with only the complete test file
in a single fenced code block.`

var codeBlock = regexp.MustCompile("(?s)```[a-zA-Z]*\\n(.*?)```")

// generate asks the strong model for a killing test and verifies it by
// execution; nil when no verified test could be produced (traced).
func (g *testGenerator) generate(ctx context.Context, r Result) *KillTest {
	m := r.Mutant
	meta := map[string]any{"mutant": m.ID, "file": m.File, "line": m.Line}
	fail := func(reason string, err error) *KillTest {
		meta["outcome"] = reason
		if err != nil {
			meta["error"] = err.Error()
		}
		record(g.rc, "killing test rejected", 0, meta)
		return nil
	}
	if r.Tests == nil || len(r.Tests.TestFiles) == 0 {
		return fail("no example test", nil)
	}
	wt, err := g.rc.Worktrees.Acquire(ctx, g.head)
	if err != nil {
		return fail("worktree", err)
	}
	defer wt.Release()

	example := r.Tests.TestFiles[0]
	exampleSrc, err := os.ReadFile(filepath.Join(wt.Dir, filepath.FromSlash(example)))
	if err != nil {
		return fail("read example test", err)
	}
	source, err := os.ReadFile(filepath.Join(wt.Dir, filepath.FromSlash(m.File)))
	if err != nil {
		return fail("read source", err)
	}
	testPath := path.Join(path.Dir(example), "litmus-kill-"+m.ID+testSuffix(example))
	importPath := importSpec(path.Dir(testPath), m.File)

	prompt := fmt.Sprintf(`Code under test: %s (test runner: %s)
%s

Mutation (line %d, %s): %s
  original:    %s
  replacement: %s

Example test (%s):
%s

Your test will be written to %s; import the code under test from %q.`,
		m.File, g.runner, fence(string(source)), m.Line, m.Kind, m.Description, m.Original, m.Replacement,
		example, fence(string(exampleSrc)), testPath, importPath)

	start := time.Now()
	resp, err := g.rc.LLM.Complete(ctx, llm.CompletionRequest{
		Tier: llm.TierStrong, System: killSystem, CacheSystem: true, MaxTokens: 2000, Purpose: "mutation-killtest",
		Messages: []llm.Message{{Role: "user", Content: prompt}},
	})
	if err != nil {
		if errors.Is(err, llm.ErrBudgetExceeded) {
			return fail("budget exhausted", err)
		}
		return fail("llm error", err)
	}
	code := extractCode(resp.Content)
	if code == "" {
		return fail("no code block in answer", nil)
	}

	// Verify: passes on HEAD...
	abs := filepath.Join(wt.Dir, filepath.FromSlash(testPath))
	if !filepath.IsLocal(filepath.FromSlash(testPath)) {
		return fail("bad test path", nil)
	}
	if err := os.WriteFile(abs, []byte(code), 0o644); err != nil {
		return fail("write test", err)
	}
	defer os.Remove(abs)
	onHead, err := runTests(ctx, g.rc.Lang, wt.Dir, []string{testPath}, g.timeout)
	if err != nil {
		return fail("run on head", err)
	}
	if !contains(onHead.TestFiles, testPath) || !onHead.Passed {
		meta["head_output"] = truncate(onHead.Output, 1500)
		return fail("fails on head", nil)
	}
	// ...and fails (not times out) on the mutant.
	onMutant, err := withMutant(wt.Dir, m, func() (*lang.TestResult, error) {
		return runTests(ctx, g.rc.Lang, wt.Dir, []string{testPath}, g.timeout)
	})
	if err != nil {
		return fail("run on mutant", err)
	}
	if onMutant.Passed || onMutant.TimedOut {
		return fail("does not kill the mutant", nil)
	}
	meta["outcome"], meta["test"] = "verified", testPath
	record(g.rc, "killing test verified", time.Since(start), meta)
	return &KillTest{Path: testPath, Code: code}
}

func extractCode(s string) string {
	if m := codeBlock.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1]) + "\n"
	}
	return ""
}

// testSuffix keeps the example's naming convention: "x.test.ts" -> ".test.ts".
func testSuffix(example string) string {
	base := path.Base(example)
	for _, marker := range []string{".test.", ".spec."} {
		if i := strings.Index(base, marker); i >= 0 {
			return base[i:]
		}
	}
	return ".test" + path.Ext(base)
}

// importSpec is the relative module specifier from dir to file, without
// its extension ("../src/discount").
func importSpec(dir, file string) string {
	rel, err := filepath.Rel(filepath.FromSlash(dir), filepath.FromSlash(file))
	if err != nil {
		rel = file
	}
	rel = filepath.ToSlash(rel)
	rel = strings.TrimSuffix(rel, path.Ext(rel))
	if !strings.HasPrefix(rel, ".") {
		rel = "./" + rel
	}
	return rel
}

func fence(s string) string { return "```\n" + s + "\n```" }

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
