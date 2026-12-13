// Package git parses unified diffs and runs read-only git queries for Litmus.
package git

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vatsalpatel/litmus/internal/core"
)

// ParseUnified parses `git diff` style unified diff output into FileDiffs.
// It understands the git extended headers (new/deleted file, renames, binary
// files) and quoted paths. Hunk line counts are trusted to delimit hunks so
// that content lines starting with "---" or "+++" are not misread as headers.
func ParseUnified(r io.Reader) ([]core.FileDiff, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	var (
		files   []core.FileDiff
		cur     *core.FileDiff
		hunk    *core.DiffHunk
		oldLeft int
		newLeft int
		lineNo  int
	)
	flushHunk := func() {
		if cur != nil && hunk != nil {
			cur.Hunks = append(cur.Hunks, *hunk)
		}
		hunk = nil
	}
	flushFile := func() {
		flushHunk()
		if cur != nil {
			if cur.Path == "" {
				cur.Path = cur.OldPath
			}
			if cur.OldPath == cur.Path {
				cur.OldPath = ""
			}
			files = append(files, *cur)
		}
		cur = nil
	}

	for sc.Scan() {
		lineNo++
		line := sc.Text()

		// Inside a hunk: consume exactly the advertised number of lines.
		if hunk != nil && (oldLeft > 0 || newLeft > 0) {
			switch {
			case strings.HasPrefix(line, "+"):
				newLeft--
			case strings.HasPrefix(line, "-"):
				oldLeft--
			case strings.HasPrefix(line, " ") || line == "":
				oldLeft--
				newLeft--
			case strings.HasPrefix(line, `\`): // "\ No newline at end of file"
			default:
				return nil, fmt.Errorf("git: parse diff line %d: unexpected hunk line %q", lineNo, line)
			}
			hunk.Lines = append(hunk.Lines, line)
			continue
		}
		if hunk != nil && strings.HasPrefix(line, `\`) {
			hunk.Lines = append(hunk.Lines, line)
			continue
		}

		switch {
		case strings.HasPrefix(line, "diff --git "):
			flushFile()
			cur = &core.FileDiff{}
			a, b, ok := splitDiffGitPaths(strings.TrimPrefix(line, "diff --git "))
			if ok {
				cur.OldPath, cur.Path = a, b
			}
		case cur == nil:
			// Preamble (e.g. commit message from `git show`); ignore.
		case strings.HasPrefix(line, "new file mode"):
			cur.IsNew = true
		case strings.HasPrefix(line, "deleted file mode"):
			cur.IsDeleted = true
		case strings.HasPrefix(line, "rename from "):
			cur.OldPath = unquote(strings.TrimPrefix(line, "rename from "))
		case strings.HasPrefix(line, "rename to "):
			cur.Path = unquote(strings.TrimPrefix(line, "rename to "))
		case strings.HasPrefix(line, "--- "):
			p := headerPath(strings.TrimPrefix(line, "--- "))
			if p == "" {
				cur.IsNew = true
			} else {
				cur.OldPath = p
			}
		case strings.HasPrefix(line, "+++ "):
			p := headerPath(strings.TrimPrefix(line, "+++ "))
			if p == "" {
				cur.IsDeleted = true
				cur.Path = cur.OldPath
			} else {
				cur.Path = p
			}
		case strings.HasPrefix(line, "@@"):
			flushHunk()
			h, err := parseHunkHeader(line)
			if err != nil {
				return nil, fmt.Errorf("git: parse diff line %d: %w", lineNo, err)
			}
			hunk = &h
			oldLeft, newLeft = h.OldLines, h.NewLines
		default:
			// index, mode, similarity, Binary files ... lines: metadata only.
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("git: read diff: %w", err)
	}
	if hunk != nil && (oldLeft > 0 || newLeft > 0) {
		return nil, fmt.Errorf("git: parse diff: truncated hunk in %s", cur.Path)
	}
	flushFile()
	return files, nil
}

func parseHunkHeader(line string) (core.DiffHunk, error) {
	// @@ -l[,s] +l[,s] @@ optional section heading
	rest := strings.TrimPrefix(line, "@@ ")
	end := strings.Index(rest, " @@")
	if end < 0 {
		return core.DiffHunk{}, fmt.Errorf("malformed hunk header %q", line)
	}
	fields := strings.Fields(rest[:end])
	if len(fields) != 2 || !strings.HasPrefix(fields[0], "-") || !strings.HasPrefix(fields[1], "+") {
		return core.DiffHunk{}, fmt.Errorf("malformed hunk header %q", line)
	}
	oStart, ol, err := parseRange(fields[0][1:])
	if err != nil {
		return core.DiffHunk{}, fmt.Errorf("hunk header %q: %w", line, err)
	}
	ns, nl, err := parseRange(fields[1][1:])
	if err != nil {
		return core.DiffHunk{}, fmt.Errorf("hunk header %q: %w", line, err)
	}
	return core.DiffHunk{OldStart: oStart, OldLines: ol, NewStart: ns, NewLines: nl}, nil
}

func parseRange(s string) (start, count int, err error) {
	count = 1
	if i := strings.IndexByte(s, ','); i >= 0 {
		if count, err = strconv.Atoi(s[i+1:]); err != nil {
			return 0, 0, err
		}
		s = s[:i]
	}
	start, err = strconv.Atoi(s)
	return start, count, err
}

// headerPath turns "a/src/x.ts" / "b/src/x.ts" / "/dev/null" into a repo path.
func headerPath(s string) string {
	s = strings.TrimRight(s, "\t")
	if i := strings.IndexByte(s, '\t'); i >= 0 { // strip timestamps from non-git diffs
		s = s[:i]
	}
	s = unquote(s)
	if s == "/dev/null" {
		return ""
	}
	if strings.HasPrefix(s, "a/") || strings.HasPrefix(s, "b/") {
		return s[2:]
	}
	return s
}

func splitDiffGitPaths(s string) (string, string, bool) {
	if strings.HasPrefix(s, `"`) {
		a, rest, ok := cutQuoted(s)
		if !ok {
			return "", "", false
		}
		rest = strings.TrimPrefix(rest, " ")
		b := rest
		if strings.HasPrefix(rest, `"`) {
			b, _, ok = cutQuoted(rest)
			if !ok {
				return "", "", false
			}
		}
		return headerPath(strconv.Quote(a)), headerPath(strconv.Quote(b)), true
	}
	// Unquoted: "a/x b/x". Paths are identical unless renamed (handled by rename headers).
	if i := strings.Index(s, " b/"); i >= 0 {
		return headerPath(s[:i]), headerPath(s[i+1:]), true
	}
	return "", "", false
}

func cutQuoted(s string) (string, string, bool) {
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			v, err := strconv.Unquote(s[:i+1])
			if err != nil {
				return "", "", false
			}
			return v, s[i+1:], true
		}
	}
	return "", "", false
}

func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		if v, err := strconv.Unquote(s); err == nil {
			return v
		}
	}
	return s
}

// AddedLines returns the new-file line numbers added by the diff, in order.
func AddedLines(fd core.FileDiff) []int {
	var out []int
	for _, h := range fd.Hunks {
		n := h.NewStart
		for _, l := range h.Lines {
			switch {
			case strings.HasPrefix(l, "+"):
				out = append(out, n)
				n++
			case strings.HasPrefix(l, "-"), strings.HasPrefix(l, `\`):
			default:
				n++
			}
		}
	}
	return out
}

// TouchesRange reports whether fd adds lines within [start, end] of the new file,
// or deletes lines immediately inside that range.
func TouchesRange(fd core.FileDiff, start, end int) bool {
	if fd.IsNew {
		return true
	}
	for _, h := range fd.Hunks {
		n := h.NewStart
		for _, l := range h.Lines {
			switch {
			case strings.HasPrefix(l, "+"):
				if n >= start && n <= end {
					return true
				}
				n++
			case strings.HasPrefix(l, "-"):
				// A deletion sits between new lines n-1 and n.
				if n > start && n <= end {
					return true
				}
			case strings.HasPrefix(l, `\`):
			default:
				n++
			}
		}
	}
	return false
}

// Diff runs `git diff base head` inside repoDir and parses the result.
// Paths are relative to repoDir (git --relative), so repoDir may be a
// subdirectory of the work tree. Git runs read-only; the work tree is untouched.
func Diff(ctx context.Context, repoDir, base, head string) ([]core.FileDiff, error) {
	out, err := run(ctx, repoDir, "diff", "--no-color", "--no-ext-diff", "--no-textconv",
		"--relative", "-M", "-U3", base, head, "--")
	if err != nil {
		return nil, err
	}
	return ParseUnified(bytes.NewReader(out))
}

// SyntheticAdd builds a FileDiff describing each file as newly added with its
// current content. Used by `litmus check --files` to review explicit files
// outside of git history.
func SyntheticAdd(repoDir string, paths []string) ([]core.FileDiff, error) {
	out := make([]core.FileDiff, 0, len(paths))
	for _, p := range paths {
		clean := filepath.ToSlash(filepath.Clean(p))
		if filepath.IsAbs(p) || strings.HasPrefix(clean, "../") || clean == ".." {
			return nil, fmt.Errorf("git: synthetic diff: path %q must be relative to the repo", p)
		}
		data, err := os.ReadFile(filepath.Join(repoDir, clean))
		if err != nil {
			return nil, fmt.Errorf("git: synthetic diff: %w", err)
		}
		text := strings.TrimSuffix(string(data), "\n")
		var lines []string
		if text != "" {
			for _, l := range strings.Split(text, "\n") {
				lines = append(lines, "+"+l)
			}
		}
		out = append(out, core.FileDiff{
			Path:  clean,
			IsNew: true,
			Hunks: []core.DiffHunk{{OldStart: 0, OldLines: 0, NewStart: 1, NewLines: len(lines), Lines: lines}},
		})
	}
	return out, nil
}

// TopLevel returns the work-tree root containing dir.
func TopLevel(ctx context.Context, dir string) (string, error) {
	out, err := run(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// Never let user git config spawn pagers/editors or external diff drivers.
	cmd.Env = append(os.Environ(), "GIT_PAGER=cat", "GIT_EXTERNAL_DIFF=", "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
