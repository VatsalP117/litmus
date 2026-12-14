package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
		check   func(t *testing.T, c Config)
	}{
		{
			name: "empty file keeps defaults",
			yaml: "",
			check: func(t *testing.T, c Config) {
				if !reflect.DeepEqual(c, Default()) {
					t.Fatalf("expected defaults, got %+v", c)
				}
			},
		},
		{
			name: "llm headers parse",
			yaml: "llm:\n  headers:\n    x-opencode-session: abc\n",
			check: func(t *testing.T, c Config) {
				if c.LLM.Headers["x-opencode-session"] != "abc" {
					t.Fatalf("headers = %v", c.LLM.Headers)
				}
			},
		},
		{
			name: "partial override keeps other defaults",
			yaml: "analyzers:\n  invariants:\n    min_support: 7\nllm:\n  max_cost_usd: 0.5\n",
			check: func(t *testing.T, c Config) {
				if c.Analyzers.Invariants.MinSupport != 7 {
					t.Errorf("min_support = %d, want 7", c.Analyzers.Invariants.MinSupport)
				}
				if c.Analyzers.Invariants.MinConfidence != 0.85 {
					t.Errorf("min_confidence = %v, want default 0.85", c.Analyzers.Invariants.MinConfidence)
				}
				if !c.Analyzers.Invariants.Enabled {
					t.Errorf("invariants should stay enabled")
				}
				if c.LLM.MaxCostUSD != 0.5 || c.LLM.StrongModel != "claude-sonnet-4-6" {
					t.Errorf("llm = %+v", c.LLM)
				}
			},
		},
		{
			name: "explicit disable",
			yaml: "analyzers:\n  invariants:\n    enabled: false\n",
			check: func(t *testing.T, c Config) {
				if c.Analyzers.Invariants.Enabled {
					t.Fatal("expected invariants disabled")
				}
			},
		},
		{name: "unknown key rejected", yaml: "analyzers:\n  invariants:\n    min_suport: 3\n", wantErr: "min_suport"},
		{name: "bad provider", yaml: "llm:\n  default_provider: gpt\n", wantErr: "default_provider"},
		{name: "bad confidence", yaml: "analyzers:\n  invariants:\n    min_confidence: 1.5\n", wantErr: "min_confidence"},
		{name: "bad openpr timeout", yaml: "analyzers:\n  openpr:\n    timeout_sec: 0\n", wantErr: "openpr"},
		{name: "negative open PRs", yaml: "analyzers:\n  openpr:\n    max_open_prs: -1\n", wantErr: "max_open_prs"},
		{name: "bad mutation timeout", yaml: "analyzers:\n  mutation:\n    timeout_sec: 0\n", wantErr: "analyzers.mutation"},
		{name: "bad fuzz inputs", yaml: "analyzers:\n  difffuzz:\n    inputs_per_fn: 0\n", wantErr: "analyzers.difffuzz"},
		{name: "negative budget", yaml: "llm:\n  max_cost_usd: -1\n", wantErr: "max_cost_usd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := Parse(strings.NewReader(tt.yaml))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tt.check(t, c)
		})
	}
}

func TestLoadForRepo(t *testing.T) {
	dir := t.TempDir()
	c, path, err := LoadForRepo(dir)
	if err != nil || path != "" || !reflect.DeepEqual(c, Default()) {
		t.Fatalf("missing file: got %+v %q %v", c, path, err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("review:\n  max_comments: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, path, err = LoadForRepo(dir)
	if err != nil || path == "" || c.Review.MaxComments != 2 {
		t.Fatalf("present file: got %+v %q %v", c, path, err)
	}
}

func TestRepoExampleConfigLoads(t *testing.T) {
	if _, err := Load(filepath.Join("..", "..", FileName)); err != nil {
		t.Fatalf("repo .litmus.yaml must load: %v", err)
	}
}
