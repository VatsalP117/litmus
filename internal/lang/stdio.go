package lang

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vatsalpatel/litmus/internal/sandbox"
)

// StdioAdapter bridges Go core to an external LanguageAdapter plugin (e.g. plugins/lang-ts)
// over NDJSON stdio while executing sandboxed repo commands (tsc, tests, snippets) concurrently
// through sandbox.Runner with scrubbed environments and Setpgid timeouts.
type StdioAdapter struct {
	name       string
	caps       []Capability
	pluginDir  string
	runner     sandbox.Runner
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	reader     *bufio.Scanner
	mu         sync.Mutex
	closed     bool
	seq        atomic.Uint64
	stderrHook func(string)
}

type StdioOptions struct {
	PluginDir  string         // Directory containing package.json & dist/index.js (e.g. plugins/lang-ts)
	Command    []string       // Optional explicit command override; defaults to ["node", "<PluginDir>/dist/index.js"]
	Runner     sandbox.Runner // Used for concurrent sandboxed Typecheck/RunTests/ExecSnippet
	StderrHook func(string)
}

// DiscoverLangTSDir locates plugins/lang-ts relative to repoRoot, cwd, or executable path.
func DiscoverLangTSDir(repoRoot string) (string, error) {
	candidates := []string{}
	if envDir := os.Getenv("LITMUS_LANG_TS_DIR"); envDir != "" {
		candidates = append(candidates, envDir)
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(cwd, "plugins", "lang-ts"),
			filepath.Join(cwd, "..", "plugins", "lang-ts"),
			filepath.Join(cwd, "..", "..", "plugins", "lang-ts"),
			filepath.Join(cwd, "..", "..", "..", "plugins", "lang-ts"),
		)
	}
	if repoRoot != "" {
		candidates = append(candidates,
			filepath.Join(repoRoot, "plugins", "lang-ts"),
			filepath.Join(repoRoot, "..", "..", "..", "plugins", "lang-ts"),
		)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "plugins", "lang-ts"),
			filepath.Join(exeDir, "..", "plugins", "lang-ts"),
		)
	}
	for _, c := range candidates {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(abs, "dist", "index.js")); err == nil {
			return abs, nil
		}
	}
	return "", fmt.Errorf("lang: could not locate built plugins/lang-ts/dist/index.js (run `cd plugins/lang-ts && npm run build`)")
}

// NewStdioAdapter spawns an external NDJSON-over-stdio LanguageAdapter plugin using a scrubbed env.
func NewStdioAdapter(ctx context.Context, opts StdioOptions) (*StdioAdapter, error) {
	runner := opts.Runner
	if runner == nil {
		runner = sandbox.NewSafeRunner()
	}

	argv := opts.Command
	pluginDir := opts.PluginDir
	if len(argv) == 0 {
		if pluginDir == "" {
			var err error
			pluginDir, err = DiscoverLangTSDir("")
			if err != nil {
				return nil, err
			}
		}
		argv = []string{"node", filepath.Join(pluginDir, "dist", "index.js")}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = sandbox.BuildScrubbedEnv(nil, []string{"CI=true", "NODE_ENV=test"})
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("lang: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("lang: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("lang: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("lang: start plugin %v: %w", argv, err)
	}

	scanner := bufio.NewScanner(stdout)
	// Support large AST/mutant responses up to 16MB.
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)

	a := &StdioAdapter{
		pluginDir:  pluginDir,
		runner:     runner,
		cmd:        cmd,
		stdin:      stdin,
		reader:     scanner,
		stderrHook: opts.StderrHook,
	}

	go func() {
		errScan := bufio.NewScanner(stderr)
		for errScan.Scan() {
			if a.stderrHook != nil {
				a.stderrHook(errScan.Text())
			}
		}
	}()

	var capRes struct {
		Name         string       `json:"name"`
		Capabilities []Capability `json:"capabilities"`
	}
	if err := a.call(ctx, "capabilities", nil, &capRes); err != nil {
		_ = a.Close()
		return nil, fmt.Errorf("lang: capabilities handshake: %w", err)
	}
	a.name = capRes.Name
	a.caps = capRes.Capabilities
	return a, nil
}

func (a *StdioAdapter) Name() string               { return a.name }
func (a *StdioAdapter) Capabilities() []Capability { return append([]Capability(nil), a.caps...) }

func (a *StdioAdapter) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	a.closed = true
	_ = a.stdin.Close()
	if a.cmd != nil && a.cmd.Process != nil {
		_ = syscall.Kill(-a.cmd.Process.Pid, syscall.SIGKILL)
		_ = a.cmd.Wait()
	}
	return nil
}

func (a *StdioAdapter) call(ctx context.Context, method string, params any, out any) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return fmt.Errorf("lang: adapter closed")
	}

	id := fmt.Sprintf("%d", a.seq.Add(1))
	req := WireRequest{ID: id, Method: method, Params: params}
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("lang: marshal %s: %w", method, err)
	}

	if _, err := a.stdin.Write(append(payload, '\n')); err != nil {
		return fmt.Errorf("lang: write %s: %w", method, err)
	}

	type readResult struct {
		line []byte
		ok   bool
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		ok := a.reader.Scan()
		var line []byte
		if ok {
			line = append([]byte(nil), a.reader.Bytes()...)
		}
		ch <- readResult{line: line, ok: ok, err: a.reader.Err()}
	}()

	var rr readResult
	select {
	case <-ctx.Done():
		return fmt.Errorf("lang: %s canceled: %w", method, ctx.Err())
	case rr = <-ch:
	}

	if !rr.ok {
		if rr.err != nil {
			return fmt.Errorf("lang: read %s: %w", method, rr.err)
		}
		return fmt.Errorf("lang: unexpected EOF on %s", method)
	}

	var raw struct {
		ID     string          `json:"id"`
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(rr.line, &raw); err != nil {
		return fmt.Errorf("lang: unmarshal %s response: %w", method, err)
	}
	if !raw.OK {
		return fmt.Errorf("lang: %s error: %s", method, raw.Error)
	}
	if out != nil && len(raw.Result) > 0 {
		if err := json.Unmarshal(raw.Result, out); err != nil {
			return fmt.Errorf("lang: decode %s result: %w", method, err)
		}
	}
	return nil
}

func (a *StdioAdapter) Detect(ctx context.Context, repoRoot string) (*ProjectInfo, error) {
	var info ProjectInfo
	if err := a.call(ctx, "detect", map[string]any{"repo_root": repoRoot}, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (a *StdioAdapter) Symbols(ctx context.Context, req SymbolsRequest) (*SymbolsResponse, error) {
	var resp SymbolsResponse
	if err := a.call(ctx, "symbols", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (a *StdioAdapter) Mutate(ctx context.Context, req MutateRequest) ([]Mutant, error) {
	var mutants []Mutant
	if err := a.call(ctx, "mutate", req, &mutants); err != nil {
		return nil, err
	}
	return mutants, nil
}

// Typecheck executes `tsc --noEmit` inside worktree using sandbox.Runner (Setpgid + scrubbed env)
// so concurrent analyzers can typecheck separate worktrees in parallel.
func (a *StdioAdapter) Typecheck(ctx context.Context, worktree string) (*CheckResult, error) {
	tscBin := a.findTscBin(worktree)
	args := []string{"--noEmit"}
	tsconfig := filepath.Join(worktree, "tsconfig.json")
	if _, err := os.Stat(tsconfig); err == nil {
		args = append(args, "-p", tsconfig)
	}

	res, err := a.runner.Run(ctx, sandbox.RunRequest{
		Dir:      worktree,
		Name:     tscBin,
		Args:     args,
		Timeout:  30 * time.Second,
		ExtraEnv: []string{"CI=true", "NODE_ENV=test"},
	})
	if err != nil {
		return nil, fmt.Errorf("lang: typecheck: %w", err)
	}
	out := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
	return &CheckResult{
		Passed: res.ExitCode == 0 && !res.TimedOut,
		Output: out,
	}, nil
}

// RunTests executes the project's test runner inside worktree using sandbox.Runner
// (Setpgid + scrubbed env), supporting parallel worker pools safely.
func (a *StdioAdapter) RunTests(ctx context.Context, worktree string, relatedFiles []string) (*TestResult, error) {
	cmdName, args := detectTestCommand(worktree, relatedFiles)
	res, err := a.runner.Run(ctx, sandbox.RunRequest{
		Dir:      worktree,
		Name:     cmdName,
		Args:     args,
		Timeout:  30 * time.Second,
		ExtraEnv: []string{"CI=true", "NODE_ENV=test"},
	})
	if err != nil {
		return nil, fmt.Errorf("lang: run tests: %w", err)
	}
	out := strings.TrimSpace(res.Stdout + "\n" + res.Stderr)
	var failed []string
	for _, line := range strings.Split(out, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "not ok") || strings.HasPrefix(trim, "FAIL ") || strings.HasPrefix(trim, "✖") {
			failed = append(failed, trim)
		}
	}
	return &TestResult{
		Passed:      res.ExitCode == 0 && !res.TimedOut,
		FailedTests: failed,
		Output:      out,
	}, nil
}

// ExecSnippet writes a temporary TypeScript/ESM snippet in worktree, runs it via sandbox.Runner,
// and deletes the temporary file on return.
func (a *StdioAdapter) ExecSnippet(ctx context.Context, worktree string, code string) (*ExecResult, error) {
	tmpName := fmt.Sprintf(".litmus-fuzz-%d-%d.mts", os.Getpid(), a.seq.Add(1))
	tmpPath := filepath.Join(worktree, tmpName)
	if err := os.WriteFile(tmpPath, []byte(code), 0o600); err != nil {
		return nil, fmt.Errorf("lang: write snippet: %w", err)
	}
	defer os.Remove(tmpPath)

	res, err := a.runner.Run(ctx, sandbox.RunRequest{
		Dir:      worktree,
		Name:     "node",
		Args:     []string{tmpPath},
		Timeout:  15 * time.Second,
		ExtraEnv: []string{"CI=true", "NODE_ENV=test"},
	})
	if err != nil {
		return nil, fmt.Errorf("lang: exec snippet: %w", err)
	}
	return &ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		TimedOut: res.TimedOut,
	}, nil
}

func (a *StdioAdapter) findTscBin(worktree string) string {
	local := filepath.Join(worktree, "node_modules", ".bin", "tsc")
	if _, err := os.Stat(local); err == nil {
		return local
	}
	if a.pluginDir != "" {
		pluginTsc := filepath.Join(a.pluginDir, "node_modules", ".bin", "tsc")
		if _, err := os.Stat(pluginTsc); err == nil {
			return pluginTsc
		}
	}
	return "tsc"
}

func detectTestCommand(worktree string, relatedFiles []string) (string, []string) {
	pkgPath := filepath.Join(worktree, "package.json")
	data, err := os.ReadFile(pkgPath)
	if err == nil {
		var pkg struct {
			Scripts         map[string]string `json:"scripts"`
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
		}
		if json.Unmarshal(data, &pkg) == nil {
			testScript := pkg.Scripts["test"]
			if strings.Contains(testScript, "vitest") || pkg.DevDependencies["vitest"] != "" {
				bin := filepath.Join(worktree, "node_modules", ".bin", "vitest")
				if _, statErr := os.Stat(bin); statErr == nil {
					args := []string{"run"}
					if len(relatedFiles) > 0 {
						args = append(args, "--related")
						args = append(args, relatedFiles...)
					}
					return bin, args
				}
			}
			if strings.Contains(testScript, "jest") || pkg.DevDependencies["jest"] != "" {
				bin := filepath.Join(worktree, "node_modules", ".bin", "jest")
				if _, statErr := os.Stat(bin); statErr == nil {
					args := []string{"--ci"}
					if len(relatedFiles) > 0 {
						args = append(args, "--findRelatedTests")
						args = append(args, relatedFiles...)
					}
					return bin, args
				}
			}
			if strings.HasPrefix(strings.TrimSpace(testScript), "node ") {
				fields := strings.Fields(testScript)
				return fields[0], fields[1:]
			}
			if testScript != "" {
				return "npm", []string{"test", "--silent"}
			}
		}
	}
	return "node", []string{"--test"}
}
