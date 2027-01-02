package js

import (
	"slices"
	"testing"
)

func TestPath(t *testing.T) {
	v := Value(`{"a": [1, {"b\u0061": null, "c": [[]]}], "a b": 2, "a": [true, {"ba": "x"}]}`)
	for _, at := range []struct{ path, value string }{
		{`[]`, string(v)}, {`["a b"]`, `2`}, {`["a",0]`, `true`}, {`["a",1,"ba"]`, `"x"`},
		{`["a",2]`, ""}, {`["b"]`, ""}, {`[0]`, ""}, {`["a b","c"]`, ""},
	} {
		path, ok := Value(at.path).Path()
		if got := v.At(path...); !ok || string(got) != at.value {
			t.Errorf("%s leads to %s, not to %s", at.path, got, at.value)
		}
		if _, ok := v.Put(path, Value("0")); ok != (at.value != "") {
			t.Errorf("a value could be put at %s: %v", at.path, ok)
		}
	}
	if put, _ := v.Put(Path{"a", 1, "ba"}, Value(`{"n":1}`)); string(put.At("a", 1, "ba", "n")) != "1" || string(put.At("a b")) != "2" {
		t.Errorf("the value is %s", put)
	}
	for _, wrong := range []string{`{}`, `[1.5]`, `[-1]`, `[null]`, ``} {
		if _, ok := Value(wrong).Path(); ok {
			t.Errorf("%s is a path", wrong)
		}
	}
	var seen []string
	Value(`[{"a":{"b":1}},[2]]`).Walk(2, func(at Path, value Value) bool {
		seen = append(seen, Stringify(at))
		return true
	})
	if want := []string{`[]`, `[0]`, `[0,"a"]`, `[1]`, `[1,0]`}; !slices.Equal(seen[1:], want[1:]) {
		t.Errorf("it went to %q", seen)
	}
}
