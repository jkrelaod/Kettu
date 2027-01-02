package js

import "slices"

// Path leads to a value through the names of members, each a string, and the places of items, each an
// int.
type Path []any

// Path reads a path that is written as an array; ok is false for any other value.
func (v Value) Path() (path Path, ok bool) {
	for _, item := range v.Array() {
		if name, isName := item.String(); isName {
			path = append(path, name)
		} else if at, isPlace := item.SafeInteger(); isPlace && at >= 0 {
			path = append(path, int(at))
		} else {
			return nil, false
		}
	}
	return path, v.IsArray()
}

// Walk visits the value and all within it, down to this depth. It goes into those for which visit
// returns true. The path is good only during the visit.
func (v Value) Walk(depth int, visit func(at Path, value Value) bool) { v.walk(nil, depth, visit) }

func (v Value) walk(at Path, depth int, visit func(at Path, value Value) bool) {
	if !visit(at, v) || depth == 0 {
		return
	}
	switch v.first() {
	case '{':
		(&reader{text: v}).parts('{', func(name, value []byte) {
			Value(value).walk(append(at, unquoted(name)), depth-1, visit)
		})
	case '[':
		place := 0
		(&reader{text: v}).parts('[', func(_, value []byte) {
			Value(value).walk(append(at, place), depth-1, visit)
			place++
		})
	}
}

// At is the value a path leads to, missing when it leads nowhere.
func (v Value) At(path ...any) Value {
	from, to, ok := v.find(path)
	if !ok {
		return nil
	}
	return v[from:to:to]
}

// Put is the value with another one where a path leads; ok is false when it leads nowhere.
func (v Value) Put(path Path, value Value) (changed Value, ok bool) {
	from, to, ok := v.find(path)
	if !ok {
		return nil, false
	}
	return slices.Concat(v[:from], value, v[to:]), true
}

func (v Value) find(path Path) (from, to int, ok bool) {
	to = len(v)
	for _, key := range path {
		r := reader{text: v[from:to]}
		start, end, place := -1, -1, 0
		switch key := key.(type) {
		case string:
			r.parts('{', func(name, value []byte) {
				if unquoted(name) == key {
					start, end = r.start, r.start+len(value)
				}
			})
		case int:
			r.parts('[', func(_, value []byte) {
				if place == key {
					start, end = r.start, r.start+len(value)
				}
				place++
			})
		}
		if start < 0 {
			return 0, 0, false
		}
		from, to = from+start, from+end
	}
	return from, to, true
}
