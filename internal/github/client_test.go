package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNewFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	c, err := NewFromEnv(env(map[string]string{"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "x"}), "")
	if err != nil || c.Owner != "o" || c.Repo != "r" || c.BaseURL != DefaultAPIURL {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = NewFromEnv(env(map[string]string{"GITHUB_API_URL": "https://ghe/api/v3/"}), "a/b")
	if !errors.Is(err, ErrNoToken) || c.BaseURL != "https://ghe/api/v3" || c.Owner != "a" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{"", "noslash", "a/b/c", "/b"} {
		if _, err := NewFromEnv(env(nil), bad); err == nil || errors.Is(err, ErrNoToken) {
			t.Errorf("slug %q accepted", bad)
		}
	}
}

func TestPaginationAndRetries(t *testing.T) {
	var gets, posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if gets.Add(1) == 1 { // first GET fails transiently
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Query().Get("base") != "main" || r.URL.Query().Get("state") != "open" {
			t.Errorf("query: %s", r.URL.RawQuery)
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		n := 100
		if page == 2 {
			n = 2
		}
		_, _ = io.WriteString(w, "[")
		for i := 0; i < n; i++ {
			if i > 0 {
				_, _ = io.WriteString(w, ",")
			}
			fmt.Fprintf(w, `{"number":%d,"head":{"sha":"s"}}`, (page-1)*100+i+1)
		}
		_, _ = io.WriteString(w, "]")
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Owner: "o", Repo: "r", HTTP: srv.Client()}
	prs, err := c.ListOpenPRs(context.Background(), "main", 500)
	if err != nil || len(prs) != 102 || prs[101].Number != 102 {
		t.Fatalf("got %d PRs, err %v", len(prs), err)
	}
	prs, err = c.ListOpenPRs(context.Background(), "main", 3)
	if err != nil || len(prs) != 3 {
		t.Fatalf("limit: %d %v", len(prs), err)
	}
	err = c.CreateReview(context.Background(), 1, ReviewRequest{Event: "COMMENT"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadGateway || posts.Load() != 1 {
		t.Fatalf("POST must not be retried: err=%v posts=%d", err, posts.Load())
	}
}

func TestRelativeTo(t *testing.T) {
	got := relativeTo([]string{"web/a.ts", "web/sub/b.ts", "api/c.ts", "webx/d.ts"}, "web/")
	if want := []string{"a.ts", "sub/b.ts"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestCommentEndpoints(t *testing.T) {
	type call struct{ method, path, body string }
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, call{r.Method, r.URL.Path, string(b)})
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"id":5,"in_reply_to_id":4,"body":"b","path":"a.ts","user":{"login":"l","type":"Bot"}}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Token: "t", Owner: "o", Repo: "r", HTTP: srv.Client()}
	ctx := context.Background()
	rc, err := c.GetReviewComment(ctx, 5)
	if err != nil || rc.ID != 5 || rc.InReplyToID != 4 || rc.User == nil || rc.User.Type != "Bot" {
		t.Fatalf("%+v %v", rc, err)
	}
	if err := c.ReplyToReviewComment(ctx, 7, 5, "hi"); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateIssueComment(ctx, 7, "yo"); err != nil {
		t.Fatal(err)
	}
	if err := c.AddReaction(ctx, KindReview, 5, "eyes"); err != nil {
		t.Fatal(err)
	}
	if err := c.AddReaction(ctx, KindIssue, 6, "+1"); err != nil {
		t.Fatal(err)
	}
	want := []call{
		{"GET", "/repos/o/r/pulls/comments/5", ""},
		{"POST", "/repos/o/r/pulls/7/comments/5/replies", `{"body":"hi"}`},
		{"POST", "/repos/o/r/issues/7/comments", `{"body":"yo"}`},
		{"POST", "/repos/o/r/pulls/comments/5/reactions", `{"content":"eyes"}`},
		{"POST", "/repos/o/r/issues/comments/6/reactions", `{"content":"+1"}`},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls = %+v", calls)
	}
	// Posting a review must not send the new read-only fields.
	data, _ := json.Marshal(ReviewComment{Path: "a.ts", Line: 1, Body: "x"})
	if strings.Contains(string(data), `"id"`) || strings.Contains(string(data), `"user"`) {
		t.Errorf("review comment payload carries read-only fields: %s", data)
	}
}
