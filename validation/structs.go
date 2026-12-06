package validation

import (
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"go.laravel.com/internal/dot"
)

type structMeta struct {
	hasOwnRules      bool
	isPlain          bool
	directEmbeds     []reflect.StructField
	directRuleIfaces []reflect.StructField
	nestedRuleFields []dot.Field
}

var structMetaCache sync.Map // reflect.Type -> *structMeta

func structMetaFor(t reflect.Type) *structMeta {
	if cached, ok := structMetaCache.Load(t); ok {
		return cached.(*structMeta)
	}
	m := computeStructMeta(t)
	actual, _ := structMetaCache.LoadOrStore(t, m)

	return actual.(*structMeta)
}

func computeStructMeta(t reflect.Type) *structMeta {
	m := &structMeta{
		hasOwnRules:      definesOwnRules(t),
		isPlain:          isPlainStruct(t),
		directEmbeds:     slices.Clip(directEmbeds(t)),
		directRuleIfaces: slices.Clip(directRuleInterfaces(t)),
	}
	for _, field := range dot.Fields(t) {
		if typeMayContainRules(field.Type, map[reflect.Type]bool{}) {
			m.nestedRuleFields = append(m.nestedRuleFields, field)
		}
	}
	m.nestedRuleFields = slices.Clip(m.nestedRuleFields)

	return m
}

// typeMayContainRules reports whether values of type t could transitively
// contain a struct or interface defining Rules.
func typeMayContainRules(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == nil {
		return false
	}
	t = unwrap(t)
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Slice, reflect.Array:
		return typeMayContainRules(t.Elem(), seen)
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return false
		}
		return typeMayContainRules(t.Elem(), seen)
	case reflect.Struct:
		if !isPlainStruct(t) || seen[t] {
			return false
		}
		seen[t] = true
		if definesOwnRules(t) || len(directRuleInterfaces(t)) > 0 {
			return true
		}
		for _, ef := range directEmbeds(t) {
			if typeMayContainRules(ef.Type, seen) {
				return true
			}
		}
		for _, f := range dot.Fields(t) {
			if typeMayContainRules(f.Type, seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

type schemaCacheKey struct {
	root         reflect.Type
	skipOwn      bool
	resolverType reflect.Type
}

var checkedSchemas sync.Map // schemaCacheKey -> struct{}

func (r *run) checkSchemaCached(t reflect.Type, skipOwn bool) {
	var resolverType reflect.Type
	if r.resolver != nil {
		resolverType = reflect.TypeOf(r.resolver)
	}
	key := schemaCacheKey{root: t, skipOwn: skipOwn, resolverType: resolverType}
	if _, ok := checkedSchemas.Load(key); ok {
		return
	}
	r.checkSchema(t, skipOwn, false, false, map[reflect.Type]bool{})
	checkedSchemas.Store(key, struct{}{})
}

// A ruleGroupEntry holds the rules that one struct instance's Rules method
// gives a relative pattern, such as "street" or "artists.*".
type ruleGroupEntry struct {
	// base holds the exact concrete path segments to the struct instance whose
	// Rules method produced these rules (for example, ["items", "2"] or
	// ["tracks", "a.b"]).
	base []string
	// optional holds the depths of pointer, slice, or map segments on the way
	// to base when DefaultsFromTarget is active, so omitted default-bearing
	// nested structs skip implicit presence rules while still running
	// non-implicit rules against their defaults.
	optional []int
	// pattern is the dot-separated rule key relative to base, such as "street"
	// or "tags.*".
	pattern string
	rules   []Rule
}

type scopedText struct {
	base    []string
	pattern string
	text    string
}

var rulesType = reflect.TypeFor[interface{ Rules() Rules }]()

// gatherValue walks a bound struct value and gathers Rules from every embedded
// and nested struct instance (including non-nil pointers, present Sometimes
// values, slice/array elements, and map values) so Rules methods can inspect
// bound values with rule.When. When DefaultsFromTarget is active, pointer,
// slice, and map ancestors are recorded in optional so omitted default-bearing
// nested structs skip implicit presence rules while still running non-implicit
// rules against their defaults.
func (r *run) gatherValue(v reflect.Value, base []string, optional []int, seen map[uintptr]bool) error {
	depth := len(base)
	crossedPtr := false
	for {
		if !v.IsValid() {
			return nil
		}
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return nil
			}
			ptr := v.Pointer()
			if seen == nil {
				seen = map[uintptr]bool{}
			} else if seen[ptr] {
				return nil
			}
			seen[ptr] = true
			defer delete(seen, ptr)
			v = v.Elem()
			crossedPtr = true
			continue
		}
		if dot.Sometimes(v.Type()) {
			if !v.Field(1).Bool() {
				return nil
			}
			v = v.Field(0)
			continue
		}
		break
	}
	if crossedPtr && depth > 0 && r.defaultsFromTarget {
		optional = withDepth(optional, depth)
	}

	if len(base) > 0 {
		if _, invalid := r.invalidInputs[pointerOf(base)]; invalid {
			return nil
		}
	}

	switch v.Kind() {
	case reflect.Slice:
		elemOpt := optional
		if depth > 0 && r.defaultsFromTarget {
			elemOpt = withDepth(optional, depth)
		}
		var keys []string
		if r.hasData {
			node, _ := lookupSegments(r.data, base)
			keys = keysOf(node)
		}
		for i := range v.Len() {
			key := strconv.Itoa(i)
			if len(keys) == v.Len() {
				key = keys[i]
			}
			if err := r.gatherValue(v.Index(i), append(slices.Clip(base), key), elemOpt, seen); err != nil {
				return err
			}
		}
	case reflect.Array:
		elemOpt := optional
		if depth > 0 && r.defaultsFromTarget {
			elemOpt = withDepth(optional, depth)
		}
		var keys []string
		if r.hasData {
			node, _ := lookupSegments(r.data, base)
			keys = arrayKeys(keysOf(node), v.Len())
		} else {
			keys = arrayKeys(nil, v.Len())
		}
		for i := range v.Len() {
			if err := r.gatherValue(v.Index(i), append(slices.Clip(base), keys[i]), elemOpt, seen); err != nil {
				return err
			}
		}
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String || v.IsNil() {
			return nil
		}
		elemOpt := optional
		if depth > 0 && r.defaultsFromTarget {
			elemOpt = withDepth(optional, depth)
		}
		keys := make([]string, 0, v.Len())
		for _, k := range v.MapKeys() {
			keys = append(keys, k.String())
		}
		slices.Sort(keys)
		for _, key := range keys {
			mv := v.MapIndex(reflect.ValueOf(key).Convert(v.Type().Key()))
			if err := r.gatherValue(mv, append(slices.Clip(base), key), elemOpt, seen); err != nil {
				return err
			}
		}
	case reflect.Struct:
		t := v.Type()
		meta := structMetaFor(t)
		if len(base) > 0 && !meta.isPlain {
			return nil
		}
		if len(base) > 0 && meta.hasOwnRules {
			rs, ok, err := r.rulesOf(structPointer(v), reflect.PointerTo(t))
			if err != nil {
				return err
			}
			if ok {
				r.addRules(base, optional, rs, nil)
			}
		}
		if len(meta.directEmbeds) > 0 || len(meta.directRuleIfaces) > 0 {
			if err := r.gatherEmbeddedValue(v, base, optional, nil, seen); err != nil {
				return err
			}
		}
		for _, field := range meta.nestedRuleFields {
			fv, err := v.FieldByIndexErr(field.Index)
			if err != nil {
				fieldOpt := optional
				if len(base) > 0 {
					fieldOpt = withDepth(optional, len(base))
				}
				if err := r.gatherValue(reflect.New(field.Type).Elem(), append(slices.Clip(base), field.Name), fieldOpt, seen); err != nil {
					return err
				}
				continue
			}
			if err := r.gatherValue(fv, append(slices.Clip(base), field.Name), optional, seen); err != nil {
				return err
			}
		}
	}

	return nil
}

func withDepth(optional []int, depth int) []int {
	if slices.Contains(optional, depth) {
		return optional
	}

	return append(slices.Clip(optional), depth)
}

// gatherEmbeddedValue walks anonymous embedded structs and interfaces of v at
// base, running each embedded struct's own Rules method on its non-shadowed
// fields and each embedded interface's Rules method when non-nil.
func (r *run) gatherEmbeddedValue(v reflect.Value, base []string, optional []int, allowed map[string]bool, seen map[uintptr]bool) error {
	t := v.Type()
	meta := structMetaFor(t)
	embeds := meta.directEmbeds
	ifaces := meta.directRuleIfaces
	if len(embeds) == 0 && len(ifaces) == 0 {
		return nil
	}

	for _, ef := range ifaces {
		ev := v.Field(ef.Index[0])
		if ev.IsNil() {
			panic(fmt.Sprintf("validation: embedded interface %s on %s defines Rules, which cannot run on a nil interface; initialize it before validating or define Rules on %s", ef.Type, t, t))
		}
		rs, ok, err := r.rulesOf(ev.Interface(), ef.Type)
		if err != nil {
			return err
		}
		if ok {
			r.addRules(base, optional, rs, nil)
		}
	}

	if len(embeds) == 0 {
		return nil
	}

	named := dot.Fields(t)
	for _, ef := range embeds {
		ev := v.Field(ef.Index[0])
		embedType := ef.Type
		var trackedPtr uintptr
		if ev.Kind() == reflect.Pointer {
			if ev.IsNil() {
				embedOpt := optional
				if len(base) > 0 {
					embedOpt = withDepth(optional, len(base))
				}
				embedAllowed := ownedFieldNames(named, ef.Index[0], allowed)
				if err := r.gatherNilEmbeddedStruct(t, embedType.Elem(), base, embedOpt, embedAllowed, map[reflect.Type]bool{t: true}); err != nil {
					return err
				}
				continue
			}
			ptr := ev.Pointer()
			if seen == nil {
				seen = map[uintptr]bool{}
			} else if seen[ptr] {
				continue
			}
			seen[ptr] = true
			trackedPtr = ptr
			embedType = embedType.Elem()
			ev = ev.Elem()
		}

		embedAllowed := ownedFieldNames(named, ef.Index[0], allowed)
		var err error
		if structMetaFor(embedType).hasOwnRules {
			var rs Rules
			var ok bool
			rs, ok, err = r.rulesOf(structPointer(ev), reflect.PointerTo(embedType))
			if err == nil && ok {
				r.addRules(base, optional, rs, embedAllowed)
			}
		}
		if err == nil {
			err = r.gatherEmbeddedValue(ev, base, optional, embedAllowed, seen)
		}
		if trackedPtr != 0 {
			delete(seen, trackedPtr)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

// gatherNilEmbeddedStruct handles a nil embedded pointer struct on a bound
// Target: panicking when it transitively embeds a Rules interface, and
// otherwise gathering its concrete Rules (and its own embedded structs' Rules)
// so neither root nor present nested structs silently skip embedded validation
// rules.
func (r *run) gatherNilEmbeddedStruct(parent, embedType reflect.Type, base []string, optional []int, allowed map[string]bool, embedSeen map[reflect.Type]bool) error {
	if iface, owner, ok := firstRuleInterface(embedType, map[reflect.Type]bool{}); ok {
		panic(fmt.Sprintf("validation: embedded pointer struct *%s on %s embeds interface %s on %s defining Rules, which cannot run on a nil pointer; embed by value or initialize it before validating", embedType, parent, iface.Type, owner))
	}
	if embedSeen[embedType] {
		return nil
	}
	embedSeen[embedType] = true
	defer delete(embedSeen, embedType)

	if definesOwnRules(embedType) {
		rs, ok, err := r.rulesOf(reflect.New(embedType).Interface(), reflect.PointerTo(embedType))
		if err != nil {
			return err
		}
		if ok {
			r.addRules(base, optional, rs, allowed)
		}
	}

	named := dot.Fields(embedType)
	for _, ef := range directEmbeds(embedType) {
		nestedType := ef.Type
		nestedOpt := optional
		if nestedType.Kind() == reflect.Pointer {
			nestedType = nestedType.Elem()
			if len(base) > 0 {
				nestedOpt = withDepth(optional, len(base))
			}
		}
		nestedAllowed := ownedFieldNames(named, ef.Index[0], allowed)
		if err := r.gatherNilEmbeddedStruct(embedType, nestedType, base, nestedOpt, nestedAllowed, embedSeen); err != nil {
			return err
		}
	}

	return nil
}

func firstRuleInterface(t reflect.Type, seen map[reflect.Type]bool) (reflect.StructField, reflect.Type, bool) {
	if seen[t] {
		return reflect.StructField{}, nil, false
	}
	seen[t] = true
	if ifaces := directRuleInterfaces(t); len(ifaces) > 0 {
		return ifaces[0], t, true
	}
	for _, ef := range directEmbeds(t) {
		et := ef.Type
		if et.Kind() == reflect.Pointer {
			et = et.Elem()
		}
		if iface, owner, ok := firstRuleInterface(et, seen); ok {
			return iface, owner, true
		}
	}

	return reflect.StructField{}, nil, false
}

// checkSchema validates every struct reachable from t: rejecting non-direct
// validation.Sometimes fields, JSON field names that contain validation path
// syntax ("." or literal "*"), and any Rules method that Validate cannot invoke.
func (r *run) checkSchema(t reflect.Type, skipOwnRules bool, allowSometimes bool, nested bool, seen map[reflect.Type]bool) {
	if t == nil {
		return
	}
	if dot.Sometimes(t) {
		if !allowSometimes {
			panic(fmt.Sprintf("validation: %s can only be used as a direct struct field", t))
		}
		r.checkSchema(t.Field(0).Type, false, false, true, seen)
		return
	}
	if t.Kind() == reflect.Pointer {
		r.checkSchema(t.Elem(), skipOwnRules, false, nested, seen)
		return
	}

	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		r.checkSchema(t.Elem(), false, false, true, seen)
	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			r.checkSchema(t.Elem(), false, false, true, seen)
		}
	case reflect.Struct:
		if nested && !isPlainStruct(t) {
			if structOrEmbedHasRules(t, map[reflect.Type]bool{}) {
				panic(fmt.Sprintf("validation: nested struct %s implements encoding.TextUnmarshaler and defines Rules; TextUnmarshaler types bind as scalar text, so validate the enclosing field instead", t))
			}
			return
		}
		if !skipOwnRules {
			r.checkMethods(t)
		}
		if seen[t] {
			return
		}
		seen[t] = true

		if dup, ok := dot.DuplicateName(t); ok {
			panic(fmt.Sprintf("validation: struct %s has multiple fields with JSON name %q; rename one or tag it json:\"-\"", t, dup))
		}

		r.checkAnonymousEmbeds(t)
		for _, ef := range directEmbeds(t) {
			r.checkSchema(ef.Type, false, false, true, seen)
		}
		for _, field := range dot.Fields(t) {
			if hasPathSyntax(field.Name) {
				panic(fmt.Sprintf("validation: JSON name %q in %s.%s contains validation path syntax; use a JSON name without dots or a literal *", field.Name, t, field.Name))
			}
			r.checkSchema(field.Type, false, true, true, seen)
		}
	}
}

// checkAnonymousEmbeds panics when an anonymous embedded field defines Rules
// in a way Validate would otherwise skip (unexported embeds, json:"-" struct
// embeds, non-struct embeds, or interfaces with an unsupported Rules signature).
func (r *run) checkAnonymousEmbeds(t reflect.Type) {
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.Anonymous {
			continue
		}
		et := f.Type
		if et.Kind() == reflect.Pointer {
			et = et.Elem()
		}

		if !f.IsExported() {
			switch {
			case et.Kind() == reflect.Struct && structOrEmbedHasRules(et, map[reflect.Type]bool{}):
				panic(fmt.Sprintf("validation: unexported embedded struct %s on %s defines Rules, which Laravel cannot invoke; export %s or call it from %s's own Rules method", et, t, et, t))
			case f.Type.Kind() == reflect.Interface:
				if _, ok := f.Type.MethodByName("Rules"); ok {
					panic(fmt.Sprintf("validation: unexported embedded interface %s on %s defines Rules, which Laravel cannot invoke; export %s or define Rules on %s", f.Type, t, f.Type, t))
				}
			case et.Kind() != reflect.Struct && typeHasRules(et):
				panic(fmt.Sprintf("validation: unexported embedded type %s on %s defines Rules, which Laravel cannot invoke; define Rules on %s instead", et, t, t))
			}
			continue
		}

		if f.Type.Kind() == reflect.Interface {
			r.checkInterfaceRules(f.Type)
			continue
		}

		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if et.Kind() == reflect.Struct {
			if tag == "-" && structOrEmbedHasRules(et, map[reflect.Type]bool{}) {
				panic(fmt.Sprintf("validation: embedded struct %s on %s is tagged json:\"-\" and defines Rules, so Laravel would ignore its rules; remove the json:\"-\" tag or define Rules on %s", et, t, t))
			}
			continue
		}
		if typeHasRules(et) {
			panic(fmt.Sprintf("validation: embedded non-struct type %s on %s defines Rules, which Laravel cannot invoke; embed a struct or define Rules on %s", et, t, t))
		}
	}
}

func (r *run) checkInterfaceRules(iface reflect.Type) {
	method, ok := iface.MethodByName("Rules")
	if !ok {
		return
	}
	if iface.Implements(rulesType) {
		return
	}
	if r.resolver != nil && r.resolver.SupportsRules(iface) {
		return
	}
	if method.Type.NumIn() == 0 && method.Type.NumOut() == 1 {
		out := method.Type.Out(0)
		panic(fmt.Sprintf("validation: the Rules method of %s returns %s, so Laravel would ignore it: declare it as Rules() validation.Rules", iface, out))
	}

	panic(fmt.Sprintf("validation: the Rules method of %s has signature %s, which cannot be called here: declare it as Rules() validation.Rules or validate through web.Request when using Rules(*web.Request) (validation.Rules, error)", iface, method.Type))
}

// checkMethods panics when the struct t defines a Rules method that Validate
// cannot call, so a mistyped or request-only Rules signature is never silently
// skipped.
func (r *run) checkMethods(t reflect.Type) {
	ptrType := reflect.PointerTo(t)
	method, ok := ptrType.MethodByName("Rules")
	if !ok {
		return
	}
	// Promoted methods from exported embedded structs are checked on the
	// embedded struct itself.
	if !definesOwnRules(t) && embeddedHasRules(t, map[reflect.Type]bool{}) {
		return
	}
	if ptrType.Implements(rulesType) {
		return
	}
	if r.resolver != nil && r.resolver.SupportsRules(ptrType) {
		return
	}
	if method.Type.NumIn() == 1 && method.Type.NumOut() == 1 {
		out := method.Type.Out(0)
		panic(fmt.Sprintf("validation: the Rules method of %s returns %s, so Laravel would ignore it: declare it as func (*%s) Rules() validation.Rules", t, out, t))
	}

	panic(fmt.Sprintf("validation: the Rules method of %s has signature %s, which cannot be called here: declare it as func (*%s) Rules() validation.Rules or validate through web.Request when using Rules(*web.Request) (validation.Rules, error)", t, method.Type, t))
}

func (r *run) rulesOf(form any, t reflect.Type) (Rules, bool, error) {
	if t.Implements(rulesType) {
		return form.(interface{ Rules() Rules }).Rules(), true, nil
	}
	if r.resolver != nil && r.resolver.SupportsRules(t) {
		rs, err := r.resolver.ResolveRules(form)
		if err != nil {
			return Rules{}, false, err
		}
		return rs, true, nil
	}

	return Rules{}, false, nil
}

// structPointer returns a pointer to the struct value v, copying it if v is
// not addressable (such as a struct stored by value in a map).
func structPointer(v reflect.Value) any {
	if v.CanAddr() {
		return v.Addr().Interface()
	}
	cp := reflect.New(v.Type())
	cp.Elem().Set(v)

	return cp.Interface()
}

func directEmbeds(t reflect.Type) []reflect.StructField {
	var embeds []reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		if name, ok := dot.Name(f); ok && name == "" {
			embeds = append(embeds, f)
		}
	}

	return embeds
}

func directRuleInterfaces(t reflect.Type) []reflect.StructField {
	var ifaces []reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.IsExported() && f.Type.Kind() == reflect.Interface {
			if _, ok := f.Type.MethodByName("Rules"); ok {
				ifaces = append(ifaces, f)
			}
		}
	}

	return ifaces
}

// ownedFieldNames returns the JSON field names of t that come from the direct
// embedded field at embedIndex (not hidden by outer or sibling fields),
// intersected with allowed when allowed is non-nil.
func ownedFieldNames(named []dot.Field, embedIndex int, allowed map[string]bool) map[string]bool {
	owned := map[string]bool{}
	for _, field := range named {
		if len(field.Index) > 1 && field.Index[0] == embedIndex {
			if allowed == nil || allowed[field.Name] {
				owned[field.Name] = true
			}
		}
	}

	return owned
}

// definesOwnRules reports whether struct type t declares Rules directly (on
// either T or *T) rather than inheriting it through an embedded struct.
func definesOwnRules(t reflect.Type) bool {
	if m, ok := t.MethodByName("Rules"); ok && !isAutogenerated(m) {
		return true
	}
	if m, ok := reflect.PointerTo(t).MethodByName("Rules"); ok && !isAutogenerated(m) {
		return true
	}

	return false
}

func isAutogenerated(m reflect.Method) bool {
	fn := runtime.FuncForPC(m.Func.Pointer())
	if fn == nil {
		return false
	}
	file, _ := fn.FileLine(m.Func.Pointer())

	return file == "<autogenerated>"
}

func embeddedHasRules(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if len(directRuleInterfaces(t)) > 0 {
		return true
	}
	for _, ef := range directEmbeds(t) {
		et := ef.Type
		if et.Kind() == reflect.Pointer {
			et = et.Elem()
		}
		if _, ok := reflect.PointerTo(et).MethodByName("Rules"); ok {
			return true
		}
		if embeddedHasRules(et, seen) {
			return true
		}
	}

	return false
}

func typeHasRules(t reflect.Type) bool {
	if t.Kind() == reflect.Interface {
		_, ok := t.MethodByName("Rules")
		return ok
	}
	_, ok := reflect.PointerTo(t).MethodByName("Rules")

	return ok
}

func structOrEmbedHasRules(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if _, ok := reflect.PointerTo(t).MethodByName("Rules"); ok {
		return true
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.Anonymous {
			continue
		}
		et := f.Type
		if et.Kind() == reflect.Pointer {
			et = et.Elem()
		}
		if et.Kind() == reflect.Struct {
			if structOrEmbedHasRules(et, seen) {
				return true
			}
			continue
		}
		if typeHasRules(et) {
			return true
		}
	}

	return false
}

// addRules adds the rules, labels, and invalid messages from rs at base. When
// allowed is non-nil, only entries whose top-level segment appears in allowed
// are added (filtering out fields shadowed by an enclosing struct).
func (r *run) addRules(base []string, optional []int, rs Rules, allowed map[string]bool) {
	base, optional = slices.Clone(base), slices.Clone(optional)
	keep := func(key string) bool {
		if allowed == nil {
			return true
		}
		top, _, _ := strings.Cut(key, ".")
		return allowed[top]
	}
	for _, spec := range rs.fields {
		if keep(spec.pattern) {
			r.groups = append(r.groups, ruleGroupEntry{base: base, optional: optional, pattern: spec.pattern, rules: spec.rules})
		}
	}
	r.labels = appendScoped(r.labels, base, rs.labels, keep)
	r.invalidMsgs = appendScoped(r.invalidMsgs, base, rs.invalid, keep)
}

func appendScoped(list []scopedText, base []string, texts map[string]string, keep func(string) bool) []scopedText {
	if len(texts) == 0 {
		return list
	}
	for _, key := range slices.Sorted(maps.Keys(texts)) {
		if keep(key) {
			list = append(list, scopedText{base: base, pattern: key, text: texts[key]})
		}
	}

	return list
}
