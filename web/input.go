package web

import (
	"encoding/json/jsontext"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// input holds a request's parsed body and query parameters separately. The
// body is read the first time ParseInput runs; the query string is parsed on
// demand when Query runs.
type input struct {
	query            map[string]any
	data             map[string]any
	numberText       map[jsontext.Pointer]string
	files            map[jsontext.Pointer][]*Upload
	loaded           bool
	inlineCount      uint8
	err              error
	inlineTransforms [2]func(key string, value any) any
	// transforms holds all transforms once more than len(inlineTransforms)
	// are registered. It is never self-referential and always replaced with
	// a fresh slice on append so copying state by value is safe.
	transforms []func(key string, value any) any
}

// ParseInput reads and parses the request body (JSON, URL-encoded form, or
// multipart form). The router calls ParseInput before running a route's
// handler so malformed or oversized bodies fail early. Calling ParseInput more
// than once returns the cached result.
//
// On routes handled by a standard [http.Handler], ParseInput leaves the body
// unread for the handler.
func (r *Request) ParseInput() error {
	in := &r.state.input
	if in.loaded {
		return in.err
	}
	in.loaded = true

	if err := r.checkQueryLimit(); err != nil {
		in.err = err
		return err
	}

	body, err := r.readBody()
	if err != nil {
		in.err = err
		return err
	}

	if len(body) > 0 {
		in.applyTransforms(body, len(in.numberText) > 0)
	}
	in.data = body

	return nil
}

func (r *Request) checkQueryLimit() error {
	if r.URL.RawQuery != "" {
		if limit := r.state.limits.Fields; limit >= 0 && strings.Count(r.URL.RawQuery, "&") >= limit {
			return tooManyFields(limit)
		}
	}

	return nil
}

// queryData returns the parsed query string input without reading the body.
func (r *Request) queryData() (map[string]any, error) {
	if err := r.checkQueryLimit(); err != nil {
		return nil, err
	}

	in := &r.state.input
	if in.query == nil {
		in.query = nest(r.URL.Query())
		in.applyTransforms(in.query, false)
	}

	return in.query, nil
}

// data returns the parsed body input, or an empty map when the body could not
// be read.
func (r *Request) data() map[string]any {
	if err := r.ParseInput(); err != nil {
		return map[string]any{}
	}

	return r.state.input.data
}

// nest turns form values into nested input: user[name] becomes the name key
// of the user map, tags[] appends to the tags list, and items[0] and
// items[1] become a list too.
func nest(values url.Values) map[string]any {
	data := make(map[string]any, len(values))
	var segBuf [8]string
	hasNested := false
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if key == "" {
			continue
		}
		vals := values[key]
		if len(vals) == 0 {
			continue
		}
		open := strings.IndexByte(key, '[')
		if open <= 0 || !strings.HasSuffix(key, "]") {
			data[key] = vals[len(vals)-1]
			continue
		}
		hasNested = true
		path := segmentsInto(segBuf[:0], key, open)
		if len(path) == 0 {
			continue
		}
		for _, value := range vals {
			data = assign(data, path, value).(map[string]any)
		}
	}
	if hasNested {
		for key, value := range data {
			data[key] = indexed(value)
		}
	}

	return data
}

// indexed turns each map under value whose keys are exactly 0 to n-1 into a
// list in index order. A map with any other keys, such as rows 0 and 2 of a
// form, stays a map, so an error on items.2 still names the field it sent.
func indexed(value any) any {
	switch value := value.(type) {
	case []any:
		for i, item := range value {
			value[i] = indexed(item)
		}
		return value
	case map[string]any:
		for key, item := range value {
			value[key] = indexed(item)
		}
		if len(value) == 0 {
			return value
		}
		if _, ok := value["0"]; !ok {
			return value
		}
		list := make([]any, len(value))
		for i := range list {
			item, ok := value[strconv.Itoa(i)]
			if !ok {
				return value
			}
			list[i] = item
		}
		return list
	}

	return value
}

// maxInputNesting caps the bracket nesting depth of a form or query key.
// Without a cap, a single 2 MiB body nests over a million levels deep,
// growing goroutine stacks by hundreds of megabytes and triggering quadratic
// allocation in input transforms.
const maxInputNesting = 64

// segments splits a form field's name into its path: user[name] is user and
// name, and tags[] is tags and "". A field without a name, and keys nested
// deeper than maxInputNesting, return nil so callers drop them.
func segments(name string) []string {
	if name == "" {
		return nil
	}
	open := strings.IndexByte(name, '[')
	if open <= 0 || !strings.HasSuffix(name, "]") {
		return []string{name}
	}

	return segmentsInto(nil, name, open)
}

func segmentsInto(dst []string, name string, open int) []string {
	path := append(dst, name[:open])
	rest := name[open+1 : len(name)-1]
	for {
		idx := strings.Index(rest, "][")
		if len(path) > maxInputNesting {
			return nil
		}
		if idx < 0 {
			return append(path, rest)
		}
		path = append(path, rest[:idx])
		rest = rest[idx+2:]
	}
}

func assign(current any, path []string, value any) any {
	if len(path) == 0 {
		return value
	}

	if path[0] == "" {
		list, _ := current.([]any)
		return append(list, assign(nil, path[1:], value))
	}

	node, ok := current.(map[string]any)
	if !ok {
		node = map[string]any{}
	}
	node[path[0]] = assign(node[path[0]], path[1:], value)

	return node
}

func (in *input) transformList() []func(key string, value any) any {
	if len(in.transforms) > 0 {
		return in.transforms
	}

	return in.inlineTransforms[:in.inlineCount]
}

func (in *input) applyTransforms(data map[string]any, trackNumbers bool) {
	transforms := in.transformList()
	if len(data) == 0 || len(transforms) == 0 {
		return
	}
	transformMap(data, "", "", transforms, trackNumbers, in.numberText)
}

func transformMap(data map[string]any, prefix string, ptr jsontext.Pointer, transforms []func(string, any) any, trackNumbers bool, numberText map[jsontext.Pointer]string) {
	for key, value := range data {
		var childPtr jsontext.Pointer
		if trackNumbers {
			childPtr = ptr.AppendToken(key)
		}
		data[key] = transformValue(value, prefix+key, childPtr, transforms, trackNumbers, numberText)
	}
}

func transformValue(value any, key string, ptr jsontext.Pointer, transforms []func(string, any) any, trackNumbers bool, numberText map[jsontext.Pointer]string) any {
	switch value := value.(type) {
	case map[string]any:
		transformMap(value, key+".", ptr, transforms, trackNumbers, numberText)
		return value
	case []any:
		for i, item := range value {
			index := strconv.Itoa(i)
			var childPtr jsontext.Pointer
			if trackNumbers {
				childPtr = ptr.AppendToken(index)
			}
			value[i] = transformValue(item, key+"."+index, childPtr, transforms, trackNumbers, numberText)
		}
		return value
	default:
		current := value
		for i, transform := range transforms {
			changed := transform(key, current)
			if trackNumbers {
				if _, tracked := numberText[ptr]; tracked {
					before, wasNumber := current.(float64)
					after, isNumber := changed.(float64)
					if wasNumber && (!isNumber || math.Float64bits(before) != math.Float64bits(after)) {
						delete(numberText, ptr)
					}
				}
			}
			current = changed
			if i+1 < len(transforms) {
				switch current.(type) {
				case map[string]any, []any:
					return transformValue(current, key, ptr, transforms[i+1:], trackNumbers, numberText)
				}
			}
		}

		return current
	}
}

// Transform registers a function that runs on every input value (both query
// parameters and body fields), for already-parsed input and when the body or
// query is later parsed. The callback receives each value's dot path and
// returns the replacement value. Input middleware such as TrimStrings uses
// Transform without reading the body early.
func (r *Request) Transform(transform func(key string, value any) any) {
	in := &r.state.input
	if len(in.transforms) == 0 && int(in.inlineCount) < len(in.inlineTransforms) {
		in.inlineTransforms[in.inlineCount] = transform
		in.inlineCount++
	} else {
		cur := in.transformList()
		next := make([]func(key string, value any) any, len(cur)+1)
		copy(next, cur)
		next[len(cur)] = transform
		in.transforms = next
	}
	if len(in.query) > 0 || len(in.data) > 0 {
		one := [1]func(string, any) any{transform}
		if len(in.query) > 0 {
			transformMap(in.query, "", "", one[:], false, nil)
		}
		if len(in.data) > 0 {
			transformMap(in.data, "", "", one[:], len(in.numberText) > 0, in.numberText)
		}
	}
}
