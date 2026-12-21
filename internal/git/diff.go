package git

import (
	"context"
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
)

var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ParseUnifiedDiff parses standard `git diff --unified=N` output into core.FileDiff entries.
func ParseUnifiedDiff(raw string) ([]core.FileDiff, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var files []core.FileDiff
	var cur *core.FileDiff
	var curHunk *core.DiffHunk

	flushHunk := func() {
		if cur != nil && curHunk != nil {
			cur.Hunks = append(cur.Hunks, *curHunk)
			curHunk = nil
		}
	}
	flushFile := func() {
		flushHunk()
		if cur != nil {
			files = append(files, *cur)
			cur = nil
		}
	}

	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			flushFile()
			parts := strings.Fields(line)
			cur = &core.FileDiff{}
			if len(parts) >= 4 {
				cur.OldPath = strings.TrimPrefix(parts[2], "a/")
				cur.Path = strings.TrimPrefix(parts[3], "b/")
			}
		case cur == nil:
			continue
		case strings.HasPrefix(line, "new file mode "):
			cur.IsNew = true
		case strings.HasPrefix(line, "deleted file mode "):
			cur.IsDeleted = true
		case strings.HasPrefix(line, "rename from "):
			cur.OldPath = strings.TrimPrefix(line, "rename from ")
		case strings.HasPrefix(line, "rename to "):
			cur.Path = strings.TrimPrefix(line, "rename to ")
		case strings.HasPrefix(line, "--- "):
			p := strings.TrimPrefix(line, "--- ")
			if p != "/dev/null" {
				cur.OldPath = strings.TrimPrefix(p, "a/")
			} else {
				cur.IsNew = true
			}
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimPrefix(line, "+++ ")
			if p != "/dev/null" {
				cur.Path = strings.TrimPrefix(p, "b/")
			} else {
				cur.IsDeleted = true
			}
		case strings.HasPrefix(line, "@@ "):
			flushHunk()
			m := hunkHeaderRe.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("git: invalid hunk header %q", line)
			}
			oldStart, _ := strconv.Atoi(m[1])
			oldLines := 1
			if m[2] != "" {
				oldLines, _ = strconv.Atoi(m[2])
			}
			newStart, _ := strconv.Atoi(m[3])
			newLines := 1
			if m[4] != "" {
				newLines, _ = strconv.Atoi(m[4])
			}
			curHunk = &core.DiffHunk{
				OldStart: oldStart,
				OldLines: oldLines,
				NewStart: newStart,
				NewLines: newLines,
			}
		case curHunk != nil:
			if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") || strings.HasPrefix(line, " ") || strings.HasPrefix(line, `\`) {
				curHunk.Lines = append(curHunk.Lines, line)
			}
		}
	}
	flushFile()
	return files, nil
}

// ChangedAddedLines returns sorted 1-based new-file line numbers added or modified in fd.
func ChangedAddedLines(fd core.FileDiff) []int {
	if fd.IsDeleted {
		return nil
	}
	seen := make(map[int]bool)
	var lines []int
	for _, h := range fd.Hunks {
		newLine := h.NewStart
		for _, l := range h.Lines {
			if strings.HasPrefix(l, "+") {
				if !seen[newLine] {
					seen[newLine] = true
					lines = append(lines, newLine)
				}
				newLine++
			} else if strings.HasPrefix(l, " ") {
				newLine++
			}
			// '-' and '\ No newline' do not advance newLine.
		}
	}
	sort.Ints(lines)
	return lines
}

// MapLineToGitHubPosition maps a 1-based new-file line number to GitHub's 1-based
// diff `position` offset (as required by the Pull Request Reviews API).
// The first `@@` header is position 0; each subsequent line (including later `@@`
// headers) increments position by 1.
func MapLineToGitHubPosition(fd core.FileDiff, targetNewLine int) (int, bool) {
	if targetNewLine <= 0 || len(fd.Hunks) == 0 {
		return 0, false
	}
	pos := 0
	for i, h := range fd.Hunks {
		if i > 0 {
			// Subsequent hunk header occupies a position line in GitHub's unified patch.
			pos++
		}
		newLine := h.NewStart
		for _, l := range h.Lines {
			pos++
			switch {
			case strings.HasPrefix(l, "+"):
				if newLine == targetNewLine {
					return pos, true
				}
				newLine++
			case strings.HasPrefix(l, " "):
				if newLine == targetNewLine {
					return pos, true
				}
				newLine++
			case strings.HasPrefix(l, "-"):
				// Deletion occupies a diff position, does not advance newLine.
			}
		}
	}
	return 0, false
}

// IsLineInDiff reports whether targetNewLine falls on a visible line in any hunk of fd.
func IsLineInDiff(fd core.FileDiff, targetNewLine int) bool {
	_, ok := MapLineToGitHubPosition(fd, targetNewLine)
	return ok
}

// NearestDiffLine returns targetNewLine if it is in the diff, otherwise the closest visible
// new-file line in fd (so inline PR comments never fail with 422 Unprocessable Entity).
func NearestDiffLine(fd core.FileDiff, targetNewLine int) (int, bool) {
	if IsLineInDiff(fd, targetNewLine) {
		return targetNewLine, true
	}
	added := ChangedAddedLines(fd)
	if len(added) == 0 {
		if len(fd.Hunks) > 0 && fd.Hunks[0].NewStart > 0 {
			return fd.Hunks[0].NewStart, true
		}
		return 0, false
	}
	best := added[0]
	bestDist := absInt(best - targetNewLine)
	for _, ln := range added[1:] {
		if d := absInt(ln - targetNewLine); d < bestDist {
			best = ln
			bestDist = d
		}
	}
	return best, true
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// IsGitRepoRoot checks whether dir directly contains a .git directory or file.
func IsGitRepoRoot(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// DiffRefs returns parsed FileDiffs between baseRef and headRef inside repoRoot.
// If repoRoot is not itself a git repository (e.g., a standalone synthetic trap directory),
// it synthesizes FileDiffs for source files in repoRoot so local analysis still works cleanly.
func DiffRefs(ctx context.Context, repoRoot, baseRef, headRef string) ([]core.FileDiff, error) {
	if !IsGitRepoRoot(repoRoot) {
		return synthesizeDirectoryDiffs(repoRoot)
	}

	// Prefer merge-base triple-dot diff (`base...head`), falling back to two-dot (`base head`).
	out, err := runGit(ctx, repoRoot, "diff", "--unified=3", "--no-color", fmt.Sprintf("%s...%s", baseRef, headRef))
	if err != nil {
		out, err = runGit(ctx, repoRoot, "diff", "--unified=3", "--no-color", baseRef, headRef)
		if err != nil {
			// Fallback to working tree diff vs HEAD if baseRef does not exist.
			out, err = runGit(ctx, repoRoot, "diff", "--unified=3", "--no-color", "HEAD")
			if err != nil {
				return nil, fmt.Errorf("git diff %s..%s: %w", baseRef, headRef, err)
			}
		}
	}

	diffs, err := ParseUnifiedDiff(out)
	if err != nil {
		return nil, err
	}

	// If branch diff is empty and headRef is HEAD, include uncommitted changes if any.
	if len(diffs) == 0 && (headRef == "" || headRef == "HEAD") {
		wtOut, wtErr := runGit(ctx, repoRoot, "diff", "--unified=3", "--no-color", "HEAD")
		if wtErr == nil && strings.TrimSpace(wtOut) != "" {
			if wtDiffs, pErr := ParseUnifiedDiff(wtOut); pErr == nil && len(wtDiffs) > 0 {
				return wtDiffs, nil
			}
		}
	}
	return diffs, nil
}

func synthesizeDirectoryDiffs(root string) ([]core.FileDiff, error) {
	var diffs []core.FileDiff
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "dist" || name == ".litmus" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".ts" && ext != ".tsx" && ext != ".js" && ext != ".jsx" {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		srcLines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		hunkLines := make([]string, 0, len(srcLines))
		for _, l := range srcLines {
			hunkLines = append(hunkLines, "+"+l)
		}
		diffs = append(diffs, core.FileDiff{
			Path:  rel,
			IsNew: true,
			Hunks: []core.DiffHunk{
				{
					OldStart: 0,
					OldLines: 0,
					NewStart: 1,
					NewLines: len(srcLines),
					Lines:    hunkLines,
				},
			},
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("git: scan synthetic dir %s: %w", root, err)
	}
	sort.Slice(diffs, func(i, j int) bool { return diffs[i].Path < diffs[j].Path })
	return diffs, nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
