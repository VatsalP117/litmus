package llmreview

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/vatsalpatel/litmus/internal/git"
	"github.com/vatsalpatel/litmus/internal/llm"
)

const maxBlameLines = 200

var (
	identRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)
	// pkgRe matches npm package names, scoped or not.
	pkgRe   = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._~-]*/)?[a-z0-9][a-z0-9._~-]*$`)
	typesRe = regexp.MustCompile(`\.d\.(ts|mts|cts)$`)
)

// Tools returns llmreview's read-only tools (SPEC 4): read_file,
// find_references, git_blame and read_pkg_types. None writes to disk or runs
// target-repo code; git_blame only reads history. headRev is the revision to
// blame; empty blames the working tree.
func Tools(root, headRev string) []llm.Tool {
	fs := repoFS(root)
	obj := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	integer := func(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }

	var readFile llm.Tool
	for _, t := range fs.Tools() {
		if t.Def.Name == "read_file" {
			readFile = t
		}
	}
	return []llm.Tool{
		readFile,
		{
			Def: llm.ToolDef{
				Name:        "find_references",
				Description: "Find whole-word uses of an identifier (function, variable, type, property) across the repository, excluding node_modules. Returns up to 100 matches as path:line: text.",
				InputSchema: obj(map[string]any{
					"symbol": str("Identifier to look up, e.g. applyDiscount"),
					"path":   str("Repository-relative directory or file to search. Default \".\"."),
				}, "symbol"),
			},
			Run: func(ctx context.Context, in map[string]any) (string, error) {
				sym, err := llm.StringArg(in, "symbol")
				if err != nil {
					return "", err
				}
				if !identRe.MatchString(sym) {
					return "", fmt.Errorf("symbol %q is not an identifier", sym)
				}
				p := "."
				if _, ok := in["path"]; ok {
					if p, err = llm.StringArg(in, "path"); err != nil {
						return "", err
					}
				}
				q := regexp.QuoteMeta(sym)
				return fs.Grep(ctx, `(^|[^A-Za-z0-9_$])`+q+`([^A-Za-z0-9_$]|$)`, p)
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "git_blame",
				Description: "Show who last changed each line in a range of a file, with commit and date (git blame at the reviewed revision). At most 200 lines per call.",
				InputSchema: obj(map[string]any{
					"path":       str("Repository-relative file path"),
					"start_line": integer("First line (1-based)"),
					"end_line":   integer("Last line (inclusive). Default start_line+49."),
				}, "path", "start_line"),
			},
			Run: func(ctx context.Context, in map[string]any) (string, error) {
				p, err := llm.StringArg(in, "path")
				if err != nil {
					return "", err
				}
				rel, err := cleanRel(p)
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
				s = max(s, 1)
				if e < s {
					e = s + 49
				}
				e = min(e, s+maxBlameLines-1)
				// Confinement and existence check before handing the path to git.
				if _, err := fs.ReadFile(rel, 1, 1); err != nil {
					return "", err
				}
				return git.Blame(ctx, root, headRev, rel, s, e)
			},
		},
		{
			Def: llm.ToolDef{
				Name:        "read_pkg_types",
				Description: "Read the installed type declarations (.d.ts) of a dependency from node_modules, to check an API's real signature and behaviour. With no file, reads the package's declared entry point (package.json \"types\"/\"typings\", else index.d.ts, else @types/<package>).",
				InputSchema: obj(map[string]any{
					"package":    str("npm package name, e.g. zod or @octokit/rest"),
					"file":       str("Optional declaration file inside the package, e.g. lib/types.d.ts"),
					"start_line": integer("First line to return (1-based). Default 1."),
				}, "package"),
			},
			Run: func(ctx context.Context, in map[string]any) (string, error) {
				pkg, err := llm.StringArg(in, "package")
				if err != nil {
					return "", err
				}
				if !pkgRe.MatchString(pkg) {
					return "", fmt.Errorf("%q is not an npm package name", pkg)
				}
				file := ""
				if _, ok := in["file"]; ok {
					if file, err = llm.StringArg(in, "file"); err != nil {
						return "", err
					}
				}
				s, err := llm.IntArg(in, "start_line", 1)
				if err != nil {
					return "", err
				}
				rel, err := pkgTypesPath(fs.ReadFile, pkg, file)
				if err != nil {
					return "", err
				}
				body, err := fs.ReadFile(rel, s, 0)
				if err != nil {
					return "", err
				}
				return "// " + rel + "\n" + body, nil
			},
		},
	}
}

// cleanRel normalises a repo-relative path, rejecting escapes.
func cleanRel(p string) (string, error) {
	if p == "" || filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be relative to the repository root", p)
	}
	c := path.Clean(filepath.ToSlash(p))
	if c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, "-") {
		return "", fmt.Errorf("path %q escapes the repository", p)
	}
	return c, nil
}

type readFn func(rel string, start, end int) (string, error)

// pkgTypesPath resolves the declaration file to read for pkg. Only .d.ts
// files under node_modules/<pkg> (or node_modules/@types/<pkg>) qualify.
func pkgTypesPath(read readFn, pkg, file string) (string, error) {
	base := "node_modules/" + pkg
	if file != "" {
		rel, err := cleanRel(file)
		if err != nil {
			return "", err
		}
		if !typesRe.MatchString(rel) {
			return "", fmt.Errorf("%q is not a type declaration file (.d.ts)", file)
		}
		return base + "/" + rel, nil
	}
	if entry := declaredTypes(read, base); entry != "" {
		return entry, nil
	}
	for _, cand := range []string{base + "/index.d.ts", typesPkg(pkg) + "/index.d.ts"} {
		if _, err := read(cand, 1, 1); err == nil {
			return cand, nil
		}
	}
	if entry := declaredTypes(read, typesPkg(pkg)); entry != "" {
		return entry, nil
	}
	return "", fmt.Errorf("no installed type declarations found for %s", pkg)
}

// typesPkg maps foo -> node_modules/@types/foo and @s/foo -> node_modules/@types/s__foo.
func typesPkg(pkg string) string {
	if strings.HasPrefix(pkg, "@") {
		pkg = strings.Replace(pkg[1:], "/", "__", 1)
	}
	return "node_modules/@types/" + pkg
}

func declaredTypes(read readFn, base string) string {
	raw, err := read(base+"/package.json", 1, 400)
	if err != nil {
		return ""
	}
	var meta struct {
		Types   string `json:"types"`
		Typings string `json:"typings"`
	}
	if json.Unmarshal([]byte(stripLineNumbers(raw)), &meta) != nil {
		return ""
	}
	entry := meta.Types
	if entry == "" {
		entry = meta.Typings
	}
	rel, err := cleanRel(entry)
	if entry == "" || err != nil || !typesRe.MatchString(rel) {
		return ""
	}
	cand := base + "/" + rel
	if _, err := read(cand, 1, 1); err != nil {
		return ""
	}
	return cand
}

// numPrefix matches RepoFS.ReadFile's "%5d  " line prefix.
var numPrefix = regexp.MustCompile(`(?m)^ *\d+  `)

// stripLineNumbers undoes RepoFS.ReadFile's line numbering.
func stripLineNumbers(s string) string { return numPrefix.ReplaceAllString(s, "") }
