package lang

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Capability declares what operations a LanguageAdapter supports.
type Capability string

const (
	CapDetect      Capability = "detect"
	CapSymbols     Capability = "symbols"
	CapTypecheck   Capability = "typecheck"
	CapTest        Capability = "test"
	CapMutate      Capability = "mutate"
	CapExecSnippet Capability = "exec_snippet"
	// CapFuzz: the adapter implements Fuzzer (type-directed seeds and
	// differential harnesses for ExecSnippet).
	CapFuzz Capability = "fuzz"
	// CapSlop: the adapter implements SlopScanner (AI-slop / test-gaming
	// signals on the lines a change added).
	CapSlop Capability = "slop"
)

// LanguageAdapter is Axis 1 of Litmus's orthogonal plugin architecture.
// Adding a new language means implementing this contract once (in-process or via stdio).
type LanguageAdapter interface {
	Name() string
	Capabilities() []Capability
	Detect(ctx context.Context, repoRoot string) (*ProjectInfo, error)
	Symbols(ctx context.Context, req SymbolsRequest) (*SymbolsResponse, error)
	Typecheck(ctx context.Context, worktree string) (*CheckResult, error)
	RunTests(ctx context.Context, worktree string, relatedFiles []string) (*TestResult, error)
	Mutate(ctx context.Context, req MutateRequest) ([]Mutant, error)
	ExecSnippet(ctx context.Context, worktree string, code string) (*ExecResult, error)
}

type ProjectInfo struct {
	Language       string `json:"language"`
	PackageManager string `json:"package_manager,omitempty"` // npm | pnpm | yarn | bun
	TestRunner     string `json:"test_runner,omitempty"`     // vitest | jest | node
	HasTypecheck   bool   `json:"has_typecheck"`
}

type SymbolsRequest struct {
	RepoRoot     string   `json:"repo_root"`
	ChangedFiles []string `json:"changed_files"`
	SiblingFiles []string `json:"sibling_files,omitempty"`
}

type SymbolInfo struct {
	File      string   `json:"file"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"` // function | method | route | handler
	StartLine int      `json:"start_line"`
	EndLine   int      `json:"end_line"`
	Signature string   `json:"signature,omitempty"`
	Calls     []string `json:"calls,omitempty"`  // Normalized callee names inside this symbol
	Guards    []string `json:"guards,omitempty"` // Middleware/auth/validation calls before main work
	Exported  bool     `json:"exported"`
	PureHint  bool     `json:"pure_hint"` // True when symbol has no obvious I/O imports
}

type SymbolsResponse struct {
	Symbols []SymbolInfo `json:"symbols"`
}

type CheckResult struct {
	Passed bool   `json:"passed"`
	Output string `json:"output"`
	// Diagnostics are the structured errors behind Output (paths relative to
	// the checked worktree, "/"-separated). Optional for adapters.
	Diagnostics []Diagnostic `json:"diagnostics,omitempty"`
}

// Location is a position in a source file (1-based line and column).
type Location struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Message string `json:"message,omitempty"`
}

// Diagnostic is one compiler/type-checker error.
type Diagnostic struct {
	File    string     `json:"file,omitempty"` // empty for project-level errors
	Line    int        `json:"line,omitempty"`
	Column  int        `json:"column,omitempty"`
	Code    int        `json:"code"`
	Message string     `json:"message"`
	Related []Location `json:"related,omitempty"` // e.g. the declaration a bad call refers to
}

type TestResult struct {
	Passed      bool     `json:"passed"`
	FailedTests []string `json:"failed_tests,omitempty"`
	Output      string   `json:"output"`
	// TestFiles are the test files the run covered; empty means no tests
	// were found for the requested files (Passed is then vacuous).
	TestFiles []string `json:"test_files,omitempty"`
	TimedOut  bool     `json:"timed_out,omitempty"`
	Runner    string   `json:"runner,omitempty"`
}

type MutateRequest struct {
	RepoRoot     string `json:"repo_root"` // tree holding File (e.g. a worktree)
	File         string `json:"file"`
	ChangedLines []int  `json:"changed_lines"`
	MaxMutants   int    `json:"max_mutants"`
}

type Mutant struct {
	ID          string `json:"id"`
	File        string `json:"file"`
	Line        int    `json:"line"`
	Kind        string `json:"kind"` // delete_guard | flip_comparison | drop_await | invert_bool
	Description string `json:"description"`
	Original    string `json:"original"`
	Replacement string `json:"replacement"`
	PatchedSrc  string `json:"patched_src"`
}

type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timed_out"`
}

// Fuzzer is implemented by adapters declaring CapFuzz. Values use the
// "tagged JSON" encoding (SPEC 4, difffuzz): plain JSON plus
// {"$litmus": tag, ...} objects for NaN, ±Infinity, -0, undefined, dates, bigints.
type Fuzzer interface {
	// FuzzSeeds returns type-directed edge-case argument lists for a function.
	FuzzSeeds(ctx context.Context, req FuzzRequest) (*FuzzSeeds, error)
	// FuzzHarness returns code for ExecSnippet that calls the function once
	// per input and prints FuzzOutcome lines (see ParseFuzzOutput).
	FuzzHarness(ctx context.Context, req FuzzRequest) (string, error)
}

type FuzzRequest struct {
	Worktree string            `json:"worktree"`
	File     string            `json:"file"`
	Function string            `json:"function"`
	Count    int               `json:"count,omitempty"`
	Inputs   []json.RawMessage `json:"inputs,omitempty"` // each a JSON array of tagged arguments
}

type Param struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Optional bool   `json:"optional"`
}

type FuzzSeeds struct {
	Params []Param           `json:"params"`
	Inputs []json.RawMessage `json:"inputs"`
}

// FuzzOutcome is one harness result line.
type FuzzOutcome struct {
	I       int             `json:"i"`
	OK      bool            `json:"ok"`
	Value   json.RawMessage `json:"value,omitempty"`
	Error   *FuzzError      `json:"error,omitempty"`
	Display string          `json:"display,omitempty"` // the call, in the target language's syntax
}

type FuzzError struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

// FuzzLinePrefix marks harness result lines on stdout.
const FuzzLinePrefix = "LITMUS_FUZZ "

// ParseFuzzOutput extracts outcomes from harness stdout. A {"fatal": ...}
// line (module failed to load, function missing) is returned as an error.
func ParseFuzzOutput(stdout string) ([]FuzzOutcome, error) {
	var out []FuzzOutcome
	for _, line := range strings.Split(stdout, "\n") {
		rest, ok := strings.CutPrefix(line, FuzzLinePrefix)
		if !ok {
			continue
		}
		var probe struct {
			Fatal string `json:"fatal"`
		}
		if json.Unmarshal([]byte(rest), &probe) == nil && probe.Fatal != "" {
			return out, fmt.Errorf("lang: fuzz harness: %s", probe.Fatal)
		}
		var o FuzzOutcome
		if err := json.Unmarshal([]byte(rest), &o); err != nil {
			return out, fmt.Errorf("lang: fuzz harness: bad result line: %w", err)
		}
		out = append(out, o)
	}
	return out, nil
}

// SlopScanner is implemented by adapters declaring CapSlop. It reports raw
// facts only; the aislop analyzer decides which become findings and grades them.
type SlopScanner interface {
	SlopScan(ctx context.Context, req SlopRequest) (*SlopResult, error)
}

type SlopRequest struct {
	RepoRoot string     `json:"repo_root"` // tree holding the head side of Files
	Files    []SlopFile `json:"files"`
	// MaxIndexFiles caps repository files indexed for reinvented utilities.
	MaxIndexFiles int `json:"max_index_files,omitempty"`
}

type SlopFile struct {
	Path         string `json:"path"`
	ChangedLines []int  `json:"changed_lines"`
	// BaseSrc is the file on the base side; nil for new files.
	BaseSrc *string `json:"base_src,omitempty"`
}

// SlopSignal kinds.
const (
	SlopSkipAdded          = "skip_added"
	SlopAssertionWeakened  = "assertion_weakened"
	SlopSwallowedError     = "swallowed_error"
	SlopSwallowedAssertion = "swallowed_assertion"
	SlopReinventedUtility  = "reinvented_utility"
	SlopUnknownAPI         = "unknown_api"
)

type SlopSignal struct {
	Kind     string    `json:"kind"`
	File     string    `json:"file"`
	Line     int       `json:"line"`
	EndLine  int       `json:"end_line"`
	Symbol   string    `json:"symbol,omitempty"`
	Message  string    `json:"message"`
	Evidence string    `json:"evidence"`
	Related  *Location `json:"related,omitempty"`
	Fix      *SlopFix  `json:"fix,omitempty"`
}

// SlopFix replaces File:StartLine-EndLine with Replacement.
type SlopFix struct {
	StartLine   int    `json:"start_line"`
	EndLine     int    `json:"end_line"`
	Replacement string `json:"replacement"`
}

type SlopResult struct {
	Signals []SlopSignal `json:"signals"`
	Stats   struct {
		Files        int `json:"files"`
		IndexedFiles int `json:"indexed_files"`
	} `json:"stats"`
}

// WireRequest / WireResponse define the NDJSON stdio contract for external plugins.
type WireRequest struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type WireResponse struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}
