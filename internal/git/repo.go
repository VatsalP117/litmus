package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/vatsalpatel/litmus/internal/core"
)

// DiffMergeBase diffs head against the merge base of base and head
// (`git diff base...head`), which is how GitHub computes a pull request's diff.
func DiffMergeBase(ctx context.Context, repoDir, base, head string) ([]core.FileDiff, error) {
	out, err := run(ctx, repoDir, "diff", "--no-color", "--no-ext-diff", "--no-textconv",
		"--relative", "-M", "-U3", base+"..."+head, "--")
	if err != nil {
		return nil, err
	}
	return ParseUnified(bytes.NewReader(out))
}

// ChangedFiles lists paths (relative to repoDir) changed between the merge
// base of base and head, and head.
func ChangedFiles(ctx context.Context, repoDir, base, head string) ([]string, error) {
	out, err := run(ctx, repoDir, "diff", "--name-only", "--no-renames", "--relative", base+"..."+head, "--")
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

// RevParse resolves rev to a full commit SHA.
func RevParse(ctx context.Context, repoDir, rev string) (string, error) {
	out, err := run(ctx, repoDir, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("git: resolve %q: %w", rev, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// IsAncestor reports whether commit a is an ancestor of (or equal to) b.
func IsAncestor(ctx context.Context, repoDir, a, b string) (bool, error) {
	_, err := run(ctx, repoDir, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// MergeBase returns the best common ancestor of a and b.
func MergeBase(ctx context.Context, repoDir, a, b string) (string, error) {
	out, err := run(ctx, repoDir, "merge-base", a, b)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ShowFile returns path (relative to repoDir) as of rev. ok is false when the
// path does not exist at rev.
func ShowFile(ctx context.Context, repoDir, rev, path string) (content string, ok bool, err error) {
	out, err := run(ctx, repoDir, "cat-file", "-p", rev+":./"+path)
	if err != nil {
		if _, verr := run(ctx, repoDir, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}"); verr != nil {
			return "", false, fmt.Errorf("git: show %s:%s: %w", rev, path, err)
		}
		return "", false, nil
	}
	return string(out), true, nil
}

// ListFiles lists files tracked at rev under repoDir, relative to it.
func ListFiles(ctx context.Context, repoDir, rev string) ([]string, error) {
	out, err := run(ctx, repoDir, "ls-tree", "-r", "--name-only", rev, "--", ".")
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

// HasCommit reports whether sha is present in the local object store.
func HasCommit(ctx context.Context, repoDir, sha string) bool {
	_, err := run(ctx, repoDir, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// FetchRef fetches remote ref (e.g. "refs/pull/12/head") into the object
// store only: no local refs or FETCH_HEAD are written.
func FetchRef(ctx context.Context, repoDir, remote, ref string) error {
	_, err := run(ctx, repoDir, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remote, ref)
	return err
}

func splitLines(b []byte) []string {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Blame returns `git blame` for lines [start, end] of path (relative to
// repoDir) as of rev; an empty rev blames the working tree. Output is one
// line per source line: short sha, author, date, line number and text.
func Blame(ctx context.Context, repoDir, rev, path string, start, end int) (string, error) {
	args := []string{"blame", "--date=short", "-L", fmt.Sprintf("%d,%d", start, end)}
	if rev != "" {
		args = append(args, rev)
	}
	args = append(args, "--", path)
	out, err := run(ctx, repoDir, args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
