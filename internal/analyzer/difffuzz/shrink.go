package difffuzz

import (
	"bytes"
	"encoding/json"
	"math"
	"sort"
	"unicode/utf8"
)

// Shrinking works on the language-neutral "tagged JSON" encoding of argument
// lists: plain JSON plus {"$litmus": tag} atoms. Candidates never change the
// number of arguments, and each is strictly smaller than its parent by
// Cost, so shrinking always terminates.

// Cost orders inputs by simplicity: encoded length, then the sum of absolute
// numeric values.
type Cost struct {
	Len int
	Abs float64
}

func (c Cost) Less(o Cost) bool {
	if c.Len != o.Len {
		return c.Len < o.Len
	}
	return c.Abs < o.Abs
}

// CostOf measures an encoded input.
func CostOf(raw json.RawMessage) Cost {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return Cost{Len: len(raw), Abs: math.Inf(1)}
	}
	return Cost{Len: len(encode(v)), Abs: absSum(v)}
}

func absSum(v any) float64 {
	switch x := v.(type) {
	case float64:
		return math.Abs(x)
	case []any:
		s := 0.0
		for _, e := range x {
			s += absSum(e)
		}
		return s
	case map[string]any:
		if isTag(x) {
			return 0
		}
		s := 0.0
		for _, e := range x {
			s += absSum(e)
		}
		return s
	}
	return 0
}

// Candidates returns up to max strictly simpler variants of args (an encoded
// argument list), simplest first.
func Candidates(args json.RawMessage, max int) []json.RawMessage {
	var list []any
	if err := json.Unmarshal(args, &list); err != nil {
		return nil
	}
	parent := CostOf(args)
	seen := map[string]bool{string(encode(list)): true}
	var out []json.RawMessage
	for i := range list {
		for _, c := range shrinkValue(list[i]) {
			next := append([]any(nil), list...)
			next[i] = c
			enc := encode(next)
			if seen[string(enc)] {
				continue
			}
			seen[string(enc)] = true
			if CostOf(enc).Less(parent) {
				out = append(out, enc)
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return CostOf(out[a]).Less(CostOf(out[b])) })
	if len(out) > max {
		out = out[:max]
	}
	return out
}

func shrinkValue(v any) []any {
	switch x := v.(type) {
	case float64:
		var c []any
		c = append(c, 0.0)
		if x < 0 {
			c = append(c, -1.0)
		} else {
			c = append(c, 1.0)
		}
		if t := math.Trunc(x); t != x {
			c = append(c, t)
		}
		if math.Abs(x) >= 2 {
			c = append(c, math.Trunc(x/2))
		}
		if math.Abs(x) > 1 && x == math.Trunc(x) {
			c = append(c, x-math.Copysign(1, x)) // one step toward zero
		}
		return c
	case string:
		if x == "" {
			return nil
		}
		c := []any{""}
		_, size := utf8.DecodeRuneInString(x)
		c = append(c, x[:size])
		if n := utf8.RuneCountInString(x); n > 2 {
			c = append(c, string([]rune(x)[:n/2]))
		}
		return c
	case bool:
		if x {
			return []any{false}
		}
	case []any:
		if len(x) == 0 {
			return nil
		}
		c := []any{[]any{}}
		for _, e := range x {
			c = append(c, []any{e}) // jump straight to a single culprit
		}
		if len(x) > 16 {
			c = append(c, append([]any(nil), x[:len(x)/2]...), append([]any(nil), x[len(x)/2:]...))
		} else {
			for i := range x {
				rest := append(append([]any(nil), x[:i]...), x[i+1:]...)
				c = append(c, rest)
			}
		}
		for i, e := range x {
			for _, s := range shrinkValue(e) {
				next := append([]any(nil), x...)
				next[i] = s
				c = append(c, next)
			}
		}
		return c
	case map[string]any:
		if isTag(x) {
			switch x["$litmus"] {
			case "NaN", "Infinity", "-Infinity", "-0":
				return []any{0.0}
			case "bigint":
				if x["value"] != "0" {
					return []any{map[string]any{"$litmus": "bigint", "value": "0"}}
				}
			}
			return nil
		}
		var c []any
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, s := range shrinkValue(x[k]) {
				next := make(map[string]any, len(x))
				for kk, vv := range x {
					next[kk] = vv
				}
				next[k] = s
				c = append(c, next)
			}
		}
		return c
	}
	return nil
}

func isTag(m map[string]any) bool {
	_, ok := m["$litmus"].(string)
	return ok
}

// IsInvalid reports whether an encoded output is a value no caller expects
// from a function that used to return something meaningful: NaN,
// undefined, or an invalid Date.
func IsInvalid(raw json.RawMessage) bool {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || !isTag(m) {
		return false
	}
	switch m["$litmus"] {
	case "NaN", "undefined":
		return true
	case "date":
		return m["iso"] == "invalid"
	}
	return false
}

// DisplayValue renders a tagged-JSON value for humans: invalid results as
// the JS value they stand for (NaN, undefined, Invalid Date), anything else
// as its JSON.
func DisplayValue(raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil && isTag(m) {
		switch m["$litmus"] {
		case "NaN", "undefined", "Infinity", "-Infinity", "-0":
			return m["$litmus"].(string)
		case "date":
			if m["iso"] == "invalid" {
				return "Invalid Date"
			}
		}
	}
	return string(raw)
}

// encode marshals canonically (sorted keys, no HTML escaping).
func encode(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return json.RawMessage(bytes.TrimRight(b.Bytes(), "\n"))
}
