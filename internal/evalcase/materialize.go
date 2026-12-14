package evalcase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/git"
)

// Branch names in every materialized repo.
const (
	BaseBranch = "main"
	HeadBranch = "pr"
)

// ErrUnavailable means a replay case could not be fetched (offline, or the
// upstream is unreachable). Runners report such cases as skipped.
var ErrUnavailable = errors.New("replay source unavailable")

// Options controls materialization.
type Options struct {
	// CacheDir holds bare clones of replay sources, reused across runs.
	// Required for replay cases.
	CacheDir string
	// Offline forbids network fetches: replay cases must already be cached.
	Offline bool
}

// Repo is a materialized case, ready for review.Run.
type Repo struct {
	// Dir is the directory to review (the repo root, or source.subdir).
	Dir string
	// Root is the git repository root.
	Root       string
	Base, Head string // branch names
	BaseSHA    string
	HeadSHA    string
	OpenPRRefs []string
	// Expect is the case's ground truth with fix-derived expectations
	// resolved (paths relative to Dir).
	Expect Expect
}

// Materialize builds c as a git repository in dst (which must be empty or
// absent) and returns how to review it.
func Materialize(ctx context.Context, c *Case, dst string, opt Options) (*Repo, error) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return nil, fmt.Errorf("evalcase: %w", err)
	}
	if ents, _ := os.ReadDir(dst); len(ents) > 0 {
		return nil, fmt.Errorf("evalcase: %s is not empty", dst)
	}
	r := &Repo{Dir: dst, Root: dst, Base: BaseBranch, Head: HeadBranch, Expect: c.Expect}
	var err error
	switch c.Layout() {
	case LayoutFiles:
		err = materializeFiles(ctx, c, dst)
	case LayoutOverlay:
		err = materializeOverlay(ctx, c, dst)
		r.OpenPRRefs = append([]string(nil), c.OpenPRs...)
	case LayoutReplay:
		err = materializeReplay(ctx, c, dst, opt, r)
	}
	if err != nil {
		return nil, fmt.Errorf("evalcase: %s: %w", c.Name, err)
	}
	if r.BaseSHA, err = gitOut(ctx, dst, "rev-parse", BaseBranch); err != nil {
		return nil, err
	}
	if r.HeadSHA, err = gitOut(ctx, dst, "rev-parse", HeadBranch); err != nil {
		return nil, err
	}
	return r, nil
}

func materializeFiles(ctx context.Context, c *Case, dst string) error {
	skip := func(rel string) bool {
		return rel == ManifestName || rel == "README.md" || strings.HasPrefix(rel, ".litmus") ||
			hasSegment(rel, "node_modules")
	}
	if err := copyTree(c.Dir, dst, skip); err != nil {
		return err
	}
	if err := gitRun(ctx, dst, "init", "-q", "-b", BaseBranch); err != nil {
		return err
	}
	if err := gitRun(ctx, dst, "add", "-A"); err != nil {
		return err
	}
	for _, f := range c.PRFiles {
		if _, err := os.Stat(filepath.Join(dst, f)); err != nil {
			return fmt.Errorf("pr_files: %w", err)
		}
		if err := gitRun(ctx, dst, "reset", "-q", "--", f); err != nil {
			return err
		}
	}
	if err := gitRun(ctx, dst, "commit", "-q", "--allow-empty", "-m", "base"); err != nil {
		return err
	}
	if err := gitRun(ctx, dst, "checkout", "-q", "-b", HeadBranch); err != nil {
		return err
	}
	if err := gitRun(ctx, dst, "add", "-A"); err != nil {
		return err
	}
	return gitRun(ctx, dst, "commit", "-q", "-m", "change under review")
}

func materializeOverlay(ctx context.Context, c *Case, dst string) error {
	overlay := func(dir string) error {
		src := filepath.Join(c.Dir, dir)
		if st, err := os.Stat(src); err != nil || !st.IsDir() {
			return fmt.Errorf("overlay %s is not a directory", dir)
		}
		return copyTree(src, dst, func(rel string) bool { return hasSegment(rel, "node_modules") })
	}
	commit := func(msg string) error {
		if err := gitRun(ctx, dst, "add", "-A"); err != nil {
			return err
		}
		return gitRun(ctx, dst, "commit", "-q", "--allow-empty", "-m", msg)
	}
	if err := gitRun(ctx, dst, "init", "-q", "-b", BaseBranch); err != nil {
		return err
	}
	if err := overlay(c.Base); err != nil {
		return err
	}
	if err := commit("base"); err != nil {
		return err
	}
	for _, pr := range c.OpenPRs {
		if err := gitRun(ctx, dst, "checkout", "-q", "-b", pr, BaseBranch); err != nil {
			return err
		}
		if err := overlay(filepath.Join("open-prs", pr)); err != nil {
			return err
		}
		if err := commit(pr); err != nil {
			return err
		}
	}
	if err := gitRun(ctx, dst, "checkout", "-q", "-b", HeadBranch, BaseBranch); err != nil {
		return err
	}
	if err := overlay(c.PR); err != nil {
		return err
	}
	return commit("change under review")
}

var unsafeCacheChar = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// CachePath is where the bare clone of a replay source lives.
func CachePath(cacheDir, repoURL string) string {
	name := strings.TrimSuffix(strings.TrimPrefix(repoURL, "https://"), ".git")
	return filepath.Join(cacheDir, unsafeCacheChar.ReplaceAllString(name, "_")+".git")
}

func materializeReplay(ctx context.Context, c *Case, dst string, opt Options, r *Repo) error {
	s := c.Source
	if opt.CacheDir == "" {
		return fmt.Errorf("replay needs a cache directory")
	}
	cache := CachePath(opt.CacheDir, s.Repo)
	if err := ensureCached(ctx, cache, s, opt.Offline); err != nil {
		return err
	}
	if err := gitRun(ctx, filepath.Dir(dst), "clone", "-q", "--no-checkout", cache, dst); err != nil {
		return err
	}
	// The clone's default branch may be called main: move off it first.
	if err := gitRun(ctx, dst, "checkout", "-q", "-B", HeadBranch, s.Head); err != nil {
		return err
	}
	if err := gitRun(ctx, dst, "branch", "-f", BaseBranch, s.Base); err != nil {
		return err
	}
	if s.Subdir != "" {
		r.Dir = filepath.Join(dst, s.Subdir)
	}
	if len(s.Tools) > 0 {
		mods, err := installTools(ctx, opt.CacheDir, s.Tools, opt.Offline)
		if err != nil {
			return err
		}
		link := filepath.Join(r.Dir, "node_modules")
		if _, err := os.Lstat(link); err == nil {
			return fmt.Errorf("source.tools: %s already has node_modules", s.Subdir)
		}
		if err := os.Symlink(mods, link); err != nil {
			return err
		}
	}
	if s.Fix != "" {
		exp, err := fixExpectations(ctx, dst, s)
		if err != nil {
			return err
		}
		if len(exp) == 0 {
			return fmt.Errorf("fix %s changes no non-test line in a file the PR touched", s.Fix[:12])
		}
		r.Expect.Kept = append(append([]Expectation(nil), r.Expect.Kept...), exp...)
	}
	return nil
}

// ensureCached makes sure the bare clone at cache has base, head and fix.
func ensureCached(ctx context.Context, cache string, s *Source, offline bool) error {
	shas := []string{s.Base, s.Head}
	if s.Fix != "" {
		shas = append(shas, s.Fix)
	}
	have := func() bool {
		for _, sha := range shas {
			if gitRun(ctx, cache, "cat-file", "-e", sha+"^{commit}") != nil {
				return false
			}
		}
		return true
	}
	if _, err := os.Stat(filepath.Join(cache, "HEAD")); err == nil && have() {
		return nil
	}
	if offline {
		return fmt.Errorf("%w: %s is not cached in %s and --offline is set", ErrUnavailable, s.Repo, filepath.Dir(cache))
	}
	if _, err := os.Stat(filepath.Join(cache, "HEAD")); err != nil {
		if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
			return err
		}
		// A unique temp dir per clone, so concurrent eval runs sharing the
		// cache do not clobber each other; the first rename wins.
		tmp, err := os.MkdirTemp(filepath.Dir(cache), filepath.Base(cache)+".tmp-")
		if err != nil {
			return err
		}
		if err := gitRun(ctx, filepath.Dir(cache), "clone", "-q", "--bare", s.Repo, tmp); err != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		if err := os.Rename(tmp, cache); err != nil {
			_ = os.RemoveAll(tmp)
			if _, serr := os.Stat(filepath.Join(cache, "HEAD")); serr != nil {
				return err
			}
			// Another run finished the clone first; use it.
		}
	}
	if have() {
		return nil
	}
	// Commits no longer on a branch (e.g. an unmerged PR head) can still be
	// fetched by SHA from GitHub.
	for _, sha := range shas {
		if gitRun(ctx, cache, "cat-file", "-e", sha+"^{commit}") == nil {
			continue
		}
		if err := gitRun(ctx, cache, "fetch", "-q", "origin", sha); err != nil {
			return fmt.Errorf("%w: fetch %s: %v", ErrUnavailable, sha[:12], err)
		}
	}
	return nil
}

var testPathRE = regexp.MustCompile(`(^|/)(__tests__|tests?|spec|__mocks__|fixtures?)/|\.(test|spec)\.[A-Za-z]+$`)

// IsTestPath reports whether a repo path looks like a test or fixture file.
func IsTestPath(p string) bool { return testPathRE.MatchString(p) }

// fixExpectations derives ground truth from a fix commit, SZZ-style: the
// lines the fix deleted or rewrote (in non-test files the PR touched) are
// blamed just before the fix, and those last written by the PR's head commit
// are where the defect was introduced. Each run of such lines (as numbered at
// head, merged when closer than 3 lines) is one expected finding location.
// Lines touched by commits after the PR are not attributed to it.
func fixExpectations(ctx context.Context, root string, s *Source) ([]Expectation, error) {
	touched, err := git.ChangedFiles(ctx, root, s.Base, s.Head)
	if err != nil {
		return nil, err
	}
	prefix := ""
	if s.Subdir != "" {
		prefix = filepath.ToSlash(filepath.Clean(s.Subdir)) + "/"
	}
	var paths []string
	for _, p := range touched {
		if IsTestPath(p) || !strings.HasPrefix(p, prefix) {
			continue
		}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	out, err := gitOut(ctx, root, append([]string{"diff", "--no-color", "--no-ext-diff", "--no-renames", "--unified=0",
		s.Fix + "^", s.Fix, "--"}, paths...)...)
	if err != nil {
		return nil, err
	}
	diffs, err := git.ParseUnified(strings.NewReader(out + "\n"))
	if err != nil {
		return nil, err
	}
	lines := map[string][]int{} // head path -> head line numbers
	for _, d := range diffs {
		if d.IsNew {
			continue
		}
		path := d.OldPath
		if path == "" {
			path = d.Path
		}
		for _, r := range hunksOld(d) {
			got, err := blameToCommit(ctx, root, s.Fix+"^", path, r[0], r[1], s.Head)
			if err != nil {
				return nil, err
			}
			for p, ls := range got {
				lines[p] = append(lines[p], ls...)
			}
		}
	}
	files := make([]string, 0, len(lines))
	for p := range lines {
		files = append(files, p)
	}
	sort.Strings(files)
	var exp []Expectation
	for _, p := range files {
		ls := lines[p]
		sort.Ints(ls)
		var runs [][2]int
		for _, l := range ls {
			if n := len(runs); n > 0 && l-runs[n-1][1] <= 3 {
				runs[n-1][1] = max(runs[n-1][1], l)
				continue
			}
			runs = append(runs, [2]int{l, l})
		}
		for _, r := range runs {
			exp = append(exp, Expectation{File: strings.TrimPrefix(p, prefix), Line: r[0], EndLine: r[1],
				Note: fmt.Sprintf("introduced by %s, changed by fix %s", s.Head[:12], s.Fix[:12])})
		}
	}
	return exp, nil
}

// blameToCommit blames lines start..end of path at rev and returns, per
// file as named in commit, the line numbers (in commit) of those lines that
// commit last wrote.
func blameToCommit(ctx context.Context, root, rev, path string, start, end int, commit string) (map[string][]int, error) {
	out, err := gitOut(ctx, root, "blame", "--porcelain", "-L", fmt.Sprintf("%d,%d", start, end), rev, "--", path)
	if err != nil {
		return nil, err
	}
	res := map[string][]int{}
	var cur struct {
		sha  string
		line int
	}
	names := map[string]string{} // sha -> filename in that commit
	pending := []struct {
		sha  string
		line int
	}{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		switch {
		case len(f) >= 3 && len(f[0]) == 40 && isHex(f[0]):
			cur.sha = f[0]
			cur.line, _ = strconv.Atoi(f[1])
			pending = append(pending, cur)
		case strings.HasPrefix(l, "filename "):
			names[cur.sha] = strings.TrimPrefix(l, "filename ")
		}
	}
	for _, p := range pending {
		if p.sha == commit {
			name := names[p.sha]
			if name == "" {
				name = path
			}
			res[name] = append(res[name], p.line)
		}
	}
	return res, nil
}

func isHex(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// FixtureModules is how a case ships a committed dependency (e.g. a tiny
// library's .d.ts): a real node_modules directory in a case is never copied
// (it is a local install), but _node_modules is copied as node_modules.
const FixtureModules = "_node_modules"

func fixtureModules(rel string) string {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		if p == FixtureModules {
			parts[i] = "node_modules"
		}
	}
	return strings.Join(parts, "/")
}

func hasSegment(rel, seg string) bool {
	for _, p := range strings.Split(rel, "/") {
		if p == seg {
			return true
		}
	}
	return false
}

func copyTree(src, dst string, skip func(rel string) bool) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			// Never descend into a nested case's overlay of git metadata.
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // symlinks and devices are not part of a trap
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(fixtureModules(rel)))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}

// gitEnv is the host env minus GIT_* overrides, with a fixed identity so
// materialized commits do not depend on the user's git config.
func gitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_AUTHOR_NAME=litmus-eval", "GIT_AUTHOR_EMAIL=eval@litmus.invalid",
		"GIT_COMMITTER_NAME=litmus-eval", "GIT_COMMITTER_EMAIL=eval@litmus.invalid",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1")
}

func gitCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	full := append([]string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false",
		"-c", "init.defaultBranch=main", "-c", "advice.detachedHead=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	return cmd
}

func gitRun(ctx context.Context, dir string, args ...string) error {
	_, err := gitOut(ctx, dir, args...)
	return err
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := gitCmd(ctx, dir, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// hunksOld returns each hunk's old-side line range; a pure insertion maps to
// the line it follows (at least line 1).
func hunksOld(d core.FileDiff) [][2]int {
	var out [][2]int
	for _, h := range d.Hunks {
		start, end := h.OldStart, h.OldStart+h.OldLines-1
		if h.OldLines == 0 {
			start, end = max(h.OldStart, 1), max(h.OldStart, 1)
		}
		out = append(out, [2]int{start, end})
	}
	return out
}
