// Package dot reads and writes nested maps by dot path, such as "user.name",
// and inspects struct fields for input binding and validation.
package dot

import (
	"strconv"
	"strings"
)

// Get returns the value at path in data, a map or a slice, and whether it
// exists. Each dot starts a segment, as validation's paths do, so a key
// with a dot in it can't answer for the nested field validation checks. A
// numeric segment indexes a slice.
func Get(data any, path string) (any, bool) {
	current := data
	for segment := range strings.SplitSeq(path, ".") {
		switch node := current.(type) {
		case map[string]any:
			value, ok := node[segment]
			if !ok {
				return nil, false
			}
			current = value
		case []any:
			index, err := strconv.Atoi(segment)
			if err != nil || index < 0 || index >= len(node) {
				return nil, false
			}
			current = node[index]
		default:
			return nil, false
		}
	}

	return current, true
}

// Set stores value at path, creating the maps along the way. A value in the
// way that isn't a map is replaced.
func Set(data map[string]any, path string, value any) {
	segments := strings.Split(path, ".")
	for _, segment := range segments[:len(segments)-1] {
		next, ok := data[segment].(map[string]any)
		if !ok {
			next = map[string]any{}
			data[segment] = next
		}
		data = next
	}
	data[segments[len(segments)-1]] = value
}

// Forget removes the value at path, descending through maps and concrete slice
// indices (such as "cards.0.number"). Removing a leaf slice index clears that
// slot to nil so later indices do not shift.
func Forget(data map[string]any, path string) {
	if path != "" {
		forget(data, strings.Split(path, "."), false)
	}
}

// ForgetPattern removes every value matching pattern, descending through maps
// and slices with support for "*" wildcard segments (such as "cards.*.number"
// or "cards.*").
func ForgetPattern(data map[string]any, pattern string) {
	if pattern != "" {
		forget(data, strings.Split(pattern, "."), true)
	}
}

// forget removes segments from node and returns node, or its replacement
// when a wildcard empties a slice.
func forget(node any, segments []string, wildcard bool) any {
	segment, rest := segments[0], segments[1:]
	every := wildcard && segment == "*"

	switch node := node.(type) {
	case map[string]any:
		switch {
		case every && len(rest) == 0:
			clear(node)
		case every:
			for key, value := range node {
				node[key] = forget(value, rest, wildcard)
			}
		case len(rest) == 0:
			delete(node, segment)
		default:
			if value, ok := node[segment]; ok {
				node[segment] = forget(value, rest, wildcard)
			}
		}
	case []any:
		switch {
		case every && len(rest) == 0:
			return []any{}
		case every:
			for i, value := range node {
				node[i] = forget(value, rest, wildcard)
			}
		default:
			i, ok := sliceIndex(segment, len(node))
			switch {
			case !ok:
			case len(rest) == 0:
				node[i] = nil
			default:
				node[i] = forget(node[i], rest, wildcard)
			}
		}
	}

	return node
}

func sliceIndex(segment string, length int) (int, bool) {
	idx, err := strconv.Atoi(segment)
	if err != nil || idx < 0 || idx >= length || strconv.Itoa(idx) != segment {
		return 0, false
	}

	return idx, true
}

// Clone copies data deeply, so a change to the copy leaves data alone.
func Clone(data map[string]any) map[string]any {
	clone := make(map[string]any, len(data))
	for key, value := range data {
		clone[key] = cloneValue(value)
	}

	return clone
}

func cloneValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return Clone(value)
	case []any:
		clone := make([]any, len(value))
		for i, item := range value {
			clone[i] = cloneValue(item)
		}
		return clone
	default:
		return value
	}
}
