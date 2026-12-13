// Package evalcase loads Litmus eval cases (trap.json manifests) and turns
// each one into a throwaway git repository that `litmus check` can review.
//
// Three layouts are supported (SPEC 7, Phase 4):
//
//   - files: every file in the case directory is the base commit except
//     pr_files, which the PR commit adds (the Phase 1 missing-auth layout).
//   - overlay: base/ is the base commit, pr/ is overlaid on it for the PR
//     commit, and each open-prs/<name>/ overlay on base/ becomes a branch
//     standing in for another open PR.
//   - replay: a real historical PR, cloned from source.repo at pinned SHAs.
//     Ground truth is either listed explicitly or derived from a later fix
//     commit (source.fix): the lines that fix changed are where the bug was.
//
// Every materialized repo has branch main at the PR's base and branch pr at
// its head, and is left checked out on pr.
package evalcase

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ManifestName is the file that marks a directory as an eval case.
const ManifestName = "trap.json"

// Layouts.
const (
	LayoutFiles   = "files"
	LayoutOverlay = "overlay"
	LayoutReplay  = "replay"
)

// Expectation is one finding a case's ground truth says Litmus should keep.
// File is required; the other fields narrow the match when set. Kind,
// CollidesWith, Counterexample and Error are checked by the phase oracle
// tests, not by the eval scorer.
type Expectation struct {
	File     string `json:"file"`
	Line     int    `json:"line,omitempty"`
	EndLine  int    `json:"end_line,omitempty"`
	Analyzer string `json:"analyzer,omitempty"`
	Grade    string `json:"grade,omitempty"`

	Kind           string `json:"kind,omitempty"`
	CollidesWith   string `json:"collides_with,omitempty"`
	Counterexample string `json:"counterexample,omitempty"`
	Error          string `json:"error,omitempty"`
	// Note says where the expectation came from (e.g. a fix commit).
	Note string `json:"note,omitempty"`
}

// Expect is a case's ground truth.
type Expect struct {
	Kept []Expectation `json:"kept"`
	// DroppedBySkeptic lists files whose findings the Skeptic must drop.
	// A kept finding there is a false positive.
	DroppedBySkeptic []string `json:"dropped_by_skeptic,omitempty"`
	// TextConflicts and NoFinding name open PRs (openpr trap detail).
	TextConflicts []string `json:"text_conflicts,omitempty"`
	NoFinding     []string `json:"no_finding,omitempty"`
}

// Source pins a real historical PR for replay.
type Source struct {
	// Repo is a git URL (https://github.com/owner/name).
	Repo string `json:"repo"`
	// PR is the upstream PR number (informational).
	PR int `json:"pr,omitempty"`
	// Base and Head are full commit SHAs: the PR's base and its merged head.
	Base string `json:"base"`
	Head string `json:"head"`
	// Fix, when set, is a later commit that fixed a defect the PR
	// introduced. The non-test lines it changed in files the PR touched
	// become expectations (SZZ-style ground truth).
	Fix string `json:"fix,omitempty"`
	// Subdir is the package directory to review inside the repo.
	Subdir string `json:"subdir,omitempty"`
	// Tools are exact-version npm packages (e.g. "vitest@2.1.9") the
	// case's test runner needs. They are installed once into the cache with
	// install scripts disabled and linked as the reviewed dir's node_modules,
	// so analyzers can run the project's real tests without installing its
	// full dependency tree.
	Tools []string `json:"tools,omitempty"`
}

// Case is one eval case.
type Case struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags,omitempty"`

	// files layout
	PRFiles []string `json:"pr_files,omitempty"`
	// overlay layout
	Base    string   `json:"base,omitempty"`
	PR      string   `json:"pr,omitempty"`
	OpenPRs []string `json:"open_prs,omitempty"`
	// replay layout
	Source *Source `json:"source,omitempty"`

	Expect Expect `json:"expect"`

	// Dir is the case directory (set by Load).
	Dir string `json:"-"`
}

// Layout reports which layout the manifest uses.
func (c *Case) Layout() string {
	switch {
	case c.Source != nil:
		return LayoutReplay
	case c.Base != "" || c.PR != "":
		return LayoutOverlay
	default:
		return LayoutFiles
	}
}

// Kind is "replay" for real historical PRs and "synthetic" otherwise.
func (c *Case) Kind() string {
	if c.Layout() == LayoutReplay {
		return "replay"
	}
	return "synthetic"
}

// Clean reports whether the case expects zero kept findings. For replay
// cases with a fix commit the expectations are only known after
// materializing, so such a case is never clean.
func (c *Case) Clean() bool {
	return len(c.Expect.Kept) == 0 && (c.Source == nil || c.Source.Fix == "")
}

var (
	nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	shaRE  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	toolRE = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*@\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)
)

// Validate checks a manifest for mistakes that would make it unscoreable.
func (c *Case) Validate() error {
	if !nameRE.MatchString(c.Name) {
		return fmt.Errorf("name %q must be lowercase letters, digits, '.', '_' or '-'", c.Name)
	}
	if c.Description == "" {
		return fmt.Errorf("description is required")
	}
	switch c.Layout() {
	case LayoutFiles:
		if len(c.PRFiles) == 0 {
			return fmt.Errorf("files layout needs pr_files")
		}
		for _, f := range c.PRFiles {
			if err := relPath(f); err != nil {
				return fmt.Errorf("pr_files: %w", err)
			}
		}
	case LayoutOverlay:
		if c.Base == "" || c.PR == "" {
			return fmt.Errorf("overlay layout needs both base and pr")
		}
		for _, d := range append([]string{c.Base, c.PR}, c.OpenPRs...) {
			if err := relPath(d); err != nil {
				return fmt.Errorf("overlay dir: %w", err)
			}
		}
	case LayoutReplay:
		s := c.Source
		if !strings.HasPrefix(s.Repo, "https://") {
			return fmt.Errorf("source.repo must be an https git URL")
		}
		for _, sha := range []string{s.Base, s.Head} {
			if !shaRE.MatchString(sha) {
				return fmt.Errorf("source base/head must be full 40-hex SHAs, got %q", sha)
			}
		}
		if s.Fix != "" && !shaRE.MatchString(s.Fix) {
			return fmt.Errorf("source.fix must be a full 40-hex SHA")
		}
		if s.Subdir != "" {
			if err := relPath(s.Subdir); err != nil {
				return fmt.Errorf("source.subdir: %w", err)
			}
		}
		if len(c.OpenPRs) > 0 {
			return fmt.Errorf("replay cases cannot list open_prs")
		}
		for _, t := range s.Tools {
			if !toolRE.MatchString(t) {
				return fmt.Errorf("source.tools: %q must be an npm package pinned to an exact version (name@1.2.3)", t)
			}
		}
	}
	for i, e := range c.Expect.Kept {
		if e.File == "" {
			return fmt.Errorf("expect.kept[%d]: file is required", i)
		}
		if err := relPath(e.File); err != nil {
			return fmt.Errorf("expect.kept[%d]: %w", i, err)
		}
		if e.EndLine != 0 && e.EndLine < e.Line {
			return fmt.Errorf("expect.kept[%d]: end_line before line", i)
		}
		switch e.Grade {
		case "", "PROVEN", "OBSERVED", "INFERRED":
		default:
			return fmt.Errorf("expect.kept[%d]: unknown grade %q", i, e.Grade)
		}
	}
	return nil
}

func relPath(p string) error {
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(filepath.Clean(p), "..") {
		return fmt.Errorf("%q must be a relative path inside the case", p)
	}
	return nil
}

// LoadCase reads and validates dir/trap.json.
func LoadCase(dir string) (*Case, error) {
	data, err := os.ReadFile(filepath.Join(dir, ManifestName))
	if err != nil {
		return nil, fmt.Errorf("evalcase: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var c Case
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("evalcase: %s: %w", filepath.Join(dir, ManifestName), err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("evalcase: %s: %w", filepath.Join(dir, ManifestName), err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	c.Dir = abs
	return &c, nil
}

// LoadSuite finds every case under root (root itself may be one case),
// sorted by kind (synthetic first) then name. Case names must be unique.
func LoadSuite(root string) ([]*Case, error) {
	var cases []*Case
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// A case's own subdirectories (base/, pr/, src/...) are content.
			if p != root {
				if _, serr := os.Stat(filepath.Join(filepath.Dir(p), ManifestName)); serr == nil {
					return filepath.SkipDir
				}
			}
			if name := d.Name(); p != root && (strings.HasPrefix(name, ".") || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != ManifestName {
			return nil
		}
		c, err := LoadCase(filepath.Dir(p))
		if err != nil {
			return err
		}
		cases = append(cases, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("evalcase: no %s found under %s", ManifestName, root)
	}
	sort.Slice(cases, func(i, j int) bool {
		if cases[i].Kind() != cases[j].Kind() {
			return cases[i].Kind() == "synthetic"
		}
		return cases[i].Name < cases[j].Name
	})
	seen := map[string]string{}
	for _, c := range cases {
		if prev, ok := seen[c.Name]; ok {
			return nil, fmt.Errorf("evalcase: duplicate case name %q (%s and %s)", c.Name, prev, c.Dir)
		}
		seen[c.Name] = c.Dir
	}
	return cases, nil
}
