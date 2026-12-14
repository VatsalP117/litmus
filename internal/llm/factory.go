package llm

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/vatsalpatel/litmus/internal/config"
)

// ErrNoCredentials means no API key was found for the configured provider.
var ErrNoCredentials = errors.New("llm: no API key configured")

// FromConfig builds the configured provider. getenv is injected for tests.
// Keys are read only from the environment, never from .litmus.yaml.
func FromConfig(c config.LLMConfig, getenv func(string) string) (Provider, error) {
	models := Models{Fast: c.FastModel, Strong: c.StrongModel}
	headers, err := requestHeaders(c)
	if err != nil {
		return nil, err
	}
	switch c.DefaultProvider {
	case "anthropic":
		env := c.APIKeyEnv
		if env == "" {
			env = "ANTHROPIC_API_KEY"
		}
		key := getenv(env)
		if key == "" {
			return nil, fmt.Errorf("%w: set %s", ErrNoCredentials, env)
		}
		a := NewAnthropic(key, c.BaseURL, models)
		a.Headers = headers
		return a, nil
	case "openai_compat":
		env := c.APIKeyEnv
		if env == "" {
			env = "OPENAI_API_KEY"
		}
		key := getenv(env)
		if key == "" && !isLocal(c.BaseURL) {
			return nil, fmt.Errorf("%w: set %s", ErrNoCredentials, env)
		}
		o := NewOpenAICompat(key, c.BaseURL, models)
		o.Headers = headers
		return o, nil
	default:
		return nil, fmt.Errorf("llm: unknown provider %q", c.DefaultProvider)
	}
}

// isLocal reports whether baseURL points at a loopback host (e.g. Ollama),
// which commonly needs no API key.
func isLocal(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	if u.Hostname() == "localhost" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

// OpenCodeSessionHeader is required by the OpenCode Go/Zen gateway to route
// requests; any stable per-run identifier is accepted.
const OpenCodeSessionHeader = "x-opencode-session"

// reservedHeaders carry credentials or protocol versions the providers set
// themselves; llm.headers may not override them (keys never live in YAML).
var reservedHeaders = map[string]bool{
	"Authorization": true, "X-Api-Key": true, "Anthropic-Version": true,
	"Content-Type": true, "Cookie": true, "Proxy-Authorization": true,
}

// requestHeaders returns llm.headers with canonicalized names, adding a random
// per-run OpenCode session ID when base_url points at opencode.ai and none was
// configured.
func requestHeaders(c config.LLMConfig) (map[string]string, error) {
	out := make(map[string]string, len(c.Headers)+1)
	for k, v := range c.Headers {
		ck := http.CanonicalHeaderKey(strings.TrimSpace(k))
		if ck == "" || reservedHeaders[ck] {
			return nil, fmt.Errorf("llm: headers: %q may not be set in config", k)
		}
		out[ck] = v
	}
	sess := http.CanonicalHeaderKey(OpenCodeSessionHeader)
	if _, ok := out[sess]; !ok && isOpenCode(c.BaseURL) {
		out[sess] = "litmus-" + randomHex(8)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func isOpenCode(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "opencode.ai" || strings.HasSuffix(h, ".opencode.ai")
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error on supported platforms
	return hex.EncodeToString(b)
}
