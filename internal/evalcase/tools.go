package evalcase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vatsalpatel/litmus/internal/sandbox"
)

// toolEnv extends the sandbox allowlist with what npm needs to reach a
// registry through a proxy. API keys and tokens are still never passed.
var toolEnv = append(append([]string(nil), sandbox.DefaultEnvAllowlist...),
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "NPM_CONFIG_USERCONFIG", "NPM_CONFIG_REGISTRY", "npm_config_registry",
	"npm_config_https_proxy", "npm_config_proxy", "npm_config_noproxy")

// installTools installs pinned npm packages into
// <cacheDir>/tools/<hash>/node_modules (once) and returns that directory.
// Install scripts are disabled, so no package code runs during install.
func installTools(ctx context.Context, cacheDir string, specs []string, offline bool) (string, error) {
	sorted := append([]string(nil), specs...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	dir := filepath.Join(cacheDir, "tools", hex.EncodeToString(sum[:8]))
	mods := filepath.Join(dir, "node_modules")
	if st, err := os.Stat(filepath.Join(dir, ".complete")); err == nil && !st.IsDir() {
		return mods, nil
	}
	if offline {
		return "", fmt.Errorf("%w: tools %s are not cached and --offline is set", ErrUnavailable, strings.Join(sorted, " "))
	}
	npm, err := exec.LookPath("npm")
	if err != nil {
		return "", fmt.Errorf("%w: installing tools needs npm on PATH", ErrUnavailable)
	}
	// A unique temp dir per install, so concurrent eval runs sharing the
	// cache do not clobber each other.
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+".tmp-")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "package.json"), []byte(`{"name":"litmus-eval-tools","private":true}`+"\n"), 0o644); err != nil {
		return "", err
	}
	args := append([]string{"install", "--ignore-scripts", "--no-audit", "--no-fund", "--save-exact", "--loglevel=error"}, sorted...)
	res, err := sandbox.NewSafeRunner().Run(ctx, sandbox.RunRequest{
		Dir: tmp, Name: npm, Args: args, Timeout: 10 * time.Minute, Allowlist: toolEnv,
	})
	if err != nil {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("install tools: %w", err)
	}
	if res.ExitCode != 0 {
		_ = os.RemoveAll(tmp)
		return "", fmt.Errorf("%w: npm install %s: exit %d: %s", ErrUnavailable, strings.Join(sorted, " "), res.ExitCode,
			lastLines(res.Stderr, 5))
	}
	if st, err := os.Stat(filepath.Join(dir, ".complete")); err == nil && !st.IsDir() {
		_ = os.RemoveAll(tmp) // another run finished first
		return mods, nil
	}
	_ = os.RemoveAll(dir)
	if err := os.Rename(tmp, dir); err != nil {
		_ = os.RemoveAll(tmp)
		if st, serr := os.Stat(filepath.Join(dir, ".complete")); serr == nil && !st.IsDir() {
			return mods, nil
		}
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, ".complete"), nil, 0o644); err != nil {
		return "", err
	}
	return mods, nil
}

func lastLines(s string, n int) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	return strings.Join(ls, " | ")
}
