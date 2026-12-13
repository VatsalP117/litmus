package lang

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake plugin when LITMUS_FAKE_PLUGIN is set.
func TestMain(m *testing.M) {
	if mode := os.Getenv("LITMUS_FAKE_PLUGIN"); mode != "" {
		runFakePlugin(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runFakePlugin(mode string) {
	sc := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	fmt.Fprintln(os.Stderr, "fake plugin debug log")
	for sc.Scan() {
		var req WireRequest
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			_ = out.Encode(WireResponse{OK: false, Error: "bad json"})
			continue
		}
		switch {
		case mode == "hang" && req.Method != "capabilities":
			// Never answer. (A bare `select {}` would trip the runtime deadlock
			// detector and exit the fake plugin, racing the caller's timeout.)
			time.Sleep(time.Hour)
		case req.Method == "capabilities":
			_ = out.Encode(WireResponse{ID: req.ID, OK: true, Result: map[string]any{
				"name": "fake", "capabilities": []string{"detect", "symbols", "symbols"}}})
		case req.Method == "detect":
			// Emit a stale frame first; the bridge must skip it.
			_ = out.Encode(WireResponse{ID: "stale", OK: true})
			_ = out.Encode(WireResponse{ID: req.ID, OK: true, Result: ProjectInfo{Language: "fake", HasTypecheck: true}})
		case req.Method == "symbols":
			_ = out.Encode(WireResponse{ID: req.ID, OK: false, Error: "boom"})
		default:
			_ = out.Encode(WireResponse{ID: req.ID, OK: false, Error: "unsupported"})
		}
	}
}

func TestStdioAdapterHandshakeAndCalls(t *testing.T) {
	p := startFakeWithEnv(t, "ok")
	ctx := context.Background()
	a, err := NewStdioAdapter(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name() != "fake" || len(a.Capabilities()) != 2 {
		t.Fatalf("handshake: %s %v", a.Name(), a.Capabilities())
	}
	info, err := a.Detect(ctx, "/repo")
	if err != nil || info.Language != "fake" || !info.HasTypecheck {
		t.Fatalf("detect: %+v %v", info, err)
	}
	if _, err := a.Symbols(ctx, SymbolsRequest{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("symbols: want plugin error, got %v", err)
	}
	if _, err := a.Typecheck(ctx, "/wt"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("typecheck: want ErrUnsupported, got %v", err)
	}
}

func TestStdioCallTimeoutKillsPlugin(t *testing.T) {
	p := startFakeWithEnv(t, "hang")
	a, err := NewStdioAdapter(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := a.Detect(ctx, "/repo"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline exceeded, got %v", err)
	}
	select {
	case <-p.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("plugin process group was not killed")
	}
}

// startFakeWithEnv launches the fake plugin through `env` so the mode variable
// survives the bridge's env scrubbing (which is itself under test elsewhere).
func startFakeWithEnv(t *testing.T, mode string) *StdioPlugin {
	t.Helper()
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Skip("env not available")
	}
	p, err := StartPlugin(PluginSpec{Command: []string{envBin, "LITMUS_FAKE_PLUGIN=" + mode, os.Args[0]}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestStartPluginScrubsSecrets(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-should-not-leak")
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Skip("env not available")
	}
	var stderr strings.Builder
	// `env` with no args prints its environment to stdout, which the bridge reads as frames.
	p, err := StartPlugin(PluginSpec{Command: []string{envBin}, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for f := range p.frames {
		if strings.Contains(string(f.line), "sk-ant-should-not-leak") {
			t.Fatal("secret leaked into plugin env")
		}
	}
}

func TestRealTSPlugin(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "..", "plugins", "lang-ts", "dist", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skip("plugins/lang-ts not built")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	p, err := StartPlugin(PluginSpec{Command: []string{node, script}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a, err := NewStdioAdapter(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	trap, _ := filepath.Abs(filepath.Join("..", "..", "evals", "traps", "missing-auth"))
	res, err := a.Symbols(ctx, SymbolsRequest{RepoRoot: trap, ChangedFiles: []string{"src/routes/refund.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Symbols) != 1 || res.Symbols[0].Name != "handleRefund" || !res.Symbols[0].Exported {
		t.Fatalf("symbols: %+v", res.Symbols)
	}
}
