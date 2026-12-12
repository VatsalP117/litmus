package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

// APIError is a non-2xx response from a provider.
type APIError struct {
	Provider   string
	StatusCode int
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("llm: %s: HTTP %d: %s", e.Provider, e.StatusCode, e.Body)
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status == 529 || status >= 500
}

// postJSON sends body to url with headers, retrying transient failures with
// backoff (honoring Retry-After), and decodes a 2xx response into out.
func postJSON(ctx context.Context, client *http.Client, provider, url string, headers map[string]string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("llm: %s: encode request: %w", provider, err)
	}
	const maxAttempts = 3
	backoff := 500 * time.Millisecond
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("llm: %s: build request: %w", provider, err)
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("llm: %s: %w", provider, ctx.Err())
			}
			lastErr = fmt.Errorf("llm: %s: send: %w", provider, err)
		} else {
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			resp.Body.Close()
			if readErr != nil {
				lastErr = fmt.Errorf("llm: %s: read response: %w", provider, readErr)
			} else if resp.StatusCode/100 == 2 {
				if err := json.Unmarshal(data, out); err != nil {
					return fmt.Errorf("llm: %s: decode response: %w", provider, err)
				}
				return nil
			} else {
				apiErr := &APIError{Provider: provider, StatusCode: resp.StatusCode, Body: truncateStr(string(data), 2000)}
				if !retryable(resp.StatusCode) {
					return apiErr
				}
				lastErr = apiErr
				if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && ra > 0 {
					backoff = time.Duration(ra) * time.Second
					if backoff > 30*time.Second {
						backoff = 30 * time.Second
					}
				}
			}
		}
		if attempt == maxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("llm: %s: %w", provider, ctx.Err())
		case <-time.After(backoff):
		}
		backoff *= 2
	}
	return lastErr
}

func truncateStr(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
