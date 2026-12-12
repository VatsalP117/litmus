package lang

import "context"

// Capability declares what operations a LanguageAdapter supports.
type Capability string

const (
	CapDetect      Capability = "detect"
	CapSymbols     Capability = "symbols"
	CapTypecheck   Capability = "typecheck"
	CapTest        Capability = "test"
	CapMutate      Capability = "mutate"
	CapExecSnippet Capability = "exec_snippet"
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
	Calls     []string `json:"calls,omitempty"`   // Normalized callee names inside this symbol
	Guards    []string `json:"guards,omitempty"`  // Middleware/auth/validation calls before main work
	Exported  bool     `json:"exported"`
	PureHint  bool     `json:"pure_hint"` // True when symbol has no obvious I/O imports
}

type SymbolsResponse struct {
	Symbols []SymbolInfo `json:"symbols"`
}

type CheckResult struct {
	Passed bool   `json:"passed"`
	Output string `json:"output"`
}

type TestResult struct {
	Passed      bool     `json:"passed"`
	FailedTests []string `json:"failed_tests,omitempty"`
	Output      string   `json:"output"`
}

type MutateRequest struct {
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
