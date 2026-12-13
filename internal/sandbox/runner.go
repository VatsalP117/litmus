// Package sandbox runs target-repo commands (tests, mutants, fuzz harnesses)
// with a scrubbed environment, in their own process group, under a deadline,
// with bounded output (SPEC 5).
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// DefaultEnvAllowlist restricts target-repo subprocesses to safe OS variables.
// INVARIANT: Secrets such as ANTHROPIC_API_KEY, OPENAI_API_KEY, and GITHUB_TOKEN
// must NEVER be inherited by target repo builds, tests, mutants, or fuzz harnesses.
var DefaultEnvAllowlist = []string{
	"PATH",
	"HOME",
	"TMPDIR",
	"LANG",
	"LC_ALL",
	"USER",
}

// DefaultMaxOutput caps captured stdout and stderr (each).
const DefaultMaxOutput = 4 << 20

// waitDelay bounds how long Wait lingers for output pipes held open by
// grandchildren after the main process has exited or been killed.
const waitDelay = 2 * time.Second

type RunRequest struct {
	Dir       string
	Name      string
	Args      []string
	Timeout   time.Duration
	ExtraEnv  []string // Explicit safe overrides, e.g. "CI=true", "NODE_ENV=test"
	Allowlist []string // Defaults to DefaultEnvAllowlist when empty
	MaxOutput int      // per stream; defaults to DefaultMaxOutput
}

type RunResult struct {
	ExitCode  int
	Stdout    string
	Stderr    string
	TimedOut  bool
	Truncated bool // output exceeded MaxOutput and was cut
	Duration  time.Duration
}

// Runner executes target-repo commands with env scrubbing and process-group timeouts.
type Runner interface {
	Run(ctx context.Context, req RunRequest) (*RunResult, error)
}

type SafeRunner struct{}

func NewSafeRunner() *SafeRunner {
	return &SafeRunner{}
}

// Run starts the command in its own process group. On timeout or
// cancellation the whole group is killed; after a normal exit, any
// processes the command left behind in its group are killed too.
func (r *SafeRunner) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	max := req.MaxOutput
	if max <= 0 {
		max = DefaultMaxOutput
	}

	cmd := exec.Command(req.Name, req.Args...)
	cmd.Dir = req.Dir
	cmd.Env = BuildScrubbedEnv(req.Allowlist, req.ExtraEnv)
	// Put child in its own process group so timeouts cleanly kill grandchildren (e.g. vitest workers).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitDelay

	stdout, stderr := &capWriter{max: max}, &capWriter{max: max}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("sandbox: start %q: %w", req.Name, err)
	}
	pgid := cmd.Process.Pid
	killGroup := func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }

	// With WaitDelay set, Wait returns at most waitDelay after the main
	// process exits even if left-behind children still hold the pipes.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	timedOut := false
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		killGroup()
		waitErr = <-done
	}
	killGroup() // reap anything the command left running in its group

	res := &RunResult{
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		TimedOut:  timedOut,
		Truncated: stdout.truncated || stderr.truncated,
		Duration:  time.Since(start),
		ExitCode:  cmd.ProcessState.ExitCode(),
	}
	if ctx.Err() != nil {
		res.ExitCode = -1
		if !timedOut {
			return res, fmt.Errorf("sandbox: %q: %w", req.Name, ctx.Err())
		}
		return res, nil
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) && !errors.Is(waitErr, exec.ErrWaitDelay) {
		return res, fmt.Errorf("sandbox: wait %q: %w", req.Name, waitErr)
	}
	return res, nil
}

// capWriter keeps the first max bytes written to it.
type capWriter struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := w.max - w.buf.Len(); room < len(p) {
		w.truncated = true
		if room > 0 {
			w.buf.Write(p[:room])
		}
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

func (w *capWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// BuildScrubbedEnv returns only allowlisted host variables plus explicit safe overrides.
func BuildScrubbedEnv(allowlist, extra []string) []string {
	keys := allowlist
	if len(keys) == 0 {
		keys = DefaultEnvAllowlist
	}
	env := make([]string, 0, len(keys)+len(extra))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env, extra...)
	return env
}
