package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

type RunRequest struct {
	Dir       string
	Name      string
	Args      []string
	Timeout   time.Duration
	ExtraEnv  []string // Explicit safe overrides, e.g. "CI=true", "NODE_ENV=test"
	Allowlist []string // Defaults to DefaultEnvAllowlist when empty
}

type RunResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
	TimedOut bool
	Duration time.Duration
}

// Runner executes target-repo commands with env scrubbing and process-group timeouts.
type Runner interface {
	Run(ctx context.Context, req RunRequest) (*RunResult, error)
}

type SafeRunner struct{}

func NewSafeRunner() *SafeRunner {
	return &SafeRunner{}
}

func (r *SafeRunner) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	cmd := exec.Command(req.Name, req.Args...)
	cmd.Dir = req.Dir
	cmd.Env = BuildScrubbedEnv(req.Allowlist, req.ExtraEnv)
	// Put child in its own process group so timeouts cleanly kill grandchildren (e.g. vitest workers).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("sandbox: start %q: %w", req.Name, err)
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		waitErr = <-done
	}

	res := &RunResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		TimedOut: timedOut,
		Duration: time.Since(start),
	}

	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		if timedOut {
			res.ExitCode = -1
			return res, nil
		}
		return res, fmt.Errorf("sandbox: wait %q: %w", req.Name, waitErr)
	}

	return res, nil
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
