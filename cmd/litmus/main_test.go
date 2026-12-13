package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPRFromEvent(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tests := []struct {
		path string
		want int
		ok   bool
	}{
		{write("pr.json", `{"action":"opened","number":12,"pull_request":{"number":12}}`), 12, true},
		{write("comment.json", `{"number":34}`), 34, true},
		{write("push.json", `{"ref":"refs/heads/main"}`), 0, false},
		{write("bad.json", `{`), 0, false},
		{"", 0, false},
	}
	for _, tt := range tests {
		got, err := prFromEvent(tt.path)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("%s: got %d, %v", tt.path, got, err)
		}
	}
}

func TestSplitList(t *testing.T) {
	got := splitList(" a, ,b ,")
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got %q", got)
	}
}
