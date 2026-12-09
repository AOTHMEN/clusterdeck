// Package u has small accessors for untyped objects (map[string]any).
package u

import "encoding/json"

func get(obj map[string]any, path ...string) (any, bool) {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[p]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func Str(obj map[string]any, path ...string) string {
	v, _ := get(obj, path...)
	s, _ := v.(string)
	return s
}

func Bool(obj map[string]any, path ...string) bool {
	b, _ := BoolOK(obj, path...)
	return b
}

func BoolOK(obj map[string]any, path ...string) (bool, bool) {
	v, ok := get(obj, path...)
	b, isBool := v.(bool)
	return b, ok && isBool
}

// Int reads an integer, whatever its type after JSON/YAML decoding.
func Int(obj map[string]any, path ...string) (int64, bool) {
	v, ok := get(obj, path...)
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int32:
		return int64(n), true
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func Map(obj map[string]any, path ...string) map[string]any {
	v, _ := get(obj, path...)
	m, _ := v.(map[string]any)
	return m
}

func Slice(obj map[string]any, path ...string) []any {
	v, _ := get(obj, path...)
	s, _ := v.([]any)
	return s
}

func Has(obj map[string]any, path ...string) bool {
	_, ok := get(obj, path...)
	return ok
}

// Set writes a value, creating intermediate maps.
func Set(obj map[string]any, value any, path ...string) {
	cur := obj
	for _, p := range path[:len(path)-1] {
		next, ok := cur[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[p] = next
		}
		cur = next
	}
	cur[path[len(path)-1]] = value
}

func StrMap(obj map[string]any, path ...string) map[string]string {
	out := map[string]string{}
	for k, v := range Map(obj, path...) {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// MergePatch applies a JSON merge patch (RFC 7386) to target.
func MergePatch(target, patch map[string]any) {
	for k, pv := range patch {
		if pv == nil {
			delete(target, k)
			continue
		}
		pm, isMap := pv.(map[string]any)
		tm, tIsMap := target[k].(map[string]any)
		if isMap && tIsMap {
			MergePatch(tm, pm)
		} else if isMap {
			nm := map[string]any{}
			MergePatch(nm, pm)
			target[k] = nm
		} else {
			target[k] = pv
		}
	}
}
