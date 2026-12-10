package validation

import (
	"cmp"
	"encoding/json/jsontext"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/internal/dot"
)

// A part is one segment of a field's place among the struct's fields: a
// field's index, a list item's index, or a map key.
type part struct {
	number int
	text   string
	isText bool
}

// A place is where a path leads in a type.
type place struct {
	// typ is the type at the end, nil when it's unknown, as below an
	// interface.
	typ reflect.Type
	// key holds the place of each segment among the struct's fields.
	key []part
	// stars are the segments that stand for an item of a list or map, as a
	// * would in a rule's key.
	stars []string
	// sometimes holds the number of segments that lead to each [Sometimes]
	// on the way, so a field inside one that the input leaves out is
	// skipped.
	sometimes []int
	// transform holds the struct field's transform tag ("lowercase" or
	// "uppercase"), if any.
	transform string
}

// walk follows a dot-separated rule pattern through a type, and reports whether
// the type has the path at all. A * segment stands for any index or key. A path
// the type doesn't have leads to a nil type.
func walk(t reflect.Type, path string) (place, bool) {
	return walkSegments(t, strings.Split(path, "."), false)
}

// walkSegments follows exact path segments through a type, so a map key
// containing dots stays a single segment. When needKey is false, place.key is
// omitted to avoid slice allocations on paths that do not sort errors.
func walkSegments(t reflect.Type, segments []string, needKey bool) (place, bool) {
	var p place
	depth := 0
	for _, segment := range segments {
		if t == nil {
			if needKey {
				p.key = append(p.key, part{text: segment, isText: true})
			}
			continue
		}
		t = unwrap(t)
		depth++

		switch t.Kind() {
		case reflect.Struct:
			if !structMetaFor(t).isPlain {
				return p, false
			}
			field, ok := fieldNamed(t, segment)
			if !ok {
				return p, false
			}
			if needKey {
				for _, index := range field.Index {
					p.key = append(p.key, part{number: index})
				}
			}
			p.transform = field.Tag.Get("transform")
			t = field.Type
			if dot.Sometimes(t) {
				p.sometimes = append(p.sometimes, depth)
			}
		case reflect.Slice, reflect.Array:
			index, err := strconv.Atoi(segment)
			if segment != "*" && (err != nil || index < 0) {
				return p, false
			}
			if needKey {
				p.key = append(p.key, part{number: index})
			}
			p.stars = append(p.stars, segment)
			t = t.Elem()
		case reflect.Map:
			if t.Key().Kind() != reflect.String {
				return p, false
			}
			if needKey {
				p.key = append(p.key, part{text: segment, isText: true})
			}
			p.stars = append(p.stars, segment)
			t = t.Elem()
		case reflect.Interface:
			if needKey {
				p.key = append(p.key, part{text: segment, isText: true})
			}
			t = nil
		default:
			return p, false
		}
	}
	if t != nil {
		t = unwrap(t)
	}
	p.typ = t

	return p, true
}

// unwrap returns the type that input fills in t: what a pointer points to,
// and a [Sometimes]'s value.
func unwrap(t reflect.Type) reflect.Type {
	for {
		switch {
		case t.Kind() == reflect.Pointer:
			t = t.Elem()
		case dot.Sometimes(t):
			t = t.Field(0).Type
		default:
			return t
		}
	}
}

// fieldNamed finds the struct field that input names, as Bind matches it.
// The field's Index leads to it from t.
func fieldNamed(t reflect.Type, name string) (reflect.StructField, bool) {
	if field, ok := dot.FieldByName(t, name); ok {
		return field.StructField, true
	}

	return reflect.StructField{}, false
}

func compareKeys(a, b []part) int {
	for i := range min(len(a), len(b)) {
		x, y := a[i], b[i]
		switch {
		case x.isText != y.isText:
			if x.isText {
				return 1
			}
			return -1
		case x.isText:
			if c := strings.Compare(x.text, y.text); c != 0 {
				return c
			}
		default:
			if c := cmp.Compare(x.number, y.number); c != 0 {
				return c
			}
		}
	}

	return cmp.Compare(len(a), len(b))
}

// A match is a field that a pattern names in the input or target struct.
type match struct {
	base     []string
	segments []string
	path     string
	pointer  jsontext.Pointer
	value    any
	present  bool
	leftOut  bool
	// stars are the segments the pattern's wildcards stood for.
	stars []string
}

// expand returns the concrete fields matched by walking concrete base segments
// followed by dot-separated pattern segments (where "*" is a wildcard).
//
// In direct-struct mode (!r.hasData), values, presence, and wildcard elements
// come straight from r.target. In request mode (r.hasData), submitted presence
// and collection keys come from r.data while concrete field values come from
// r.target; when DefaultsFromTarget is enabled and a wildcard slice or map is
// absent from r.data, its non-empty default elements on r.target are expanded
// with leftOut set so non-implicit rules evaluate against them without
// triggering implicit presence rules on omitted containers.
func (r *run) expand(base []string, pattern string) []match {
	if !strings.Contains(pattern, "*") {
		return []match{r.expandConcrete(base, pattern)}
	}

	var patSegs []string
	if pattern != "" {
		patSegs = strings.Split(pattern, ".")
	}
	baseLen := len(base)
	totalLen := baseLen + len(patSegs)

	var found []match
	var visit func(dataNode any, targetNode reflect.Value, present, leftOut bool, depth int, path, stars []string)
	visit = func(dataNode any, targetNode reflect.Value, present, leftOut bool, depth int, path, stars []string) {
		if depth == totalLen {
			ptr := pointerOf(path)
			val, leafPresent, leafLeftOut := r.leafValue(ptr, dataNode, targetNode, present, leftOut)
			found = append(found, match{
				base:     base,
				segments: path,
				path:     strings.Join(path, "."),
				pointer:  ptr,
				value:    val,
				present:  leafPresent,
				leftOut:  leafLeftOut,
				stars:    stars,
			})
			return
		}

		curTarget, absentSometimes := unwrapTarget(targetNode)
		if !r.hasData && absentSometimes {
			leftOut = true
			present = false
		}

		var segment string
		wildcard := false
		if depth < baseLen {
			segment = base[depth]
		} else {
			segment = patSegs[depth-baseLen]
			wildcard = segment == "*"
		}

		if !wildcard {
			var nextData any
			var dataOK bool
			if r.hasData {
				nextData, dataOK = childOf(dataNode, segment)
			}
			nextTarget := targetChild(curTarget, dataNode, segment)
			nextPresent := present && dataOK
			if !r.hasData {
				nextPresent = present && !absentSometimes && nextTarget.IsValid()
			}
			visit(nextData, nextTarget, nextPresent, leftOut, depth+1, append(path[:len(path):len(path)], segment), stars)
			return
		}

		if !r.hasData {
			if !curTarget.IsValid() {
				return
			}
			for _, key := range targetKeys(curTarget) {
				nextTarget := targetChild(curTarget, nil, key)
				visit(nil, nextTarget, present && !absentSometimes, leftOut, depth+1, append(path[:len(path):len(path)], key), append(stars[:len(stars):len(stars)], key))
			}
			return
		}

		keys := keysOf(dataNode)
		if len(keys) == 0 && dataNode == nil && r.defaultsFromTarget && curTarget.IsValid() {
			if curTarget.Kind() == reflect.Array && curTarget.IsZero() {
				return
			}
			if tKeys := targetKeys(curTarget); len(tKeys) > 0 {
				for _, key := range tKeys {
					nextTarget := targetChild(curTarget, nil, key)
					visit(nil, nextTarget, false, true, depth+1, append(path[:len(path):len(path)], key), append(stars[:len(stars):len(stars)], key))
				}
				return
			}
		}
		if curTarget.IsValid() && curTarget.Kind() == reflect.Array && len(keys) < curTarget.Len() && allIndexKeys(keys) {
			if isListNode(dataNode) || dataNode == nil {
				keys = arrayKeys(keys, curTarget.Len())
			}
		}
		for i, key := range keys {
			nextData, dataOK := childOf(dataNode, key)
			visit(nextData, itemTarget(curTarget, dataNode, keys, i), present && dataOK, leftOut, depth+1, append(path[:len(path):len(path)], key), append(stars[:len(stars):len(stars)], key))
		}
	}
	visit(r.data, r.target, true, false, 0, nil, nil)

	return found
}

// expandConcrete resolves a wildcard-free pattern in one pass, without the
// closure and per-step slice copies that wildcards need.
func (r *run) expandConcrete(base []string, pattern string) match {
	var path []string
	var fullPath string
	switch {
	case len(base) == 0 && pattern != "" && !strings.Contains(pattern, "."):
		path = []string{pattern}
		fullPath = pattern
	case len(base) == 1 && pattern != "" && !strings.Contains(pattern, "."):
		path = []string{base[0], pattern}
		fullPath = base[0] + "." + pattern
	default:
		var patSegs []string
		if pattern != "" {
			patSegs = strings.Split(pattern, ".")
		}
		path = make([]string, 0, len(base)+len(patSegs))
		path = append(path, base...)
		path = append(path, patSegs...)
		fullPath = strings.Join(path, ".")
	}

	var dataNode any = r.data
	targetNode := r.target
	present := true
	leftOut := false
	for _, segment := range path {
		curTarget, absentSometimes := unwrapTarget(targetNode)
		if !r.hasData && absentSometimes {
			leftOut = true
			present = false
		}
		// targetChild reads the parent's data to place segment, as expand does.
		targetNode = targetChild(curTarget, dataNode, segment)
		var dataOK bool
		if r.hasData {
			dataNode, dataOK = childOf(dataNode, segment)
		}
		if r.hasData {
			present = present && dataOK
		} else {
			present = present && !absentSometimes && targetNode.IsValid()
		}
	}

	ptr := pointerOf(path)
	val, leafPresent, leafLeftOut := r.leafValue(ptr, dataNode, targetNode, present, leftOut)

	return match{
		base:     base,
		segments: path,
		path:     fullPath,
		pointer:  ptr,
		value:    val,
		present:  leafPresent,
		leftOut:  leafLeftOut,
	}
}

func (r *run) leafValue(ptr jsontext.Pointer, dataNode any, targetNode reflect.Value, present, leftOut bool) (any, bool, bool) {
	if !r.hasData {
		cur, absentSometimes := unwrapTarget(targetNode)
		if absentSometimes {
			return nil, false, true
		}
		if !present || !cur.IsValid() {
			return nil, present, leftOut
		}
		return directTargetValue(cur), true, leftOut
	}

	if !present || dataNode == nil {
		return nil, present, leftOut
	}
	if isBlank(dataNode) {
		return dataNode, true, leftOut
	}
	if _, isFile := dataNode.(File); isFile || isFileSlice(dataNode) {
		return dataNode, true, leftOut
	}
	if ptr != "" && r.hasInvalidUnder(ptr) {
		return dataNode, true, leftOut
	}

	cur, absentSometimes := unwrapTarget(targetNode)
	if !absentSometimes && cur.IsValid() {
		if cur.Kind() == reflect.Struct && isPlainStruct(cur.Type()) {
			if _, isMap := dataNode.(map[string]any); isMap {
				return dataNode, true, leftOut
			}
		}
		return cur.Interface(), true, leftOut
	}

	return dataNode, true, leftOut
}

// directTargetValue returns the value exposed to rules when validating a Go
// struct directly without a Data map. Nil slices/maps and zero time.Time or
// date.Date values map to nil so Required fails and optional rules skip them.
func directTargetValue(cur reflect.Value) any {
	switch cur.Kind() {
	case reflect.Slice, reflect.Map:
		if cur.IsNil() {
			return nil
		}
	}
	val := cur.Interface()
	switch v := val.(type) {
	case time.Time:
		if v.IsZero() {
			return nil
		}
	case date.Date:
		if v == (date.Date{}) {
			return nil
		}
	}

	return val
}

func (r *run) inspectTarget(segments []string) (any, bool, bool) {
	v := r.target
	for _, seg := range segments {
		cur, absentSometimes := unwrapTarget(v)
		if absentSometimes {
			return nil, false, true
		}
		if !cur.IsValid() {
			return nil, false, false
		}
		v = targetChild(cur, nil, seg)
		if !v.IsValid() {
			return nil, false, false
		}
	}
	cur, absentSometimes := unwrapTarget(v)
	if absentSometimes {
		return nil, false, true
	}
	if !cur.IsValid() {
		return nil, true, false
	}

	return directTargetValue(cur), true, false
}

// targetDefaultAt returns the pre-populated default value on r.target at
// segments when DefaultsFromTarget is active. Unset Go zero struct fields,
// absent Sometimes wrappers, nil pointers, blank strings, empty slices/maps,
// and zero dates/times report false.
func (r *run) targetDefaultAt(segments []string) (any, bool) {
	if !r.target.IsValid() {
		return nil, false
	}
	v := r.target
	var dataNode any = r.data
	fromCollection := false
	hasNonZeroArray := false
	for i, seg := range segments {
		cur, absentSometimes := unwrapTarget(v)
		if absentSometimes || !cur.IsValid() {
			return nil, false
		}
		if cur.Kind() == reflect.Array && !cur.IsZero() {
			hasNonZeroArray = true
		}
		if i == len(segments)-1 {
			switch cur.Kind() {
			case reflect.Slice, reflect.Map:
				fromCollection = true
			case reflect.Array:
				fromCollection = !cur.IsZero() || hasNonZeroArray
			}
		}
		v = targetChild(cur, dataNode, seg)
		if !v.IsValid() {
			return nil, false
		}
		dataNode, _ = childOf(dataNode, seg)
	}

	explicit := fromCollection
	if dot.Sometimes(v.Type()) {
		if !v.Field(1).Bool() {
			return nil, false
		}
		v = v.Field(0)
		explicit = true
	}
	if !explicit && v.IsZero() {
		return nil, false
	}

	cur, absentSometimes := unwrapTarget(v)
	if absentSometimes || !cur.IsValid() {
		return nil, false
	}
	switch cur.Kind() {
	case reflect.String:
		if strings.TrimSpace(cur.String()) == "" {
			return nil, false
		}
	case reflect.Slice, reflect.Map:
		if cur.Len() == 0 {
			return nil, false
		}
	}
	val := cur.Interface()
	switch typed := val.(type) {
	case time.Time:
		if typed.IsZero() {
			return nil, false
		}
	case date.Date:
		if typed == (date.Date{}) {
			return nil, false
		}
	}

	return val, true
}

func unwrapTarget(v reflect.Value) (reflect.Value, bool) {
	for v.IsValid() {
		if dot.Sometimes(v.Type()) {
			if !v.Field(1).Bool() {
				return reflect.Value{}, true
			}
			v = v.Field(0)
			continue
		}
		if v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
			continue
		}
		break
	}

	return v, false
}

func targetChild(cur reflect.Value, dataNode any, seg string) reflect.Value {
	if !cur.IsValid() {
		return reflect.Value{}
	}
	switch cur.Kind() {
	case reflect.Struct:
		field, ok := fieldNamed(cur.Type(), seg)
		if !ok {
			return reflect.Value{}
		}
		fv, err := cur.FieldByIndexErr(field.Index)
		if err != nil {
			return reflect.Value{}
		}
		return fv
	case reflect.Slice:
		if _, isMap := dataNode.(map[string]any); isMap {
			if keys := keysOf(dataNode); len(keys) == cur.Len() {
				i := slices.Index(keys, seg)
				if i < 0 {
					return reflect.Value{}
				}
				return cur.Index(i)
			}
		}
		i, err := strconv.Atoi(seg)
		if err != nil || i < 0 || i >= cur.Len() {
			return reflect.Value{}
		}
		return cur.Index(i)
	case reflect.Array:
		if _, isMap := dataNode.(map[string]any); isMap {
			if keys := keysOf(dataNode); len(keys) <= cur.Len() && allIndexKeys(keys) {
				i := slices.Index(arrayKeys(keys, cur.Len()), seg)
				if i < 0 {
					return reflect.Value{}
				}
				return cur.Index(i)
			}
		}
		i, err := strconv.Atoi(seg)
		if err != nil || i < 0 || i >= cur.Len() {
			return reflect.Value{}
		}
		return cur.Index(i)
	case reflect.Map:
		if cur.Type().Key().Kind() != reflect.String || cur.IsNil() {
			return reflect.Value{}
		}
		return cur.MapIndex(reflect.ValueOf(seg).Convert(cur.Type().Key()))
	}

	return reflect.Value{}
}

// itemTarget returns the target element for the i-th of keys submitted for
// cur. A slice or array whose length matches the submitted keys lines up by
// position, so an index map such as {"5": ..., "9": ...} still reaches its
// bound elements.
func itemTarget(cur reflect.Value, node any, keys []string, i int) reflect.Value {
	if cur.IsValid() && (cur.Kind() == reflect.Slice || cur.Kind() == reflect.Array) && i < cur.Len() && len(keys) == cur.Len() {
		return cur.Index(i)
	}

	return targetChild(cur, node, keys[i])
}

func targetKeys(cur reflect.Value) []string {
	switch cur.Kind() {
	case reflect.Slice, reflect.Array:
		keys := make([]string, cur.Len())
		for i := range cur.Len() {
			keys[i] = strconv.Itoa(i)
		}
		return keys
	case reflect.Map:
		if cur.Type().Key().Kind() != reflect.String || cur.IsNil() {
			return nil
		}
		keys := make([]string, 0, cur.Len())
		for _, k := range cur.MapKeys() {
			keys = append(keys, k.String())
		}
		slices.SortFunc(keys, compareCollectionKeys)
		return keys
	}

	return nil
}

func compareCollectionKeys(a, b string) int {
	x, xErr := strconv.Atoi(a)
	y, yErr := strconv.Atoi(b)
	if xErr == nil && yErr == nil {
		return cmp.Compare(x, y)
	}
	if (xErr == nil) != (yErr == nil) {
		if xErr == nil {
			return -1
		}
		return 1
	}

	return strings.Compare(a, b)
}

func isPlainStruct(t reflect.Type) bool {
	if t.Kind() != reflect.Struct || dot.Sometimes(t) {
		return false
	}
	if t == timeType || t == dateType || t == decimalType {
		return false
	}

	return !reflect.PointerTo(t).Implements(textUnmarshalerType)
}

func isFileSlice(node any) bool {
	list, ok := node.([]any)
	if !ok || len(list) == 0 {
		return false
	}
	_, ok = list[0].(File)

	return ok
}

func isListNode(node any) bool {
	switch node.(type) {
	case []any, map[string]any:
		return true
	}

	return false
}

func allIndexKeys(keys []string) bool {
	for _, key := range keys {
		index, err := strconv.Atoi(key)
		if err != nil || index < 0 || strconv.Itoa(index) != key {
			return false
		}
	}

	return true
}

// arrayKeys returns all length slot keys for a fixed-size array: submitted keys
// first in order, followed by unused non-negative integer keys for unsubmitted
// slots.
func arrayKeys(submitted []string, length int) []string {
	if len(submitted) >= length {
		return submitted
	}
	keys := make([]string, length)
	used := make(map[string]bool, length)
	for i, k := range submitted {
		keys[i] = k
		used[k] = true
	}
	nextUnused := 0
	for i := len(submitted); i < length; i++ {
		key := strconv.Itoa(i)
		if used[key] {
			for used[strconv.Itoa(nextUnused)] {
				nextUnused++
			}
			key = strconv.Itoa(nextUnused)
			nextUnused++
		}
		used[key] = true
		keys[i] = key
	}

	return keys
}

func lookupSegments(data any, segments []string) (any, bool) {
	node := data
	for _, segment := range segments {
		child, ok := childOf(node, segment)
		if !ok {
			return nil, false
		}
		node = child
	}

	return node, true
}

func pointerOf(segments []string) jsontext.Pointer {
	switch len(segments) {
	case 0:
		return ""
	case 1:
		s := segments[0]
		if !strings.ContainsAny(s, "~/") {
			return jsontext.Pointer("/" + s)
		}
	case 2:
		s0, s1 := segments[0], segments[1]
		if !strings.ContainsAny(s0, "~/") && !strings.ContainsAny(s1, "~/") {
			return jsontext.Pointer("/" + s0 + "/" + s1)
		}
	}

	var ptr jsontext.Pointer
	for _, segment := range segments {
		ptr = ptr.AppendToken(segment)
	}

	return ptr
}

func segmentsOf(ptr jsontext.Pointer) []string {
	s := string(ptr)
	if s == "" {
		return nil
	}
	if s[0] == '/' && strings.IndexByte(s, '~') < 0 {
		rest := s[1:]
		if strings.IndexByte(rest, '/') < 0 {
			return []string{rest}
		}
		return strings.Split(rest, "/")
	}

	return slices.Collect(ptr.Tokens())
}

func childOf(node any, key string) (any, bool) {
	switch node := node.(type) {
	case map[string]any:
		child, ok := node[key]
		return child, ok
	case []any:
		index, err := strconv.Atoi(key)
		if err != nil || index < 0 || index >= len(node) {
			return nil, false
		}
		return node[index], true
	}

	return nil, false
}

// keysOf returns the keys of a list or map, numbers in numeric order first.
func keysOf(node any) []string {
	switch node := node.(type) {
	case map[string]any:
		return slices.SortedFunc(maps.Keys(node), compareCollectionKeys)
	case []any:
		keys := make([]string, len(node))
		for i := range node {
			keys[i] = strconv.Itoa(i)
		}
		return keys
	}

	return nil
}

func join(prefix, name string) string {
	if prefix == "" || name == "" {
		return prefix + name
	}

	return prefix + "." + name
}
