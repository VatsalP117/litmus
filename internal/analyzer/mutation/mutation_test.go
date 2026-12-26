package mutation

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/vatsalpatel/litmus/internal/lang"
)

func TestRoundRobin(t *testing.T) {
	m := func(id string) lang.Mutant { return lang.Mutant{ID: id} }
	per := map[string][]lang.Mutant{"a": {m("a1"), m("a2"), m("a3")}, "b": {m("b1")}}
	var ids []string
	for _, x := range roundRobin([]string{"a", "b"}, per, 4) {
		ids = append(ids, x.ID)
	}
	if want := []string{"a1", "b1", "a2", "a3"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("got %v", ids)
	}
	if got := roundRobin([]string{"a", "b"}, per, 2); len(got) != 2 {
		t.Fatalf("cap: %d", len(got))
	}
}

func TestTestNaming(t *testing.T) {
	for ex, want := range map[string]string{"test/a.test.ts": ".test.ts", "x/b.spec.tsx": ".spec.tsx", "__tests__/c.ts": ".test.ts"} {
		if got := testSuffix(ex); got != want {
			t.Errorf("testSuffix(%s) = %s", ex, got)
		}
	}
	for _, tt := range []struct{ dir, file, want string }{
		{"test", "src/pricing.ts", "../src/pricing"},
		{"src", "src/a.ts", "./a"},
		{".", "lib/x.tsx", "./lib/x"},
	} {
		if got := importSpec(tt.dir, tt.file); got != tt.want {
			t.Errorf("importSpec(%s, %s) = %s, want %s", tt.dir, tt.file, got, tt.want)
		}
	}
	code := extractCode("Here:\n```ts\nconst x = 1;\n```\ntrailing")
	if code != "const x = 1;\n" || extractCode("no block") != "" {
		t.Fatalf("extractCode: %q", code)
	}
}

func TestWithMutantRestoresSource(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "src", "a.ts")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte("original"), 0o644)
	m := lang.Mutant{File: "src/a.ts", PatchedSrc: "mutated"}
	seen, err := withMutant(dir, m, func() (string, error) {
		b, _ := os.ReadFile(p)
		return string(b), errors.New("test run failed")
	})
	if seen != "mutated" || err == nil {
		t.Fatalf("fn saw %q, err %v", seen, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "original" {
		t.Fatalf("source not restored: %q", b)
	}
	if _, err := withMutant(dir, lang.Mutant{File: "../escape.ts"}, func() (int, error) { return 0, nil }); err == nil {
		t.Fatal("escaping mutant path accepted")
	}
}

func TestSameOutcome(t *testing.T) {
	ok := func(v string) lang.FuzzOutcome { return lang.FuzzOutcome{OK: true, Value: []byte(v)} }
	thr := func(n, m string) lang.FuzzOutcome {
		return lang.FuzzOutcome{Error: &lang.FuzzError{Name: n, Message: m}}
	}
	for _, tc := range []struct {
		a, b lang.FuzzOutcome
		same bool
	}{
		{ok("90"), ok("90"), true},
		{ok("90"), ok(" 90\n"), true},
		{ok("90"), ok("100"), false},
		{ok(`{"$litmus":"NaN"}`), ok(`{"$litmus":"NaN"}`), true},
		{ok(`{"$litmus":"-0"}`), ok("0"), true},
		{ok(`{"x":[{"$litmus":"-0"}]}`), ok(`{"x":[0]}`), true},
		{ok(`{"$litmus":"NaN"}`), ok("0"), false},
		{ok("1"), thr("TypeError", "x"), false},
		{thr("RangeError", "bad"), thr("RangeError", "bad"), true},
		{thr("RangeError", "bad"), thr("RangeError", "worse"), false},
	} {
		if got := sameOutcome(tc.a, tc.b); got != tc.same {
			t.Errorf("sameOutcome(%+v, %+v) = %v", tc.a, tc.b, got)
		}
	}
	if d := describe(ok(`{"$litmus":"NaN"}`)); d != "returns NaN" {
		t.Errorf("describe = %q", d)
	}
}
