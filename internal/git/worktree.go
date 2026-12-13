package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/vatsalpatel/litmus/internal/sandbox"
)

// Pool hands out ephemeral, detached `git worktree` checkouts of the user's
// repository under the OS temp dir (SPEC 5.3). Experiments (open-PR merges,
// mutants, base/head builds) run there; the user's working tree and branch are
// never touched. At most `size` worktrees are live at once.
//
// Git runs with hooks disabled, LFS smudging off and a scrubbed environment:
// checking out or merging untrusted PR content must not execute it or hand
// it host secrets.
type Pool struct {
	top    string // work-tree root of the user's repo
	sub    string // reviewed directory relative to top ("" for the root)
	tmp    string // parent of every worktree
	nodeMs []nodeModules
	sem    chan struct{}

	mu     sync.Mutex
	live   map[*Worktree]bool
	seq    int
	closed bool
}

type nodeModules struct{ src, rel string } // rel is relative to the worktree root

// Worktree is one checkout. Dir is the reviewed directory inside it
// (Root joined with the repo-relative path the review was started in).
type Worktree struct {
	Root string
	Dir  string
	Rev  string

	pool  *Pool
	links []string
	once  sync.Once
}

// MergeResult describes a speculative `git merge --no-commit`.
type MergeResult struct {
	Clean     bool
	Conflicts []string // conflicted paths, relative to the reviewed directory
	Output    string
}

// NewPool prepares a pool for the repository containing repoDir.
func NewPool(ctx context.Context, repoDir string, size int) (*Pool, error) {
	if size < 1 {
		size = 1
	}
	abs, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("git: worktree pool: %w", err)
	}
	top, err := TopLevel(ctx, abs)
	if err != nil {
		return nil, fmt.Errorf("git: worktree pool: %w", err)
	}
	// Compare resolved paths: temp dirs are often behind symlinks (macOS /var).
	realTop, err1 := filepath.EvalSymlinks(top)
	realAbs, err2 := filepath.EvalSymlinks(abs)
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("git: worktree pool: resolve paths: %w", errors.Join(err1, err2))
	}
	sub, err := filepath.Rel(realTop, realAbs)
	if err != nil || strings.HasPrefix(sub, "..") {
		return nil, fmt.Errorf("git: worktree pool: %s is outside %s", abs, top)
	}
	if sub == "." {
		sub = ""
	}
	tmp, err := os.MkdirTemp("", "litmus-wt-")
	if err != nil {
		return nil, fmt.Errorf("git: worktree pool: %w", err)
	}
	p := &Pool{top: realTop, sub: sub, tmp: tmp, sem: make(chan struct{}, size), live: map[*Worktree]bool{}}
	// Share installed dependencies (type declarations) with worktrees by
	// symlink. Untracked, so they never take part in merges.
	for _, rel := range []string{filepath.Join(sub, "node_modules"), "node_modules"} {
		src := filepath.Join(realTop, rel)
		if st, err := os.Stat(src); err == nil && st.IsDir() {
			p.nodeMs = append(p.nodeMs, nodeModules{src: src, rel: rel})
		}
		if sub == "" {
			break
		}
	}
	return p, nil
}

// Acquire checks out rev (detached) into a fresh worktree, waiting for a free
// slot. The caller must Release it.
func (p *Pool) Acquire(ctx context.Context, rev string) (*Worktree, error) {
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("git: worktree: %w", ctx.Err())
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.sem
		return nil, errors.New("git: worktree pool is closed")
	}
	p.seq++
	root := filepath.Join(p.tmp, fmt.Sprintf("wt-%d", p.seq))
	p.mu.Unlock()

	if _, err := p.git(ctx, p.top, "worktree", "add", "--detach", "--quiet", root, rev); err != nil {
		<-p.sem
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("git: worktree add %s: %w", rev, err)
	}
	w := &Worktree{Root: root, Dir: filepath.Join(root, p.sub), Rev: rev, pool: p}
	for _, nm := range p.nodeMs {
		dst := filepath.Join(root, nm.rel)
		if _, err := os.Lstat(dst); err == nil {
			continue // committed node_modules (rare): leave as checked out
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err == nil && os.Symlink(nm.src, dst) == nil {
			w.links = append(w.links, dst)
		}
	}
	p.mu.Lock()
	p.live[w] = true
	p.mu.Unlock()
	return w, nil
}

// Merge speculatively merges rev into the worktree without committing.
// A text conflict is a result, not an error.
func (w *Worktree) Merge(ctx context.Context, rev string) (*MergeResult, error) {
	if _, err := w.pool.git(ctx, w.Root, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}"); err != nil {
		return nil, fmt.Errorf("git: merge: unknown revision %q", rev)
	}
	out, err := w.pool.git(ctx, w.Root, "merge", "--no-commit", "--no-ff", "--no-edit", rev)
	if err == nil {
		return &MergeResult{Clean: true, Output: out}, nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || !strings.Contains(out, "CONFLICT") {
		// Not a content conflict (unrelated histories, dirty index, ...).
		return nil, fmt.Errorf("git: merge %s: %w", rev, err)
	}
	conf, cerr := w.pool.git(ctx, w.Root, "diff", "--name-only", "--diff-filter=U", "--relative")
	if cerr != nil {
		return nil, fmt.Errorf("git: merge %s: list conflicts: %w", rev, cerr)
	}
	files := splitLines([]byte(conf))
	// `git diff --relative` in the worktree root yields root-relative paths;
	// report them relative to the reviewed directory.
	for i, f := range files {
		if w.pool.sub != "" {
			if rel, err := filepath.Rel(w.pool.sub, f); err == nil {
				files[i] = filepath.ToSlash(rel)
			}
		}
	}
	return &MergeResult{Conflicts: files, Output: out}, nil
}

// Commit records the worktree's changes to paths (relative to Dir) as a new
// commit on top of its checkout, with a fixed identity and hooks disabled,
// and returns its SHA. The worktree stays detached; no ref is written.
func (w *Worktree) Commit(ctx context.Context, msg string, paths []string) (string, error) {
	if len(paths) == 0 {
		return "", errors.New("git: commit: no paths")
	}
	add := append([]string{"add", "-A", "--"}, paths...)
	if _, err := w.pool.git(ctx, w.Dir, add...); err != nil {
		return "", fmt.Errorf("git: commit: add: %w", err)
	}
	if _, err := w.pool.git(ctx, w.Dir, "-c", "user.name=Litmus", "-c", "user.email=litmus@users.noreply.github.com",
		"-c", "commit.gpgsign=false", "commit", "--quiet", "--no-verify", "-m", msg); err != nil {
		return "", fmt.Errorf("git: commit: %w", err)
	}
	out, err := w.pool.git(ctx, w.Dir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git: commit: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// DiffFrom returns `git diff from HEAD` for the worktree, with paths relative
// to the repository root (ready for `git apply` there).
func (w *Worktree) DiffFrom(ctx context.Context, from string) (string, error) {
	out, err := w.pool.git(ctx, w.Root, "diff", "--no-color", "--no-ext-diff", "--no-textconv", from, "HEAD", "--")
	if err != nil {
		return "", fmt.Errorf("git: diff: %w", err)
	}
	return out, nil
}

// Release removes the worktree and frees its slot. Safe to call twice.
func (w *Worktree) Release() {
	w.once.Do(func() {
		p := w.pool
		// Unlink shared dependency symlinks first so nothing below can ever
		// traverse into the user's real node_modules.
		for _, l := range w.links {
			_ = os.Remove(l)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := p.git(ctx, p.top, "worktree", "remove", "--force", "--force", w.Root); err != nil {
			_ = os.RemoveAll(w.Root)
			_, _ = p.git(ctx, p.top, "worktree", "prune")
		}
		p.mu.Lock()
		delete(p.live, w)
		p.mu.Unlock()
		<-p.sem
	})
}

// Close releases every outstanding worktree and deletes the pool's temp dir.
func (p *Pool) Close() error {
	p.mu.Lock()
	p.closed = true
	live := make([]*Worktree, 0, len(p.live))
	for w := range p.live {
		live = append(live, w)
	}
	p.mu.Unlock()
	for _, w := range live {
		w.Release()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = p.git(ctx, p.top, "worktree", "prune")
	if err := os.RemoveAll(p.tmp); err != nil {
		return fmt.Errorf("git: worktree pool: cleanup: %w", err)
	}
	return nil
}

// git runs a git command for worktree management with a scrubbed environment,
// in its own process group, with hooks and LFS smudging disabled.
func (p *Pool) git(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "user.name=litmus", "-c", "user.email=litmus@localhost",
		"-c", "advice.detachedHead=false",
	}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = sandbox.BuildScrubbedEnv(nil, []string{
		"GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1", "GIT_PAGER=cat", "GIT_EXTERNAL_DIFF=",
		"GIT_CONFIG_NOSYSTEM=1",
	})
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
		}
		return out.String(), nil
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return out.String(), fmt.Errorf("git %s: %w", strings.Join(args, " "), ctx.Err())
	}
}
