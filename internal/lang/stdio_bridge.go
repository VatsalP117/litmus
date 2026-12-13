package lang

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/vatsalpatel/litmus/internal/sandbox"
)

// ErrUnsupported is returned for LanguageAdapter methods whose capability the plugin did not declare.
var ErrUnsupported = errors.New("lang: capability not supported by adapter")

// maxFrameBytes bounds a single NDJSON response frame.
const maxFrameBytes = 64 << 20

// PluginSpec describes how to launch an external NDJSON-over-stdio plugin.
type PluginSpec struct {
	Command []string // e.g. ["node", "/abs/plugins/lang-ts/dist/index.js"]
	Dir     string   // working directory for the plugin process
	// Stderr receives the plugin's stderr (debug logs). Never parsed as protocol.
	Stderr io.Writer
}

// StdioPlugin is a running plugin process speaking the SPEC 3.3 wire protocol.
// Calls are serialized: one request is in flight at a time.
type StdioPlugin struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	frames chan frameOrErr

	mu     sync.Mutex // serializes Call
	nextID int

	closeOnce sync.Once
	closed    chan struct{}
	waitDone  chan struct{}
	waitErr   error
}

type frameOrErr struct {
	line []byte
	err  error
}

// StartPlugin launches the plugin in its own process group with a scrubbed env:
// plugins parse target-repo files and never need host secrets.
func StartPlugin(spec PluginSpec) (*StdioPlugin, error) {
	if len(spec.Command) == 0 {
		return nil, errors.New("lang: plugin command is empty")
	}
	cmd := exec.Command(spec.Command[0], spec.Command[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = sandbox.BuildScrubbedEnv(nil, nil)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if spec.Stderr != nil {
		cmd.Stderr = spec.Stderr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("lang: plugin stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("lang: plugin stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("lang: start plugin %q: %w", spec.Command[0], err)
	}

	p := &StdioPlugin{cmd: cmd, stdin: stdin, frames: make(chan frameOrErr, 1),
		closed: make(chan struct{}), waitDone: make(chan struct{})}
	go p.readLoop(stdout)
	go func() {
		p.waitErr = cmd.Wait()
		close(p.waitDone)
	}()
	return p, nil
}

func (p *StdioPlugin) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := readFrame(br)
		if len(bytes.TrimSpace(line)) > 0 && !p.send(frameOrErr{line: line}) {
			return
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("lang: plugin closed stdout")
			}
			p.send(frameOrErr{err: err})
			close(p.frames)
			return
		}
	}
}

// send delivers a frame unless the plugin is being closed.
func (p *StdioPlugin) send(f frameOrErr) bool {
	select {
	case p.frames <- f:
		return true
	case <-p.closed:
		return false
	}
}

func readFrame(br *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		buf = append(buf, chunk...)
		if len(buf) > maxFrameBytes {
			return nil, fmt.Errorf("lang: plugin frame exceeds %d bytes", maxFrameBytes)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

// Call sends one request and decodes the matching response's result into out.
func (p *StdioPlugin) Call(ctx context.Context, method string, params, out any) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.nextID++
	id := strconv.Itoa(p.nextID)
	req, err := json.Marshal(WireRequest{ID: id, Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("lang: encode %s request: %w", method, err)
	}
	if _, err := p.stdin.Write(append(req, '\n')); err != nil {
		return fmt.Errorf("lang: write %s request: %w", method, err)
	}

	for {
		select {
		case <-ctx.Done():
			// The response may still arrive later; the plugin is no longer in a
			// known state, so kill it rather than risk mismatched frames.
			p.kill()
			return fmt.Errorf("lang: %s: %w", method, ctx.Err())
		case f, ok := <-p.frames:
			if !ok {
				return fmt.Errorf("lang: %s: plugin exited", method)
			}
			if f.err != nil {
				return fmt.Errorf("lang: %s: %w", method, f.err)
			}
			var resp struct {
				ID     string          `json:"id"`
				OK     bool            `json:"ok"`
				Result json.RawMessage `json:"result"`
				Error  string          `json:"error"`
			}
			if err := json.Unmarshal(f.line, &resp); err != nil {
				return fmt.Errorf("lang: %s: malformed frame %q: %w", method, truncate(f.line, 200), err)
			}
			if resp.ID != id {
				// Stale or unsolicited frame (e.g. error for an unparsable line); skip it.
				continue
			}
			if !resp.OK {
				return fmt.Errorf("lang: %s: plugin error: %s", method, resp.Error)
			}
			if out == nil || len(resp.Result) == 0 {
				return nil
			}
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("lang: %s: decode result: %w", method, err)
			}
			return nil
		}
	}
}

// Close ends the plugin: closes stdin, waits briefly, then kills its process group.
func (p *StdioPlugin) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		_ = p.stdin.Close()
		select {
		case <-p.waitDone:
		case <-time.After(2 * time.Second):
			p.kill()
			<-p.waitDone
		}
	})
	return nil
}

func (p *StdioPlugin) kill() {
	if p.cmd.Process != nil {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	}
}

func truncate(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "..."
	}
	return string(b)
}

// StdioAdapter implements LanguageAdapter on top of a StdioPlugin.
type StdioAdapter struct {
	// Runner executes the plugin's test and snippet plans; defaults to
	// sandbox.SafeRunner (scrubbed env, own process group, deadlines).
	Runner sandbox.Runner

	plugin *StdioPlugin
	name   string
	caps   map[Capability]bool
	order  []Capability
}

// NewStdioAdapter performs the capabilities handshake.
func NewStdioAdapter(ctx context.Context, p *StdioPlugin) (*StdioAdapter, error) {
	var hello struct {
		Name         string       `json:"name"`
		Capabilities []Capability `json:"capabilities"`
	}
	if err := p.Call(ctx, "capabilities", nil, &hello); err != nil {
		return nil, fmt.Errorf("lang: handshake: %w", err)
	}
	a := &StdioAdapter{plugin: p, name: hello.Name, caps: make(map[Capability]bool)}
	for _, c := range hello.Capabilities {
		if !a.caps[c] {
			a.caps[c] = true
			a.order = append(a.order, c)
		}
	}
	return a, nil
}

func (a *StdioAdapter) Name() string               { return a.name }
func (a *StdioAdapter) Capabilities() []Capability { return append([]Capability(nil), a.order...) }
func (a *StdioAdapter) Close() error               { return a.plugin.Close() }

func (a *StdioAdapter) call(ctx context.Context, c Capability, method string, params, out any) error {
	if !a.caps[c] {
		return fmt.Errorf("%w: %s", ErrUnsupported, c)
	}
	return a.plugin.Call(ctx, method, params, out)
}

func (a *StdioAdapter) Detect(ctx context.Context, repoRoot string) (*ProjectInfo, error) {
	var out ProjectInfo
	if err := a.call(ctx, CapDetect, "detect", map[string]string{"repo_root": repoRoot}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *StdioAdapter) Symbols(ctx context.Context, req SymbolsRequest) (*SymbolsResponse, error) {
	var out SymbolsResponse
	if err := a.call(ctx, CapSymbols, "symbols", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *StdioAdapter) Typecheck(ctx context.Context, worktree string) (*CheckResult, error) {
	var out CheckResult
	if err := a.call(ctx, CapTypecheck, "typecheck", map[string]string{"worktree": worktree}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RunTests asks the plugin for a test plan and executes it in the sandbox
// runner: the plugin never spawns target-repo processes itself.
func (a *StdioAdapter) RunTests(ctx context.Context, worktree string, related []string) (*TestResult, error) {
	var plan struct {
		Command   []string `json:"command"`
		TestFiles []string `json:"test_files"`
		Format    string   `json:"format"`
		Runner    string   `json:"runner"`
	}
	params := map[string]any{"worktree": worktree, "related_files": related}
	if err := a.call(ctx, CapTest, "test_plan", params, &plan); err != nil {
		return nil, err
	}
	if len(plan.Command) == 0 {
		return &TestResult{Passed: true, Output: "no tests found", Runner: plan.Runner}, nil
	}
	res, err := a.runner().Run(ctx, sandbox.RunRequest{
		Dir: worktree, Name: plan.Command[0], Args: plan.Command[1:], ExtraEnv: TargetEnv,
	})
	if err != nil {
		return nil, fmt.Errorf("lang: run tests: %w", err)
	}
	out := &TestResult{
		Passed:    res.ExitCode == 0 && !res.TimedOut,
		Output:    tail(res.Stdout+res.Stderr, 8000),
		TestFiles: plan.TestFiles,
		TimedOut:  res.TimedOut,
		Runner:    plan.Runner,
	}
	if plan.Format == "tap" {
		out.FailedTests = failedTAP(res.Stdout)
	}
	return out, nil
}

func (a *StdioAdapter) Mutate(ctx context.Context, req MutateRequest) ([]Mutant, error) {
	var out struct {
		Mutants []Mutant `json:"mutants"`
	}
	if err := a.call(ctx, CapMutate, "mutate", req, &out); err != nil {
		return nil, err
	}
	return out.Mutants, nil
}

// ExecSnippet asks the plugin where to write the snippet and how to run it,
// then writes it into the worktree and runs it in the sandbox runner.
func (a *StdioAdapter) ExecSnippet(ctx context.Context, worktree, code string) (*ExecResult, error) {
	var plan struct {
		File    string   `json:"file"`
		Command []string `json:"command"`
	}
	params := map[string]string{"worktree": worktree, "code": code}
	if err := a.call(ctx, CapExecSnippet, "exec_plan", params, &plan); err != nil {
		return nil, err
	}
	if len(plan.Command) == 0 || plan.File == "" || filepath.IsAbs(plan.File) || !filepath.IsLocal(plan.File) {
		return nil, fmt.Errorf("lang: exec_plan: invalid plan %+v", plan)
	}
	path := filepath.Join(worktree, plan.File)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("lang: exec snippet: %w", err)
	}
	if err := os.WriteFile(path, []byte(code), 0o644); err != nil {
		return nil, fmt.Errorf("lang: exec snippet: %w", err)
	}
	defer os.Remove(path)
	res, err := a.runner().Run(ctx, sandbox.RunRequest{
		Dir: worktree, Name: plan.Command[0], Args: plan.Command[1:], ExtraEnv: TargetEnv,
	})
	if err != nil {
		return nil, fmt.Errorf("lang: exec snippet: %w", err)
	}
	return &ExecResult{ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: tail(res.Stderr, 8000), TimedOut: res.TimedOut}, nil
}

func (a *StdioAdapter) FuzzSeeds(ctx context.Context, req FuzzRequest) (*FuzzSeeds, error) {
	var out FuzzSeeds
	if err := a.call(ctx, CapFuzz, "fuzz_seeds", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (a *StdioAdapter) FuzzHarness(ctx context.Context, req FuzzRequest) (string, error) {
	var out struct {
		Code string `json:"code"`
	}
	if err := a.call(ctx, CapFuzz, "fuzz_harness", req, &out); err != nil {
		return "", err
	}
	return out.Code, nil
}

func (a *StdioAdapter) SlopScan(ctx context.Context, req SlopRequest) (*SlopResult, error) {
	var out SlopResult
	if err := a.call(ctx, CapSlop, "slop_scan", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TargetEnv is added to the scrubbed environment of target-repo processes.
var TargetEnv = []string{"CI=true", "NODE_ENV=test"}

func (a *StdioAdapter) runner() sandbox.Runner {
	if a.Runner != nil {
		return a.Runner
	}
	return sandbox.NewSafeRunner()
}

var tapFailure = regexp.MustCompile(`(?m)^\s*not ok \d+ - (.+?)(?:\s+#.*)?$`)

func failedTAP(out string) []string {
	var names []string
	for _, m := range tapFailure.FindAllStringSubmatch(out, -1) {
		names = append(names, m[1])
	}
	return names
}

func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

// LocateTSPlugin finds plugins/lang-ts/dist/index.js. Order: $LITMUS_LANG_TS,
// then walking up from the executable's directory and from the working directory.
func LocateTSPlugin() (string, error) {
	if p := os.Getenv("LITMUS_LANG_TS"); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("lang: LITMUS_LANG_TS=%s: %w", p, err)
		}
		return filepath.Abs(p)
	}
	var starts []string
	if exe, err := os.Executable(); err == nil {
		starts = append(starts, filepath.Dir(exe))
	}
	if wd, err := os.Getwd(); err == nil {
		starts = append(starts, wd)
	}
	rel := filepath.Join("plugins", "lang-ts", "dist", "index.js")
	for _, s := range starts {
		for dir := s; ; dir = filepath.Dir(dir) {
			cand := filepath.Join(dir, rel)
			if _, err := os.Stat(cand); err == nil {
				return cand, nil
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return "", fmt.Errorf("lang: %s not found; build it with `cd plugins/lang-ts && npm install && npm run build` or set LITMUS_LANG_TS", rel)
}
