package difffuzz

import (
	"encoding/json"
	"testing"

	"github.com/vatsalpatel/litmus/internal/lang"
)

func TestClassify(t *testing.T) {
	ok := func(v string) lang.FuzzOutcome { return lang.FuzzOutcome{OK: true, Value: json.RawMessage(v)} }
	throw := lang.FuzzOutcome{Error: &lang.FuzzError{Name: "TypeError"}}
	tests := []struct {
		name       string
		base, head lang.FuzzOutcome
		want       string
	}{
		{"same value", ok("1"), ok("1"), ""},
		{"different value is not a regression", ok("1"), ok("2"), ""},
		{"new throw", ok("1"), throw, KindCrash},
		{"both throw", throw, throw, ""},
		{"base throws, head fixed", throw, ok("1"), ""},
		{"new NaN", ok("1"), ok(`{"$litmus":"NaN"}`), KindInvalid},
		{"new undefined", ok(`"x"`), ok(`{"$litmus":"undefined"}`), KindInvalid},
		{"new invalid date", ok(`{"$litmus":"date","iso":"2024-01-01T00:00:00.000Z"}`), ok(`{"$litmus":"date","iso":"invalid"}`), KindInvalid},
		{"NaN before and after", ok(`{"$litmus":"NaN"}`), ok(`{"$litmus":"NaN"}`), ""},
		{"void function", ok(`{"$litmus":"undefined"}`), ok(`{"$litmus":"undefined"}`), ""},
	}
	for _, tt := range tests {
		if got := Classify(tt.base, tt.head); got != tt.want {
			t.Errorf("%s: got %q want %q", tt.name, got, tt.want)
		}
	}
}

func TestCandidatesAreSimplerAndKeepArity(t *testing.T) {
	in := json.RawMessage(`[[5,-37.5,"hello",{"$litmus":"NaN"}],{"a":100,"b":true},"xyz"]`)
	cands := Candidates(in, 1000)
	if len(cands) == 0 {
		t.Fatal("no candidates")
	}
	parent := CostOf(in)
	prev := Cost{}
	for i, c := range cands {
		var args []any
		if err := json.Unmarshal(c, &args); err != nil || len(args) != 3 {
			t.Fatalf("candidate %s: arity changed or invalid (%v)", c, err)
		}
		cost := CostOf(c)
		if !cost.Less(parent) {
			t.Errorf("candidate %s is not simpler than its parent", c)
		}
		if i > 0 && cost.Less(prev) {
			t.Errorf("candidates not ordered simplest first at %s", c)
		}
		prev = cost
	}
	if got := Candidates(in, 3); len(got) != 3 {
		t.Errorf("max not applied: %d", len(got))
	}
	if Candidates(json.RawMessage(`[0]`), 10) != nil {
		t.Error("0 has no simpler candidate")
	}
}

// Greedy shrinking with the same candidate order the analyzer uses must
// reach the minimal failing input for a "contains a value <= -2" predicate.
func TestShrinkReachesMinimalInput(t *testing.T) {
	fails := func(raw json.RawMessage) bool {
		var args [][]float64
		if json.Unmarshal(raw, &args) != nil {
			return false
		}
		for _, v := range args[0] {
			if v <= -2 {
				return true
			}
		}
		return false
	}
	in := json.RawMessage(`[[0,1,-1,2,0.5,-0.5,100,-100,1e-7,2147483648,-2147483648,9007199254740991,1e21,-1e21,7,9,11,13]]`)
	for round := 0; round < shrinkRounds; round++ {
		found := false
		for _, c := range Candidates(in, shrinkCandidates) {
			if fails(c) {
				in, found = c, true
				break
			}
		}
		if !found {
			break
		}
	}
	if string(in) != `[[-2]]` {
		t.Fatalf("shrunk to %s, want [[-2]]", in)
	}
}

func TestIsInvalid(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"$litmus":"NaN"}`: true, `{"$litmus":"undefined"}`: true, `{"$litmus":"date","iso":"invalid"}`: true,
		`{"$litmus":"Infinity"}`: false, `0`: false, `null`: false, `{"$litmus":"date","iso":"2020-01-01T00:00:00.000Z"}`: false,
		`{"a":1}`: false,
	} {
		if got := IsInvalid(json.RawMessage(raw)); got != want {
			t.Errorf("IsInvalid(%s) = %v", raw, got)
		}
	}
}

func TestDisplayValue(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"$litmus":"NaN"}`, "NaN"},
		{`{"$litmus":"undefined"}`, "undefined"},
		{`{"$litmus":"date","iso":"invalid"}`, "Invalid Date"},
		{`{"$litmus":"date","iso":"2020-01-01T00:00:00.000Z"}`, `{"$litmus":"date","iso":"2020-01-01T00:00:00.000Z"}`},
		{`[1,2]`, `[1,2]`},
		{`"x"`, `"x"`},
	} {
		if got := DisplayValue(json.RawMessage(tc.in)); got != tc.want {
			t.Errorf("DisplayValue(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
