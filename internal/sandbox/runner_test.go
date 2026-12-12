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
