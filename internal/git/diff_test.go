package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/vatsalpatel/litmus/internal/core"
)

const sampleDiff = `diff --git a/src/routes/charge.ts b/src/routes/charge.ts
index 1111111..2222222 100644
--- a/src/routes/charge.ts
+++ b/src/routes/charge.ts
@@ -1,4 +1,5 @@ export function handleCharge
 import { x } from "y";
-const a = 1;
+const a = 2;
+--- not a header
 const b = 3;
 const c = 4;
@@ -10 +11,0 @@
-gone
diff --git a/src/routes/refund.ts b/src/routes/refund.ts
new file mode 100644
index 0000000..3333333
--- /dev/null
+++ b/src/routes/refund.ts
@@ -0,0 +1,2 @@
+export function handleRefund() {}
+// end
\ No newline at end of file
diff --git a/old.ts b/old.ts
deleted file mode 100644
--- a/old.ts
+++ /dev/null
@@ -1 +0,0 @@
-x
diff --git a/a.ts b/b.ts
similarity index 90%
rename from a.ts
rename to b.ts
diff --git "a/sp ace.ts" "b/sp ace.ts"
index 1..2 100644
Binary files "a/sp ace.ts" and "b/sp ace.ts" differ
`

func TestParseUnified(t *testing.T) {
	files, err := ParseUnified(strings.NewReader(sampleDiff))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(files) != 5 {
		t.Fatalf("want 5 files, got %d: %+v", len(files), files)
	}

	charge := files[0]
	if charge.Path != "src/routes/charge.ts" || charge.OldPath != "" || charge.IsNew || len(charge.Hunks) != 2 {
		t.Fatalf("charge: %+v", charge)
	}
	h := charge.Hunks[0]
	if h.OldStart != 1 || h.OldLines != 4 || h.NewStart != 1 || h.NewLines != 5 || len(h.Lines) != 6 {
		t.Fatalf("charge hunk: %+v", h)
	}
	if got := AddedLines(charge); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Fatalf("charge added lines = %v, want [2 3]", got)
	}
	if h2 := charge.Hunks[1]; h2.OldStart != 10 || h2.OldLines != 1 || h2.NewLines != 0 {
		t.Fatalf("second hunk: %+v", h2)
	}

	refund := files[1]
	if !refund.IsNew || refund.Path != "src/routes/refund.ts" || len(refund.Hunks[0].Lines) != 3 {
		t.Fatalf("refund: %+v", refund)
	}
	if got := AddedLines(refund); !reflect.DeepEqual(got, []int{1, 2}) {
		t.Fatalf("refund added = %v", got)
	}

	if del := files[2]; !del.IsDeleted || del.Path != "old.ts" {
		t.Fatalf("deleted: %+v", del)
	}
	if ren := files[3]; ren.Path != "b.ts" || ren.OldPath != "a.ts" || len(ren.Hunks) != 0 {
		t.Fatalf("rename: %+v", ren)
	}
	if q := files[4]; q.Path != "sp ace.ts" {
		t.Fatalf("quoted: %+v", q)
	}
}

func TestParseUnifiedErrors(t *testing.T) {
	tests := map[string]string{
		"bad header": "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ nonsense @@\n",
		"truncated":  "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1,3 +1,3 @@\n x\n",
		"bad line":   "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n x\n?oops\n",
	}
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseUnified(strings.NewReader(in)); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestTouchesRange(t *testing.T) {
	fd := core.FileDiff{Hunks: []core.DiffHunk{{OldStart: 5, OldLines: 3, NewStart: 5, NewLines: 2,
		Lines: []string{" a", "-b", " c"}}}}
	tests := []struct {
		start, end int
		want       bool
	}{
		{1, 4, false},
		{5, 6, true}, // deletion between new lines 5 and 6
		{6, 9, false},
	}
	for _, tt := range tests {
		if got := TouchesRange(fd, tt.start, tt.end); got != tt.want {
			t.Errorf("TouchesRange(%d,%d) = %v, want %v", tt.start, tt.end, got, tt.want)
		}
	}
	if !TouchesRange(core.FileDiff{IsNew: true}, 100, 200) {
		t.Error("new files touch every range")
	}
}

func TestSyntheticAdd(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.ts"), []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := SyntheticAdd(dir, []string{"f.ts"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].IsNew || !reflect.DeepEqual(AddedLines(got[0]), []int{1, 2}) {
		t.Fatalf("got %+v", got)
	}
	if _, err := SyntheticAdd(dir, []string{"../escape.ts"}); err == nil {
		t.Fatal("expected path escape error")
	}
}

func TestDiffAgainstRealRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.ts"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", ".")
	gitRun("commit", "-q", "-m", "base")
	if err := os.WriteFile(filepath.Join(dir, "sub", "b.ts"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", ".")
	gitRun("commit", "-q", "-m", "head")

	files, err := Diff(context.Background(), filepath.Join(dir, "sub"), "main~1", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "b.ts" || !files[0].IsNew {
		t.Fatalf("got %+v", files)
	}
}
