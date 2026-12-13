package llm

import (
	"errors"
	"fmt"
	"net"
	"net/url"

	"github.com/vatsalpatel/litmus/internal/config"
)

// ErrNoCredentials means no API key was found for the configured provider.
var ErrNoCredentials = errors.New("llm: no API key configured")

// FromConfig builds the configured provider. getenv is injected for tests.
// Keys are read only from the environment, never from .litmus.yaml.
func FromConfig(c config.LLMConfig, getenv func(string) string) (Provider, error) {
	models := Models{Fast: c.FastModel, Strong: c.StrongModel}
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
		return NewAnthropic(key, c.BaseURL, models), nil
	case "openai_compat":
		env := c.APIKeyEnv
		if env == "" {
			env = "OPENAI_API_KEY"
		}
		key := getenv(env)
		if key == "" && !isLocal(c.BaseURL) {
			return nil, fmt.Errorf("%w: set %s", ErrNoCredentials, env)
		}
		return NewOpenAICompat(key, c.BaseURL, models), nil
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
