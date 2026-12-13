package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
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
