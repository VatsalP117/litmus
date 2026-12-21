package git

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const sampleUnifiedDiff = `diff --git a/src/routes/refund.ts b/src/routes/refund.ts
new file mode 100644
index 0000000..1111111
--- /dev/null
+++ b/src/routes/refund.ts
@@ -0,0 +1,4 @@
+import { billingService } from "../lib/auth.js";
+export function handleRefund(req: Request) {
+  return billingService.refund(req.body.orderId, 10);
+}
diff --git a/src/math.ts b/src/math.ts
index 1111111..2222222 100644
--- a/src/math.ts
+++ b/src/math.ts
@@ -1,4 +1,5 @@
 export function add(a: number, b: number) {
-  return a - b;
+  const sum = a + b;
+  return sum;
 }
@@ -20,3 +21,4 @@
 export function div(a: number, b: number) {
   return a / b;
+  // unreachable
 }
`

func TestParseUnifiedDiffAndGitHubPositions(t *testing.T) {
	files, err := ParseUnifiedDiff(sampleUnifiedDiff)
	if err != nil {
		t.Fatalf("ParseUnifiedDiff() error: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	// File 0: new file
	f0 := files[0]
	if f0.Path != "src/routes/refund.ts" || !f0.IsNew {
		t.Fatalf("unexpected file 0: %+v", f0)
	}
	added0 := ChangedAddedLines(f0)
	if !reflect.DeepEqual(added0, []int{1, 2, 3, 4}) {
		t.Fatalf("expected added lines [1 2 3 4], got %v", added0)
	}

	// File 1: multi-hunk file — verify exact GitHub position mapping!
	// Hunk 1 (@@ -1,4 +1,5 @@ -> pos 0):
	//   pos 1: " export function add..." (new line 1)
	//   pos 2: "-  return a - b;"        (deletion)
	//   pos 3: "+  const sum = a + b;"   (new line 2)
	//   pos 4: "+  return sum;"          (new line 3)
	//   pos 5: " }"                      (new line 4)
	// Hunk 2 header (@@ -20,3 +21,4 @@ -> pos 6):
	//   pos 7: " export function div..." (new line 21)
	//   pos 8: "   return a / b;"        (new line 22)
	//   pos 9: "+  // unreachable"       (new line 23)
	//   pos 10: " }"                     (new line 24)
	f1 := files[1]
	cases := []struct {
		newLine int
		wantPos int
		wantOK  bool
	}{
		{1, 1, true},
		{2, 3, true},
		{3, 4, true},
		{4, 5, true},
		{10, 0, false}, // outside diff hunks
		{21, 7, true},
		{23, 9, true},
		{24, 10, true},
	}
	for _, tc := range cases {
		pos, ok := MapLineToGitHubPosition(f1, tc.newLine)
		if ok != tc.wantOK || pos != tc.wantPos {
			t.Errorf("MapLineToGitHubPosition(line=%d) = (%d, %v), want (%d, %v)",
				tc.newLine, pos, ok, tc.wantPos, tc.wantOK)
		}
	}

	added1 := ChangedAddedLines(f1)
	if !reflect.DeepEqual(added1, []int{2, 3, 23}) {
		t.Fatalf("expected added lines [2 3 23], got %v", added1)
	}
}

func TestWorktreePoolAndMergeNoCommit(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()

	mustGit := func(args ...string) {
		t.Helper()
		if _, err := runGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %v failed: %v", args, err)
		}
	}
	mustGit("init", "-b", "main")
	mustGit("config", "user.email", "test@litmus.dev")
	mustGit("config", "user.name", "Litmus Test")

	if err := os.WriteFile(filepath.Join(repo, "a.ts"), []byte("export const a = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit("add", ".")
	mustGit("commit", "-m", "initial")

	// Create branch pr-b modifying b.ts
	mustGit("checkout", "-b", "pr-b")
	if err := os.WriteFile(filepath.Join(repo, "b.ts"), []byte("export const b = 2;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit("add", ".")
	mustGit("commit", "-m", "add b")

	// Back to main, create pr-a modifying c.ts
	mustGit("checkout", "main")
	mustGit("checkout", "-b", "pr-a")
	if err := os.WriteFile(filepath.Join(repo, "c.ts"), []byte("export const c = 3;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit("add", ".")
	mustGit("commit", "-m", "add c")

	pool, err := NewWorktreePool(repo)
	if err != nil {
		t.Fatalf("NewWorktreePool: %v", err)
	}
	defer pool.Close()

	wt, err := pool.Acquire(ctx, "pr-a", "HEAD")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	clean, _, err := wt.MergeNoCommit(ctx, "pr-b")
	if err != nil {
		t.Fatalf("MergeNoCommit error: %v", err)
	}
	if !clean {
		t.Fatalf("expected clean merge between non-overlapping branches")
	}
	// Verify b.ts exists in worktree, but NOT in user's real repo!
	if _, err := os.Stat(filepath.Join(wt.Path, "b.ts")); err != nil {
		t.Fatalf("expected b.ts in merged worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "b.ts")); !os.IsNotExist(err) {
		t.Fatalf("real working tree was mutated: b.ts should not exist on pr-a")
	}
}
