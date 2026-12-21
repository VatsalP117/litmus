package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Worktree represents an isolated ephemeral `git worktree` checkout.
// INVARIANT: All experiments run here so the user's real working tree is never mutated.
type Worktree struct {
	Path     string
	Ref      string
	repoRoot string
	released bool
	mu       sync.Mutex
}

// MergeNoCommit attempts `git merge --no-commit --no-ff <otherRef>` inside this worktree.
// Returns clean=true when git merges with zero textual conflicts; clean=false on conflict
// (aborting the conflicted merge cleanly so the worktree stays usable/removable).
func (w *Worktree) MergeNoCommit(ctx context.Context, otherRef string) (clean bool, output string, err error) {
	out, mergeErr := runGit(ctx, w.Path, "merge", "--no-commit", "--no-ff", otherRef)
	if mergeErr != nil {
		// Abort conflicted merge if one is in progress.
		_, _ = runGit(ctx, w.Path, "merge", "--abort")
		return false, out, nil
	}
	return true, out, nil
}

// Release removes the ephemeral worktree directory and unregisters it from git.
func (w *Worktree) Release() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.released {
		return nil
	}
	w.released = true
	_, _ = runGit(context.Background(), w.repoRoot, "worktree", "remove", "--force", w.Path)
	return os.RemoveAll(w.Path)
}

// WorktreePool creates and tracks ephemeral git worktrees under OS temp dir and cleans them up on Close.
type WorktreePool struct {
	repoRoot string
	baseDir  string
	mu       sync.Mutex
	active   []*Worktree
}

// NewWorktreePool initializes an ephemeral worktree pool for repoRoot.
func NewWorktreePool(repoRoot string) (*WorktreePool, error) {
	baseDir, err := os.MkdirTemp("", "litmus-wt-*")
	if err != nil {
		return nil, fmt.Errorf("worktree: create temp root: %w", err)
	}
	return &WorktreePool{
		repoRoot: repoRoot,
		baseDir:  baseDir,
	}, nil
}

// Acquire checks out ref into a fresh detached worktree and symlinks node_modules if present.
func (p *WorktreePool) Acquire(ctx context.Context, label, ref string) (*Worktree, error) {
	if !IsGitRepoRoot(p.repoRoot) {
		return nil, fmt.Errorf("worktree: %s is not a git repository root", p.repoRoot)
	}
	dir, err := os.MkdirTemp(p.baseDir, fmt.Sprintf("wt-%s-*", sanitizeLabel(label)))
	if err != nil {
		return nil, fmt.Errorf("worktree: mkdir: %w", err)
	}
	// git worktree add expects the target directory to either not exist or be empty.
	_ = os.Remove(dir)

	if _, err := runGit(ctx, p.repoRoot, "worktree", "add", "--detach", dir, ref); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("worktree: add %s at %s: %w", ref, dir, err)
	}

	// Symlink host node_modules (read-only reuse) when present in repoRoot and absent in worktree.
	hostNM := filepath.Join(p.repoRoot, "node_modules")
	wtNM := filepath.Join(dir, "node_modules")
	if info, err := os.Stat(hostNM); err == nil && info.IsDir() {
		if _, err := os.Lstat(wtNM); os.IsNotExist(err) {
			_ = os.Symlink(hostNM, wtNM)
		}
	}

	wt := &Worktree{
		Path:     dir,
		Ref:      ref,
		repoRoot: p.repoRoot,
	}
	p.mu.Lock()
	p.active = append(p.active, wt)
	p.mu.Unlock()
	return wt, nil
}

// Close releases all worktrees created by this pool and prunes stale git worktree metadata.
func (p *WorktreePool) Close() error {
	p.mu.Lock()
	active := p.active
	p.active = nil
	p.mu.Unlock()

	for _, wt := range active {
		_ = wt.Release()
	}
	if IsGitRepoRoot(p.repoRoot) {
		_, _ = runGit(context.Background(), p.repoRoot, "worktree", "prune")
	}
	return os.RemoveAll(p.baseDir)
}

func sanitizeLabel(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			out = append(out, c)
		} else {
			out = append(out, '-')
		}
	}
	if len(out) == 0 {
		return "ref"
	}
	return string(out)
}
