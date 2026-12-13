// Package github is a minimal GitHub REST client for Litmus: read pull
// requests, list open PRs, and post one review. Only the core may hold the
// token; it is never passed to target-repo subprocesses.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultAPIURL is used when GITHUB_API_URL is unset.
const DefaultAPIURL = "https://api.github.com"

// Client talks to one repository.
type Client struct {
	BaseURL string
	Token   string
	Owner   string
	Repo    string
	HTTP    *http.Client
}

// ErrNoToken means GITHUB_TOKEN is not set.
var ErrNoToken = errors.New("github: GITHUB_TOKEN is not set")

// NewFromEnv builds a client from the GitHub Actions environment
// (GITHUB_TOKEN, GITHUB_REPOSITORY, GITHUB_API_URL). repoSlug overrides
// GITHUB_REPOSITORY when non-empty.
func NewFromEnv(getenv func(string) string, repoSlug string) (*Client, error) {
	if repoSlug == "" {
		repoSlug = getenv("GITHUB_REPOSITORY")
	}
	owner, repo, ok := strings.Cut(repoSlug, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return nil, fmt.Errorf("github: repository must be owner/name, got %q (set GITHUB_REPOSITORY or --github-repo)", repoSlug)
	}
	base := getenv("GITHUB_API_URL")
	if base == "" {
		base = DefaultAPIURL
	}
	c := &Client{BaseURL: strings.TrimRight(base, "/"), Token: getenv("GITHUB_TOKEN"), Owner: owner, Repo: repo,
		HTTP: &http.Client{Timeout: 60 * time.Second}}
	if c.Token == "" {
		return c, ErrNoToken
	}
	return c, nil
}

// APIError is a non-2xx response.
type APIError struct {
	Method, Path string
	StatusCode   int
	Message      string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github: %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Message)
}

// PR is the subset of a pull request Litmus needs.
type PR struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Draft   bool   `json:"draft"`
	Head    Ref    `json:"head"`
	Base    Ref    `json:"base"`
}

type Ref struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *Repo  `json:"repo,omitempty"`
}

// Repo identifies a repository ("owner/name"); nil for a deleted fork.
type Repo struct {
	FullName string `json:"full_name"`
	CloneURL string `json:"clone_url,omitempty"`
}

// User is a comment author.
type User struct {
	Login string `json:"login"`
	Type  string `json:"type"` // User | Bot | Organization
}

// ReviewComment is an inline comment, either to post or as listed.
type ReviewComment struct {
	ID          int64  `json:"id,omitempty"`
	InReplyToID int64  `json:"in_reply_to_id,omitempty"`
	User        *User  `json:"user,omitempty"`
	Path        string `json:"path"`
	Line        int    `json:"line,omitempty"`
	Side        string `json:"side,omitempty"`
	StartLine   int    `json:"start_line,omitempty"`
	StartSide   string `json:"start_side,omitempty"`
	Body        string `json:"body"`
}

// ReviewRequest creates a submitted review in one call.
type ReviewRequest struct {
	CommitID string          `json:"commit_id,omitempty"`
	Body     string          `json:"body"`
	Event    string          `json:"event"` // always COMMENT: Litmus never approves or blocks
	Comments []ReviewComment `json:"comments,omitempty"`
}

// Review is a listed review.
type Review struct {
	ID   int64  `json:"id"`
	Body string `json:"body"`
}

// GetPR fetches one pull request.
func (c *Client) GetPR(ctx context.Context, number int) (*PR, error) {
	var pr PR
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", c.Owner, c.Repo, number), nil, &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

// ListOpenPRs lists up to limit open PRs into base, most recently updated first.
func (c *Client) ListOpenPRs(ctx context.Context, base string, limit int) ([]PR, error) {
	q := url.Values{"state": {"open"}, "sort": {"updated"}, "direction": {"desc"}}
	if base != "" {
		q.Set("base", base)
	}
	var out []PR
	err := c.paginate(ctx, fmt.Sprintf("/repos/%s/%s/pulls", c.Owner, c.Repo), q, limit, func(raw json.RawMessage) (int, error) {
		var page []PR
		if err := json.Unmarshal(raw, &page); err != nil {
			return 0, err
		}
		out = append(out, page...)
		return len(page), nil
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, err
}

// PRFiles lists up to limit paths changed by a PR (repo-root relative).
func (c *Client) PRFiles(ctx context.Context, number, limit int) ([]string, error) {
	var out []string
	err := c.paginate(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/files", c.Owner, c.Repo, number), url.Values{}, limit,
		func(raw json.RawMessage) (int, error) {
			var page []struct {
				Filename         string `json:"filename"`
				PreviousFilename string `json:"previous_filename"`
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				return 0, err
			}
			for _, f := range page {
				out = append(out, f.Filename)
				if f.PreviousFilename != "" {
					out = append(out, f.PreviousFilename)
				}
			}
			return len(page), nil
		})
	return out, err
}

// ListReviewComments lists inline review comments on a PR (up to limit).
func (c *Client) ListReviewComments(ctx context.Context, number, limit int) ([]ReviewComment, error) {
	var out []ReviewComment
	err := c.paginate(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/comments", c.Owner, c.Repo, number), url.Values{}, limit,
		func(raw json.RawMessage) (int, error) {
			var page []ReviewComment
			if err := json.Unmarshal(raw, &page); err != nil {
				return 0, err
			}
			out = append(out, page...)
			return len(page), nil
		})
	return out, err
}

// ListReviews lists reviews on a PR (up to limit).
func (c *Client) ListReviews(ctx context.Context, number, limit int) ([]Review, error) {
	var out []Review
	err := c.paginate(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", c.Owner, c.Repo, number), url.Values{}, limit,
		func(raw json.RawMessage) (int, error) {
			var page []Review
			if err := json.Unmarshal(raw, &page); err != nil {
				return 0, err
			}
			out = append(out, page...)
			return len(page), nil
		})
	return out, err
}

// CreateReview submits a review with inline comments.
func (c *Client) CreateReview(ctx context.Context, number int, req ReviewRequest) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", c.Owner, c.Repo, number), req, nil)
}

// GetReviewComment fetches one inline review comment.
func (c *Client) GetReviewComment(ctx context.Context, id int64) (*ReviewComment, error) {
	var rc ReviewComment
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/comments/%d", c.Owner, c.Repo, id), nil, &rc); err != nil {
		return nil, err
	}
	return &rc, nil
}

// ReplyToReviewComment answers in the thread of inline comment id.
func (c *Client) ReplyToReviewComment(ctx context.Context, number int, id int64, body string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/comments/%d/replies", c.Owner, c.Repo, number, id),
		map[string]string{"body": body}, nil)
}

// CreateIssueComment posts a top-level comment on a PR (or issue).
func (c *Client) CreateIssueComment(ctx context.Context, number int, body string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", c.Owner, c.Repo, number),
		map[string]string{"body": body}, nil)
}

// CommentKind says which API a comment ID belongs to.
type CommentKind string

const (
	KindIssue  CommentKind = "issue"  // top-level PR conversation
	KindReview CommentKind = "review" // inline, on the diff
)

// AddReaction reacts to a comment (content: "eyes", "+1", "confused", ...).
func (c *Client) AddReaction(ctx context.Context, kind CommentKind, id int64, content string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/comments/%d/reactions", c.Owner, c.Repo, id)
	if kind == KindReview {
		path = fmt.Sprintf("/repos/%s/%s/pulls/comments/%d/reactions", c.Owner, c.Repo, id)
	}
	return c.do(ctx, http.MethodPost, path, map[string]string{"content": content}, nil)
}

// paginate walks ?page=N&per_page=100 until a short page or limit items.
func (c *Client) paginate(ctx context.Context, path string, q url.Values, limit int, add func(json.RawMessage) (int, error)) error {
	if limit <= 0 {
		limit = 100
	}
	got := 0
	for page := 1; got < limit; page++ {
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		var raw json.RawMessage
		if err := c.do(ctx, http.MethodGet, path+"?"+q.Encode(), nil, &raw); err != nil {
			return err
		}
		n, err := add(raw)
		if err != nil {
			return fmt.Errorf("github: decode %s: %w", path, err)
		}
		got += n
		if n < 100 {
			return nil
		}
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("github: encode %s: %w", path, err)
		}
	}
	// Only reads are retried: a POST that failed with a 5xx may still have
	// been applied, and a duplicate review is worse than a missing one.
	attempts := 3
	if method != http.MethodGet {
		attempts = 1
	}
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return fmt.Errorf("github: %s %s: %w", method, path, err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "litmus-review")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil || attempt == attempts {
				return fmt.Errorf("github: %s %s: %w", method, path, err)
			}
		} else {
			data, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			resp.Body.Close()
			switch {
			case rerr != nil:
				return fmt.Errorf("github: %s %s: read: %w", method, path, rerr)
			case resp.StatusCode/100 == 2:
				if out == nil || len(bytes.TrimSpace(data)) == 0 {
					return nil
				}
				if err := json.Unmarshal(data, out); err != nil {
					return fmt.Errorf("github: %s %s: decode: %w", method, path, err)
				}
				return nil
			case resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests || attempt == attempts:
				var e struct {
					Message string `json:"message"`
					Errors  []any  `json:"errors"`
				}
				msg := strings.TrimSpace(string(data))
				if json.Unmarshal(data, &e) == nil && e.Message != "" {
					msg = e.Message
					if len(e.Errors) > 0 {
						b, _ := json.Marshal(e.Errors)
						msg += " " + string(b)
					}
				}
				return &APIError{Method: method, Path: path, StatusCode: resp.StatusCode, Message: msg}
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("github: %s %s: %w", method, path, ctx.Err())
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}
