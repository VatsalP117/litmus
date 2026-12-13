package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
	"github.com/vatsalpatel/litmus/internal/evalcase"
	"github.com/vatsalpatel/litmus/internal/publisher"
)

// fakeGitHub serves the endpoints `litmus fix` uses and records what it posts.
type fakeGitHub struct {
	mu        sync.Mutex
	pr        map[string]any
	parent    string // body of review comment 100
	replies   []string
	comments  []string
	reactions []string
}

func (g *fakeGitHub) server(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		var in struct {
			Body    string `json:"body"`
			Content string `json:"content"`
		}
		_ = json.Unmarshal(body, &in)
		p := r.URL.Path
		switch {
		case r.Method == "GET" && p == "/repos/o/r/pulls/7":
			_ = json.NewEncoder(w).Encode(g.pr)
		case r.Method == "GET" && p == "/repos/o/r/pulls":
			_, _ = w.Write([]byte("[]"))
		case r.Method == "GET" && p == "/repos/o/r/pulls/comments/100":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 100, "body": g.parent, "path": "src/api/posts.ts"})
		case r.Method == "POST" && p == "/repos/o/r/pulls/7/comments/101/replies":
			g.replies = append(g.replies, in.Body)
			w.WriteHeader(http.StatusCreated)
		case r.Method == "POST" && p == "/repos/o/r/issues/7/comments":
			g.comments = append(g.comments, in.Body)
			w.WriteHeader(http.StatusCreated)
		case r.Method == "POST" && strings.HasSuffix(p, "/reactions"):
			g.reactions = append(g.reactions, p+":"+in.Content)
			w.WriteHeader(http.StatusCreated)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func writeEvent(t *testing.T, ev map[string]any) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "event.json")
	data, _ := json.Marshal(ev)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func reviewCommentEvent(body, association, userType string) map[string]any {
	return map[string]any{
		"action":       "created",
		"pull_request": map[string]any{"number": 7},
		"comment": map[string]any{"id": 101, "body": body, "in_reply_to_id": 100, "author_association": association,
			"user": map[string]any{"login": "dev", "type": userType}},
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestPhase5OracleFix: a maintainer replies "@litmus fix" under the
// PROVEN unknown-option finding; Litmus re-reviews the PR head, applies the
// finding's suggestion in a worktree, verifies it (typecheck, tests, the
// analyzer no longer reproduces it), pushes it to the PR branch and answers
// in the thread.
func TestPhase5OracleFix(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	if _, err := os.Stat(filepath.Join("..", "..", "plugins", "lang-ts", "dist", "index.js")); err != nil {
		t.Skip("plugins/lang-ts not built")
	}
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	c, err := evalcase.LoadCase(filepath.Join(root, "evals", "traps", "ai-slop-client"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := evalcase.Materialize(context.Background(), c, filepath.Join(t.TempDir(), "repo"), evalcase.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// A bare "GitHub" remote holding the PR branch and refs/pull/7/head.
	bare := filepath.Join(t.TempDir(), "remote.git")
	gitIn(t, r.Dir, "init", "-q", "--bare", bare)
	gitIn(t, r.Dir, "remote", "add", "origin", bare)
	gitIn(t, r.Dir, "push", "-q", "origin", "main", "pr", "pr:refs/pull/7/head")

	finding := core.Finding{ID: "aislop:unknown_api:src/api/posts.ts:timout@3"}
	fp := publisher.Fingerprint(finding)
	gh := &fakeGitHub{
		parent: "**PROVEN · high** · `aislop` — `timout` is not declared…\n\n<!-- litmus:finding " + fp + " -->",
		pr: map[string]any{"number": 7, "state": "open",
			"head": map[string]any{"ref": "pr", "sha": r.HeadSHA, "repo": map[string]any{"full_name": "o/r"}},
			"base": map[string]any{"ref": "main", "sha": r.BaseSHA, "repo": map[string]any{"full_name": "o/r"}}},
	}
	srv := gh.server(t)
	defer srv.Close()
	env := map[string]string{"GITHUB_TOKEN": "t0ken", "GITHUB_REPOSITORY": "o/r", "GITHUB_API_URL": srv.URL}
	event := writeEvent(t, reviewCommentEvent("@litmus fix", "MEMBER", "User"))

	var stdout, stderr bytes.Buffer
	code := fixMain([]string{"--repo", r.Dir, "--event", event, "--push", "--no-llm"}, &stdout, &stderr,
		func(k string) string { return env[k] })
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr.String())
	}
	if len(gh.replies) != 1 {
		t.Fatalf("replies = %q\nstderr:\n%s", gh.replies, stderr.String())
	}
	reply := gh.replies[0]
	for _, want := range []string{"Litmus fix · verified", fp, "✅ **typecheck**", "✅ **tests**", "✅ **re-check**",
		"no longer reports it", "Pushed as ", "<!-- litmus:fix-reply 101 -->"} {
		if !strings.Contains(reply, want) {
			t.Errorf("reply lacks %q:\n%s", want, reply)
		}
	}
	if len(gh.reactions) != 1 || gh.reactions[0] != "/repos/o/r/pulls/comments/101/reactions:eyes" {
		t.Errorf("reactions = %q", gh.reactions)
	}
	// The PR branch advanced by exactly the fix commit.
	tip := gitIn(t, bare, "rev-parse", "refs/heads/pr")
	if parent := gitIn(t, bare, "rev-parse", tip+"^"); parent != r.HeadSHA {
		t.Errorf("pushed commit's parent = %s, want head %s", parent, r.HeadSHA)
	}
	if !strings.Contains(reply, tip) {
		t.Errorf("reply does not name the pushed commit %s", tip)
	}
	src := gitIn(t, bare, "show", tip+":src/api/posts.ts")
	if !strings.Contains(src, "timeout: 5_000") || strings.Contains(src, "timout") {
		t.Errorf("pushed file:\n%s", src)
	}
	if strings.Contains(stderr.String(), "t0ken") {
		t.Error("token leaked into logs")
	}
}

func TestFixGatekeeping(t *testing.T) {
	tests := []struct {
		name, body, association, userType string
		wantReply                         string // "" means no reply at all
	}{
		{"not a command", "looks good to me", "MEMBER", "User", ""},
		{"bots are ignored", "@litmus fix", "MEMBER", "Bot", ""},
		{"outsiders are refused", "@litmus fix", "NONE", "User", "only repository owners, members and collaborators"},
		{"first-time contributor refused", "@Litmus Fix please", "FIRST_TIME_CONTRIBUTOR", "User", "only repository owners"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gh := &fakeGitHub{}
			srv := gh.server(t)
			defer srv.Close()
			env := map[string]string{"GITHUB_TOKEN": "t", "GITHUB_REPOSITORY": "o/r", "GITHUB_API_URL": srv.URL}
			var stdout, stderr bytes.Buffer
			code := fixMain([]string{"--event", writeEvent(t, reviewCommentEvent(tc.body, tc.association, tc.userType))},
				&stdout, &stderr, func(k string) string { return env[k] })
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			switch {
			case tc.wantReply == "" && len(gh.replies) > 0:
				t.Errorf("unexpected reply %q", gh.replies)
			case tc.wantReply != "" && (len(gh.replies) != 1 || !strings.Contains(gh.replies[0], tc.wantReply)):
				t.Errorf("replies = %q", gh.replies)
			}
		})
	}
}

func TestReadFixEvent(t *testing.T) {
	issue := writeEvent(t, map[string]any{"action": "created",
		"issue":   map[string]any{"number": 3, "pull_request": map[string]any{"url": "x"}},
		"comment": map[string]any{"id": 9, "body": "@litmus fix 0123456789abcdef", "author_association": "OWNER"}})
	r, err := readFixEvent(issue)
	if err != nil || r == nil || r.PR != 3 || r.Kind != "issue" || r.CommentID != 9 {
		t.Fatalf("issue comment: %+v %v", r, err)
	}
	if m := fixCommand.FindStringSubmatch(r.Body); m == nil || m[1] != "0123456789abcdef" {
		t.Errorf("fingerprint not parsed: %q", m)
	}
	plain := writeEvent(t, map[string]any{"action": "created", "issue": map[string]any{"number": 3},
		"comment": map[string]any{"id": 9, "body": "@litmus fix"}})
	if r, err := readFixEvent(plain); err != nil || r != nil {
		t.Errorf("plain issue comment: %+v %v", r, err)
	}
	edited := writeEvent(t, map[string]any{"action": "edited", "pull_request": map[string]any{"number": 1},
		"comment": map[string]any{"id": 9, "body": "@litmus fix"}})
	if r, _ := readFixEvent(edited); r != nil {
		t.Errorf("edited comment should be ignored: %+v", r)
	}
	if m := fixCommand.FindStringSubmatch("please @litmus fix"); m != nil {
		t.Errorf("command must start a line: %q", m)
	}
}
