package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSafeRunnerStripsSecrets(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-super-secret")
	t.Setenv("GITHUB_TOKEN", "ghp_super_secret")

	r := NewSafeRunner()
	res, err := r.Run(context.Background(), RunRequest{
		Name:     "env",
		Timeout:  5 * time.Second,
		ExtraEnv: []string{"CI=true"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d (stderr: %s)", res.ExitCode, res.Stderr)
	}
	if strings.Contains(res.Stdout, "ANTHROPIC_API_KEY") || strings.Contains(res.Stdout, "sk-ant-super-secret") {
		t.Fatalf("secret leaked into sandbox env: %s", res.Stdout)
	}
	if strings.Contains(res.Stdout, "GITHUB_TOKEN") || strings.Contains(res.Stdout, "ghp_super_secret") {
		t.Fatalf("GITHUB_TOKEN leaked into sandbox env: %s", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "CI=true") {
		t.Fatalf("expected CI=true in sandbox env, got: %s", res.Stdout)
	}
}

func TestSafeRunnerTimeoutKillsGroup(t *testing.T) {
	r := NewSafeRunner()
	start := time.Now()
	// The child shell spawns a grandchild that would outlive it and keep stdout open.
	res, err := r.Run(context.Background(), RunRequest{
		Name: "sh", Args: []string{"-c", "sleep 30 & sleep 30"}, Timeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.ExitCode != -1 {
		t.Fatalf("result: %+v", res)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("timeout took %v: process group not killed", d)
	}
}

func TestSafeRunnerReapsLeftoverChildren(t *testing.T) {
	r := NewSafeRunner()
	start := time.Now()
	// The main process exits at once but leaves a background child holding stdout.
	res, err := r.Run(context.Background(), RunRequest{
		Name: "sh", Args: []string{"-c", "echo hi; sleep 30 &"}, Timeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || res.TimedOut || strings.TrimSpace(res.Stdout) != "hi" {
		t.Fatalf("result: %+v", res)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("leftover child kept the run alive for %v", d)
	}
}

func TestSafeRunnerCapsOutputAndReportsExitCode(t *testing.T) {
	r := NewSafeRunner()
	res, err := r.Run(context.Background(), RunRequest{
		Name: "sh", Args: []string{"-c", "yes x | head -c 100000; exit 3"}, MaxOutput: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 1000 || !res.Truncated || res.ExitCode != 3 {
		t.Fatalf("len=%d truncated=%v exit=%d", len(res.Stdout), res.Truncated, res.ExitCode)
	}
}

func TestSafeRunnerCancellationIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	res, err := NewSafeRunner().Run(ctx, RunRequest{Name: "sleep", Args: []string{"30"}})
	if err == nil || res == nil || res.TimedOut {
		t.Fatalf("want cancellation error, got %+v %v", res, err)
	}
}
