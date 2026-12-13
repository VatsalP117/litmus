package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// testRepo builds: main (app/a.ts, app/b.ts), branch "ours" editing a.ts,
// branch "theirs" editing b.ts (clean merge with ours), branch "clash"
// editing the same line of a.ts as ours (conflict).
func testRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	g := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, text string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g("init", "-q", "-b", "main")
	write(".gitignore", "node_modules/\n")
	write("app/a.ts", "export const a = 1;\n")
	write("app/b.ts", "export const b = 1;\n")
	g("add", "-A")
	g("commit", "-q", "-m", "base")
	g("checkout", "-q", "-b", "ours")
	write("app/a.ts", "export const a = 2;\n")
	g("commit", "-q", "-am", "ours")
	g("checkout", "-q", "-b", "theirs", "main")
	write("app/b.ts", "export const b = 2;\n")
	g("commit", "-q", "-am", "theirs")
	g("checkout", "-q", "-b", "clash", "main")
	write("app/a.ts", "export const a = 3;\n")
	g("commit", "-q", "-am", "clash")
	g("checkout", "-q", "ours")
	// Untracked dependencies and a hook that must never run.
	write("app/node_modules/dep/index.d.ts", "export {};\n")
	write(".git/hooks/post-checkout", "#!/bin/sh\ntouch \"$GIT_DIR/../HOOK_RAN\"\n")
	if err := os.Chmod(filepath.Join(dir, ".git/hooks/post-checkout"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWorktreePoolMergeAndCleanup(t *testing.T) {
	ctx := context.Background()
	repo := testRepo(t)
	pool, err := NewPool(ctx, filepath.Join(repo, "app"), 1)
	if err != nil {
		t.Fatal(err)
	}

	w, err := pool.Acquire(ctx, "ours")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(w.Dir) != "app" || !strings.HasPrefix(w.Root, os.TempDir()) {
		t.Fatalf("worktree dirs: root=%s dir=%s", w.Root, w.Dir)
	}
	if _, err := os.Stat(filepath.Join(w.Dir, "node_modules", "dep", "index.d.ts")); err != nil {
		t.Fatalf("node_modules not shared: %v", err)
	}
	res, err := w.Merge(ctx, "theirs")
	if err != nil || !res.Clean {
		t.Fatalf("merge theirs: %+v %v", res, err)
	}
	b, _ := os.ReadFile(filepath.Join(w.Dir, "b.ts"))
	a, _ := os.ReadFile(filepath.Join(w.Dir, "a.ts"))
	if string(b) != "export const b = 2;\n" || string(a) != "export const a = 2;\n" {
		t.Fatalf("merged tree: a=%q b=%q", a, b)
	}
	w.Release()
	w.Release() // idempotent
	if _, err := os.Stat(w.Root); !os.IsNotExist(err) {
		t.Fatalf("worktree not removed: %v", err)
	}

	// Pool size 1: the slot was freed, so this does not block.
	w2, err := pool.Acquire(ctx, "ours")
	if err != nil {
		t.Fatal(err)
	}
	res, err = w2.Merge(ctx, "clash")
	if err != nil || res.Clean || !reflect.DeepEqual(res.Conflicts, []string{"a.ts"}) {
		t.Fatalf("merge clash: %+v %v", res, err)
	}
	if _, err := w2.Merge(ctx, "no-such-branch"); err == nil {
		t.Fatal("merge of a bad rev must error")
	}
	if err := pool.Close(); err != nil { // releases w2
		t.Fatal(err)
	}
	if _, err := pool.Acquire(ctx, "ours"); err == nil {
		t.Fatal("acquire after close must fail")
	}

	// The user's repo is untouched: same branch, clean tree, deps intact, no hooks ran.
	out, _ := exec.Command("git", "-C", repo, "status", "--porcelain", "--branch").Output()
	if got := strings.TrimSpace(string(out)); got != "## ours" {
		t.Fatalf("user repo changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "app", "node_modules", "dep", "index.d.ts")); err != nil {
		t.Fatalf("user node_modules damaged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "HOOK_RAN")); err == nil {
		t.Fatal("a git hook ran during worktree operations")
	}
	wts, _ := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").Output()
	if n := strings.Count(string(wts), "worktree "); n != 1 {
		t.Fatalf("stale worktrees left registered:\n%s", wts)
	}
	if _, err := os.Stat(pool.tmp); !os.IsNotExist(err) {
		t.Fatalf("pool temp dir left behind: %v", err)
	}
}

func TestRepoHelpers(t *testing.T) {
	ctx := context.Background()
	repo := testRepo(t)
	app := filepath.Join(repo, "app")
	sha, err := RevParse(ctx, app, "theirs")
	if err != nil || len(sha) != 40 {
		t.Fatalf("RevParse: %q %v", sha, err)
	}
	if _, err := RevParse(ctx, app, "nope"); err == nil {
		t.Fatal("RevParse of a missing ref must fail")
	}
	files, err := ChangedFiles(ctx, app, "main", "theirs")
	if err != nil || !reflect.DeepEqual(files, []string{"b.ts"}) {
		t.Fatalf("ChangedFiles: %v %v", files, err)
	}
	if ok, err := IsAncestor(ctx, app, "main", "theirs"); err != nil || !ok {
		t.Fatalf("IsAncestor(main, theirs) = %v %v", ok, err)
	}
	if ok, err := IsAncestor(ctx, app, "ours", "theirs"); err != nil || ok {
		t.Fatalf("IsAncestor(ours, theirs) = %v %v", ok, err)
	}
	if !HasCommit(ctx, app, sha) || HasCommit(ctx, app, strings.Repeat("0", 40)) {
		t.Fatal("HasCommit")
	}
	// GitHub-style PR diff: merge base of ours...theirs is main.
	diffs, err := DiffMergeBase(ctx, app, "ours", "theirs")
	if err != nil || len(diffs) != 1 || diffs[0].Path != "b.ts" {
		t.Fatalf("DiffMergeBase: %+v %v", diffs, err)
	}
}
