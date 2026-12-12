package verifier

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/vatsalpatel/litmus/internal/llm"
)

const (
	maxReadBytes   = 256 << 10
	maxReadLines   = 400
	maxGrepMatches = 100
	maxGrepFiles   = 5000
	maxListEntries = 300
)

var skipDirs = map[string]bool{".git": true, "node_modules": true, "dist": true, "build": true, ".litmus": true, "vendor": true}

// RepoFS gives the Skeptic read-only, root-confined access to a repository.
// Nothing here writes to disk or spawns processes.
type RepoFS struct {
	Root string
}

// resolve maps a repo-relative path to an absolute path inside Root,
// rejecting traversal and symlinks that escape the repository.
func (r RepoFS) resolve(rel string) (string, error) {
	if rel == "" {
		rel = "."
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q must be relative to the repository root", rel)
	}
	root, err := filepath.EvalSymlinks(r.Root)
	if err != nil {
		return "", fmt.Errorf("resolve repo root: %w", err)
	}
	abs := filepath.Join(root, filepath.Clean(rel))
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%s: no such file or directory", rel)
		}
		return "", err
	}
	if real != root && !strings.HasPrefix(real, root+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the repository", rel)
	}
	return real, nil
}

// ReadFile returns numbered lines [start, end] (1-based, inclusive).
func (r RepoFS) ReadFile(rel string, start, end int) (string, error) {
	p, err := r.resolve(rel)
	if err != nil {
		return "", err
	}
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.IsDir() {
		return "", fmt.Errorf("%s is a directory; use list_dir", rel)
	}
	if start < 1 {
		start = 1
	}
	if end < start || end-start+1 > maxReadLines {
		end = start + maxReadLines - 1
	}
	var b strings.Builder
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	n, total := 0, 0
	for sc.Scan() {
		n++
		if n < start || n > end {
			continue
		}
		line := fmt.Sprintf("%5d  %s\n", n, sc.Text())
		total += len(line)
		if total > maxReadBytes {
			b.WriteString("[truncated]\n")
			break
		}
		b.WriteString(line)
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if b.Len() == 0 {
		return fmt.Sprintf("(no lines in range %d-%d; file has %d lines)", start, end, n), nil
	}
	return b.String(), nil
}

// ListDir lists a directory's entries (directories suffixed with "/").
func (r RepoFS) ListDir(rel string) (string, error) {
	p, err := r.resolve(rel)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return "", err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			if skipDirs[e.Name()] {
				continue
			}
			names = append(names, e.Name()+"/")
		} else {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) > maxListEntries {
		names = append(names[:maxListEntries], "[truncated]")
	}
	return strings.Join(names, "\n"), nil
}

// Grep searches files under rel for a Go regexp, returning path:line: text.
func (r RepoFS) Grep(ctx context.Context, pattern, rel string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regexp: %w", err)
	}
	base, err := r.resolve(rel)
	if err != nil {
		return "", err
	}
	root, _ := filepath.EvalSymlinks(r.Root)
	var out []string
	files := 0
	errStop := errors.New("stop")
	walkErr := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != base && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // skip symlinks and special files
		}
		if files++; files > maxGrepFiles {
			return errStop
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		relPath, _ := filepath.Rel(root, p)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for n := 1; sc.Scan(); n++ {
			if re.MatchString(sc.Text()) {
				out = append(out, fmt.Sprintf("%s:%d: %s", filepath.ToSlash(relPath), n, strings.TrimSpace(sc.Text())))
				if len(out) >= maxGrepMatches {
					return errStop
				}
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errStop) {
		return "", walkErr
	}
	if len(out) == 0 {
		return "(no matches)", nil
	}
	if errors.Is(walkErr, errStop) {
		out = append(out, "[truncated]")
	}
	return strings.Join(out, "\n"), nil
}

// Tools exposes RepoFS to the agent loop.
func (r RepoFS) Tools() []llm.Tool {
	obj := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	integer := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
	return []llm.Tool{
		{
			Def: llm.ToolDef{
				Name:        "read_file",
				Description: "Read a file from the repository under review, with line numbers. Paths are relative to the repository root. Returns at most 400 lines per call.",
				InputSchema: obj(map[string]any{
					"path":       str("Repository-relative file path, e.g. src/routes/users.ts"),
					"start_line": integer("First line to return (1-based). Default 1."),
					"end_line":   integer("Last line to return (inclusive). Default start_line+399."),
				}, "path"),
			},
			Run: func(_ context.Context, in map[string]any) (string, error) {
				p, err := llm.StringArg(in, "path")
				if err != nil {
					return "", err
				}
				s, err := llm.IntArg(in, "start_line", 1)
				if err != nil {
					return "", err
				}
				e, err := llm.IntArg(in, "end_line", 0)
				if err != nil {
					return "", err
				}
				return r.ReadFile(p, s, e)
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "list_dir",
				Description: "List the entries of a repository directory (directories end with /). Use \".\" for the repository root.",
				InputSchema: obj(map[string]any{"path": str("Repository-relative directory path")}, "path"),
			},
			Run: func(_ context.Context, in map[string]any) (string, error) {
				p, err := llm.StringArg(in, "path")
				if err != nil {
					return "", err
				}
				return r.ListDir(p)
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "grep",
				Description: "Search repository files for a regular expression (RE2 syntax). Returns up to 100 matches as path:line: text. Use it to find references, callers, route registrations, and comments.",
				InputSchema: obj(map[string]any{
					"pattern": str("RE2 regular expression"),
					"path":    str("Repository-relative directory or file to search. Default \".\"."),
				}, "pattern"),
			},
			Run: func(ctx context.Context, in map[string]any) (string, error) {
				pat, err := llm.StringArg(in, "pattern")
				if err != nil {
					return "", err
				}
				p := "."
				if _, ok := in["path"]; ok {
					if p, err = llm.StringArg(in, "path"); err != nil {
						return "", err
					}
				}
				return r.Grep(ctx, pat, p)
			},
		},
	}
}
