package git

import (
	"strings"
	"testing"
)

// A two-hunk diff with a deletion, a trailing "\ No newline" marker, a new
// file and a deleted file. Positions below were counted by hand following
// GitHub's documented rule (line after the first @@ is position 1; later @@
// headers count as lines).
const linemapDiff = `diff --git a/src/a.ts b/src/a.ts
index 1111111..2222222 100644
--- a/src/a.ts
+++ b/src/a.ts
@@ -1,4 +1,5 @@
 import x from "x";
-const a = 1;
+const a = 2;
+const b = 3;
 export function f() {
   return a;
@@ -20,3 +21,4 @@ export function g() {
 function h() {
-  return 1;
+  return 2;
+}
 }
\ No newline at end of file
diff --git a/src/new.ts b/src/new.ts
new file mode 100644
--- /dev/null
+++ b/src/new.ts
@@ -0,0 +1,2 @@
+export const n = 1;
+export const m = 2;
diff --git a/src/gone.ts b/src/gone.ts
deleted file mode 100644
--- a/src/gone.ts
+++ /dev/null
@@ -1 +0,0 @@
-export const gone = 1;
`

func parseLinemapDiff(t *testing.T) *LineMap {
	t.Helper()
	diffs, err := ParseUnified(strings.NewReader(linemapDiff))
	if err != nil {
		t.Fatal(err)
	}
	return NewLineMap(diffs)
}

func TestLineMapPositionsMatchGitHub(t *testing.T) {
	m := parseLinemapDiff(t)
	tests := []struct {
		path    string
		line    int
		pos     int
		ok      bool
		added   bool
		comment string
	}{
		{"src/a.ts", 1, 1, true, false, "context, first line under @@"},
		{"src/a.ts", 2, 3, true, true, "added after a deletion (pos 2 is the '-' line)"},
		{"src/a.ts", 3, 4, true, true, "added"},
		{"src/a.ts", 4, 5, true, false, "context"},
		{"src/a.ts", 5, 6, true, false, "last line of hunk 1"},
		{"src/a.ts", 6, 0, false, false, "between hunks: not in diff"},
		{"src/a.ts", 20, 0, false, false, "just before hunk 2"},
		{"src/a.ts", 21, 8, true, false, "hunk 2 header is position 7"},
		{"src/a.ts", 22, 10, true, true, "added after deletion at 9"},
		{"src/a.ts", 23, 11, true, true, "added"},
		{"src/a.ts", 24, 12, true, false, "context before the no-newline marker"},
		{"src/a.ts", 25, 0, false, false, "past the end"},
		{"src/new.ts", 1, 1, true, true, "new file"},
		{"src/new.ts", 2, 2, true, true, "new file"},
		{"src/gone.ts", 1, 0, false, false, "deleted file has no RIGHT side"},
		{"src/missing.ts", 1, 0, false, false, "file not in diff"},
	}
	for _, tt := range tests {
		pos, ok := m.Position(tt.path, tt.line)
		if ok != tt.ok || pos != tt.pos {
			t.Errorf("%s:%d (%s): position = %d,%v; want %d,%v", tt.path, tt.line, tt.comment, pos, ok, tt.pos, tt.ok)
		}
		if got := m.Commentable(tt.path, tt.line); got != tt.ok {
			t.Errorf("%s:%d: commentable = %v", tt.path, tt.line, got)
		}
		if got := m.Added(tt.path, tt.line); got != tt.added {
			t.Errorf("%s:%d: added = %v", tt.path, tt.line, got)
		}
	}
}

func TestLineMapAnchor(t *testing.T) {
	m := parseLinemapDiff(t)
	tests := []struct {
		name       string
		path       string
		start, end int
		want       Anchor
		ok         bool
	}{
		{"exact range in one hunk", "src/a.ts", 2, 3, Anchor{"src/a.ts", 2, 3, true}, true},
		{"single line", "src/a.ts", 4, 4, Anchor{"src/a.ts", 4, 4, true}, true},
		{"end before start is a single line", "src/a.ts", 4, 0, Anchor{"src/a.ts", 4, 4, true}, true},
		{"clipped to hunk end", "src/a.ts", 3, 10, Anchor{"src/a.ts", 3, 5, false}, true},
		{"spans two hunks: hunk of first added line wins", "src/a.ts", 4, 23, Anchor{"src/a.ts", 21, 23, false}, true},
		{"range starts before hunk 2", "src/a.ts", 10, 30, Anchor{"src/a.ts", 21, 24, false}, true},
		{"context-only hunk 1 loses to added lines in hunk 2", "src/a.ts", 5, 22, Anchor{"src/a.ts", 21, 22, false}, true},
		{"context only: first commentable hunk", "src/a.ts", 4, 21, Anchor{"src/a.ts", 4, 5, false}, true},
		{"gap between hunks", "src/a.ts", 7, 19, Anchor{}, false},
		{"whole new file", "src/new.ts", 1, 2, Anchor{"src/new.ts", 1, 2, true}, true},
		{"deleted file", "src/gone.ts", 1, 1, Anchor{}, false},
		{"file-level finding", "src/a.ts", 0, 0, Anchor{}, false},
	}
	for _, tt := range tests {
		got, ok := m.Anchor(tt.path, tt.start, tt.end)
		if ok != tt.ok || got != tt.want {
			t.Errorf("%s: Anchor(%s, %d, %d) = %+v,%v; want %+v,%v", tt.name, tt.path, tt.start, tt.end, got, ok, tt.want, tt.ok)
		}
	}
}
