package web

import (
	"encoding/json/jsontext"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"

	"go.laravel.com/internal/dot"
	"go.laravel.com/internal/querycheck"
	"go.laravel.com/validation"
)

// Validate binds request body input into a new value of type T (as
// [Request.Bind] does) and validates it against the struct's rules. Validate
// reads only the request body; to read query string parameters, use
// [Request.Query]. Define rules via a Rules method using [validation.For] and
// [rule.Field]:
//
//	func (f *StorePost) Rules() validation.Rules {
//		return validation.For(f,
//			rule.Field(&f.Title, rule.Required, rule.Max(255)),
//		)
//	}
//
//	form, err := r.Validate[StorePost]()
//	if err != nil {
//		return web.Fail(err)
//	}
//
// If the struct implements Authorize(r *web.Request) error, Validate calls it
// first and returns any authorization error without binding input:
//
//	func (UpdatePassword) Authorize(r *web.Request) error {
//		return auth.Authenticated(r)
//	}
//
// If rules depend on the request or bound fields (such as the signed-in user
// or a feature flag), implement Rules(r *web.Request) (validation.Rules, error).
// Validate calls it after binding input and returns its error without running
// validation:
//
//	func (f *StoreMonitor) Rules(r *web.Request) (validation.Rules, error) {
//		return validation.For(f,
//			rule.Field(&f.Target,
//				rule.Required,
//				rule.When(f.Kind == "http", rule.URL),
//				rule.When(f.Kind != "http", rule.Regex(`^[A-Za-z0-9.-]+$`)),
//			),
//		), nil
//	}
//
// Validation failures return an [*InputError]. Passed to [Fail], browser forms
// redirect back with flashed errors and old input, while JSON requests receive
// a 422 Unprocessable Entity response.
//
// Values that do not fit their target field type fail the corresponding type
// rule and skip remaining rules on that field: string, integer (or min for
// negative values in unsigned types), numeric for floats, boolean, array for
// structs and maps, list for slices and arrays, file for uploads, and invalid
// for [encoding.TextUnmarshaler] types such as [time.Time]. A null item in a
// list or map of value types, such as a null in []int64 or []Address, fails the
// required rule, because rules skip null and the item would otherwise hold a
// zero value no rule checked, and so does a null sent for a
// [validation.Sometimes] of a value type, such as a Sometimes[int] or
// Sometimes[Address]. Declare pointers, such as []*int64 or Sometimes[*int], to
// accept null.
//
// An upload shares its path with no other input. Text at an upload's path
// or on the way to it, such as avatar=x beside an avatar upload, and uploads
// beneath another upload, such as photos[0] beside photos, fail the type
// rule of the field there, since the rules would check the uploads and the
// field would hold something else. A field for one upload, such as a
// *Upload, fails the file rule when the request sends several to its path,
// as avatar and avatar[] both do.
//
// To validate into a struct that already holds unexported fields (such as a
// loaded model), use [Request.ValidateInto].
func (r *Request) Validate[T any]() (T, error) {
	var form T
	err := r.ValidateInto(&form)

	return form, err
}

// ValidateInto binds and validates request body input into the struct pointed
// to by dst. When fields are passed, they validate dst in place of a Rules
// method, so a handler can validate an inline struct or pass handler-loaded
// state directly into rules:
//
//	var form struct {
//		Name string `json:"name"`
//	}
//	err := r.ValidateInto(&form,
//		rule.Field(&form.Name, rule.Required, rule.Max(255)),
//	)
//
// Without fields, ValidateInto runs dst's Rules method, which is useful when a
// form struct carries pre-populated fields for Authorize or Rules.
//
// ValidateInto panics if dst is not a non-nil pointer to a struct or if a rule
// names a field that the struct does not declare.
func (r *Request) ValidateInto(dst any, fields ...validation.FieldRules) error {
	return r.ValidateInInto("", dst, fields...)
}

// ValidateIn works like [Request.Validate] and stores validation errors under
// the named error bag so multiple forms on one page display their own errors
// independently. Input errors the request reports later without a bag of
// their own, such as a failed auth.Attempt or [Invalid], go in the same
// bag.
func (r *Request) ValidateIn[T any](bag string) (T, error) {
	var form T
	err := r.ValidateInInto(bag, &form)

	return form, err
}

// ValidateInInto works like [Request.ValidateInto] and stores validation
// errors under the named error bag.
func (r *Request) ValidateInInto(bag string, dst any, fields ...validation.FieldRules) error {
	elem := structTarget("Validate", dst)
	r.state.bag = bag
	if err := r.authorize(elem); err != nil {
		return err
	}

	return r.check(elem, dst, true, fields)
}

func structTarget(op string, dst any) reflect.Value {
	target := reflect.ValueOf(dst)
	if target.Kind() != reflect.Pointer || target.IsNil() || target.Elem().Kind() != reflect.Struct {
		panic(fmt.Sprintf("web: %s needs a non-nil pointer to a struct, not %T", op, dst))
	}
	elem := target.Elem()
	dot.CheckSometimes(elem.Type())
	checkBindSchema(elem.Type())

	return elem
}

var (
	authorizeType        = reflect.TypeFor[interface{ Authorize(r *Request) error }]()
	authorizeSchemaCache sync.Map // reflect.Type -> bool (whether the type or an embed has Authorize)
)

// authorize checks where elem's struct schema declares Authorize methods and
// runs them on the root form and its anonymous embedded structs and
// interfaces. A nested struct that isn't embedded panics when it defines
// Authorize, so an authorization check is never silently skipped.
func (r *Request) authorize(elem reflect.Value) error {
	t := elem.Type()
	hasAuth, ok := authorizeSchemaCache.Load(t)
	if !ok {
		checkAuthorizeSchema(t, true, map[authSeenKey]bool{})
		hasAuth = embeddedHasAuthorize(t, map[reflect.Type]bool{})
		authorizeSchemaCache.Store(t, hasAuth)
	}
	if !hasAuth.(bool) {
		return nil
	}

	return r.authorizeStruct(elem, map[uintptr]bool{})
}

type authSeenKey struct {
	typ            reflect.Type
	allowAuthorize bool
}

func (r *Request) authorizeStruct(elem reflect.Value, seen map[uintptr]bool) error {
	t := elem.Type()
	if definesOwnMethod(t, "Authorize") {
		if err := elem.Addr().Interface().(interface{ Authorize(r *Request) error }).Authorize(r); err != nil {
			return err
		}
	}

	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.IsExported() && f.Type.Kind() == reflect.Interface {
			if f.Type.Implements(authorizeType) {
				ev := elem.Field(i)
				if ev.IsNil() {
					panic(fmt.Sprintf("web: embedded interface %s on %s defines Authorize, which cannot run on a nil interface; initialize it before ValidateInto", f.Type, t))
				}
				if err := ev.Interface().(interface{ Authorize(r *Request) error }).Authorize(r); err != nil {
					return err
				}
			}
			continue
		}
		if !isExportedEmbed(f) {
			continue
		}
		ev := elem.Field(i)
		var trackedPtr uintptr
		if ev.Kind() == reflect.Pointer {
			if ev.IsNil() {
				if structOrEmbedHasAuthorize(f.Type.Elem(), map[reflect.Type]bool{}) {
					panic(fmt.Sprintf("web: embedded pointer struct *%s on %s defines Authorize, which cannot run on a nil pointer; embed %s by value or initialize it before ValidateInto", f.Type.Elem(), t, f.Type.Elem()))
				}
				continue
			}
			ptr := ev.Pointer()
			if seen[ptr] {
				continue
			}
			seen[ptr] = true
			trackedPtr = ptr
			ev = ev.Elem()
		}
		err := r.authorizeStruct(ev, seen)
		if trackedPtr != 0 {
			delete(seen, trackedPtr)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func checkAuthorizeSchema(t reflect.Type, allowAuthorize bool, seen map[authSeenKey]bool) {
	for t != nil {
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
			continue
		}
		if dot.Sometimes(t) {
			t = t.Field(0).Type
			continue
		}
		break
	}
	if t == nil {
		return
	}

	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		checkAuthorizeSchema(t.Elem(), false, seen)
	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			checkAuthorizeSchema(t.Elem(), false, seen)
		}
	case reflect.Struct:
		key := authSeenKey{typ: t, allowAuthorize: allowAuthorize}
		if seen[key] {
			return
		}
		seen[key] = true

		if dup, ok := dot.DuplicateName(t); ok {
			panic(fmt.Sprintf("web: struct %s has multiple fields with JSON name %q; rename one or tag it json:\"-\"", t, dup))
		}

		ptrType := reflect.PointerTo(t)
		if method, ok := ptrType.MethodByName("Authorize"); ok {
			own := definesOwnMethod(t, "Authorize")
			if own || !embeddedHasAuthorize(t, map[reflect.Type]bool{}) {
				if !ptrType.Implements(authorizeType) {
					panic(fmt.Sprintf("web: the Authorize method of %s has signature %s, so Laravel would ignore it: declare it as func (*%s) Authorize(*web.Request) error", t, method.Type, t))
				}
				if !allowAuthorize {
					panic(fmt.Sprintf("web: nested struct %s defines Authorize, which only runs on the top-level form; call it from the root form's Authorize method or extract a struct without Authorize", t))
				}
			}
		}

		for i := range t.NumField() {
			f := t.Field(i)
			if isExportedEmbed(f) {
				checkAuthorizeSchema(f.Type, allowAuthorize, seen)
				continue
			}
			if !f.Anonymous {
				continue
			}
			et := f.Type
			if et.Kind() == reflect.Pointer {
				et = et.Elem()
			}
			if !f.IsExported() {
				switch {
				case et.Kind() == reflect.Struct && structOrEmbedHasAuthorize(et, map[reflect.Type]bool{}):
					panic(fmt.Sprintf("web: unexported embedded struct %s on %s defines Authorize, which Laravel cannot invoke; export %s or call it from %s's own Authorize method", et, t, et, t))
				case f.Type.Kind() == reflect.Interface:
					if _, ok := f.Type.MethodByName("Authorize"); ok {
						panic(fmt.Sprintf("web: unexported embedded interface %s on %s defines Authorize, which Laravel cannot invoke; export %s or call it from %s's own Authorize method", f.Type, t, f.Type, t))
					}
				case et.Kind() != reflect.Struct:
					if _, ok := reflect.PointerTo(et).MethodByName("Authorize"); ok {
						panic(fmt.Sprintf("web: unexported embedded type %s on %s defines Authorize, which Laravel cannot invoke; call it from %s's own Authorize method", et, t, t))
					}
				}
				continue
			}
			if f.Type.Kind() == reflect.Interface {
				if method, ok := f.Type.MethodByName("Authorize"); ok {
					if !f.Type.Implements(authorizeType) {
						panic(fmt.Sprintf("web: the Authorize method of %s has signature %s, so Laravel would ignore it: declare it as Authorize(*web.Request) error", f.Type, method.Type))
					}
					if !allowAuthorize {
						panic(fmt.Sprintf("web: nested struct %s embeds %s which defines Authorize, and Authorize only runs on the top-level form; call it from the root form's Authorize method or extract a struct without Authorize", t, f.Type))
					}
				}
				continue
			}
			if et.Kind() != reflect.Struct {
				if _, ok := reflect.PointerTo(et).MethodByName("Authorize"); ok {
					panic(fmt.Sprintf("web: embedded non-struct type %s on %s defines Authorize, which Laravel cannot invoke; embed a struct or call it from %s's own Authorize method", et, t, t))
				}
			}
		}
		for _, field := range dot.Fields(t) {
			checkAuthorizeSchema(field.Type, false, seen)
		}
	}
}

func isExportedEmbed(f reflect.StructField) bool {
	if !f.Anonymous || !f.IsExported() {
		return false
	}
	tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if tag != "" && tag != "-" {
		return false
	}
	et := f.Type
	if et.Kind() == reflect.Pointer {
		et = et.Elem()
	}

	return et.Kind() == reflect.Struct
}

func structOrEmbedHasAuthorize(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if _, ok := reflect.PointerTo(t).MethodByName("Authorize"); ok {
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
		if et.Kind() == reflect.Interface {
			if _, ok := et.MethodByName("Authorize"); ok {
				return true
			}
			continue
		}
		if et.Kind() == reflect.Struct {
			if structOrEmbedHasAuthorize(et, seen) {
				return true
			}
			continue
		}
		if _, ok := reflect.PointerTo(et).MethodByName("Authorize"); ok {
			return true
		}
	}

	return false
}

func definesOwnMethod(t reflect.Type, name string) bool {
	if m, ok := t.MethodByName(name); ok && !isAutogenerated(m) {
		return true
	}
	if m, ok := reflect.PointerTo(t).MethodByName(name); ok && !isAutogenerated(m) {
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

func embeddedHasAuthorize(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if definesOwnMethod(t, "Authorize") {
		return true
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Anonymous && f.IsExported() && f.Type.Kind() == reflect.Interface {
			if _, ok := f.Type.MethodByName("Authorize"); ok {
				return true
			}
			continue
		}
		if !isExportedEmbed(f) {
			continue
		}
		et := f.Type
		if et.Kind() == reflect.Pointer {
			et = et.Elem()
		}
		if embeddedHasAuthorize(et, seen) {
			return true
		}
	}

	return false
}

// Query binds and validates the request's query string parameters into a new
// value of type T, ignoring the request body. Struct fields match query keys
// by their json tag, and input transforms such as TrimStrings apply.
//
// Query is lenient for optional fields: if an optional parameter doesn't fit
// its field type or fails a rule (such as a stale bookmark like ?page=abc or
// ?status=deleted), that top-level field stays at its zero value (or its
// starting value when using [Request.QueryInto]) instead of failing the
// request.
//
// If a field is required (via [go.laravel.com/validation/rule.Required] or a
// conditional presence rule in Rules), any failure on that field returns a
// 400 Bad Request [*Error] wrapping [*InputError]. Passed to [Fail], API
// clients receive a 400 JSON payload listing the errors, and browsers receive
// a 400 error page rather than a redirect.
//
//	filters, err := r.Query[ProductFilters]()
//	if err != nil {
//		return web.Fail(err)
//	}
//
// To supply non-zero fallback defaults (such as Page: 1), use
// [Request.QueryInto] with a pre-populated struct.
func (r *Request) Query[T any]() (T, error) {
	var params T
	err := r.QueryInto(&params)

	return params, err
}

// QueryInto binds and validates the request's query string parameters into the
// struct pointed to by dst, ignoring the request body. Pre-populated field
// values on dst serve as defaults when a query parameter is missing, blank, or
// invalid on an optional field:
//
//	filters := ProductFilters{Page: 1}
//	if err := r.QueryInto(&filters); err != nil {
//		return web.Fail(err)
//	}
//
// When fields are passed, they validate dst in place of a Rules method. If dst
// implements Authorize(r *web.Request) error, QueryInto calls it first.
// QueryInto panics if dst is not a non-nil pointer to a struct or if a rule
// names a field that the struct does not declare.
func (r *Request) QueryInto(dst any, fields ...validation.FieldRules) error {
	elem := structTarget("Query", dst)
	if err := r.authorize(elem); err != nil {
		return err
	}

	query, err := r.queryData()
	if err != nil {
		return err
	}

	fieldsList := dot.Fields(elem.Type())
	defaults := snapshotFields(elem, fieldsList)

	b := binder{failed: &bindFailures{}, preserveDefaults: true}
	b.decode(elem, query)

	failed, tracker, err := r.validateQuery(dst, query, b.failed.entries, fields)
	if err != nil {
		return err
	}
	if len(failed) == 0 {
		return nil
	}

	// Drop failing top-level query parameters, restore their defaults on dst,
	// and re-validate until the remaining state either passes or reaches a
	// fixed point. Re-running rules on the restored dst ensures rule.When and
	// cross-field checks (such as LTE, AfterOrEqual, and Different) evaluate
	// against the final values, including defaults held by omitted fields.
	firstSeen := map[string][]validation.FieldError{}
	bindingFailed := failingTopPointers(b.failed.entries, fieldsList)

	stripped := maps.Clone(query)
	dropped := map[string]bool{}
	current := failed
	currentTracker := tracker

	for {
		newlyDropped := false
		drop := func(name string, errs []validation.FieldError) {
			if _, recorded := firstSeen[name]; !recorded && len(errs) > 0 {
				firstSeen[name] = errs
			}
			delete(stripped, name)
			delete(bindingFailed, name)
			dropped[name] = true
			newlyDropped = true
		}

		var candidates []string
		for name := range failingTopFields(current, fieldsList) {
			if _, present := stripped[name]; present {
				candidates = append(candidates, name)
			}
		}
		slices.Sort(candidates)
		for _, name := range selectQueryDrops(candidates, bindingFailed, currentTracker.Deps, currentTracker.Implicit, fieldsList) {
			drop(name, errorsForTopField(current, fieldsList, name))
		}

		// When a rule on an omitted default-bearing field fails against a
		// submitted sibling field via Field.Other, drop that submitted sibling.
		if !newlyDropped && len(currentTracker.Conflicts) > 0 {
			for _, fe := range current {
				others, isDefault := currentTracker.Conflicts[fe.Field]
				if !isDefault {
					continue
				}
				for _, otherPath := range others {
					top := topFieldName(otherPath, fieldsList)
					if _, present := stripped[top]; present {
						drop(top, []validation.FieldError{fe})
					}
				}
			}
		}

		// When a default-backed rule fails without a tracked Field.Other
		// culprit (such as a conditional rule.When triggered by another
		// submitted parameter), drop remaining submitted parameters so dst
		// never returns an invalid combination.
		if !newlyDropped && len(currentTracker.Conflicts) > 0 && len(stripped) > 0 {
			for _, fe := range current {
				if _, isDefault := currentTracker.Conflicts[fe.Field]; isDefault {
					for name := range stripped {
						drop(name, []validation.FieldError{fe})
					}
					break
				}
			}
		}

		if !newlyDropped {
			break
		}

		restoreFields(elem, fieldsList, defaults, dropped)
		current, currentTracker, err = r.validateQuery(dst, stripped, nil, fields)
		if err != nil {
			return err
		}
		if len(current) == 0 {
			return nil
		}
	}

	var strict validation.Errors
	seenTop := map[string]bool{}
	for _, fe := range current {
		top := topFieldName(fe.Field, fieldsList)
		if seenTop[top] {
			continue
		}
		seenTop[top] = true
		chosen := firstSeen[top]
		if len(chosen) == 0 {
			chosen = []validation.FieldError{fe}
		}
		for _, item := range chosen {
			for _, msg := range item.Messages {
				if !slices.Contains(strict.Messages(item.Field), msg) {
					strict.Add(item.Field, msg)
				}
			}
		}
	}

	invalid := &InputError{Fields: strict}

	return &Error{Status: http.StatusBadRequest, Message: invalid.Error(), Err: invalid}
}

func (r *Request) validateQuery(dst any, data map[string]any, invalid map[jsontext.Pointer]validation.Failure, fields []validation.FieldRules) (validation.Errors, *querycheck.Tracker, error) {
	ctx, tracker := querycheck.With(r.Context())
	failed, err := validation.Validator{}.Validate(ctx, validation.Input{
		Data:               data,
		Target:             dst,
		Invalid:            invalid,
		DefaultsFromTarget: true,
		RuleResolver:       requestRuleResolver{r},
		Fields:             fields,
	})

	return failed, tracker, err
}

func errorsForTopField(failed validation.Errors, fields []dot.Field, target string) []validation.FieldError {
	var matched []validation.FieldError
	for _, fe := range failed {
		if topFieldName(fe.Field, fields) == target {
			matched = append(matched, fe)
		}
	}

	return matched
}

func failingTopPointers(invalid map[jsontext.Pointer]validation.Failure, fields []dot.Field) map[string]bool {
	names := make(map[string]bool, len(invalid))
	for ptr := range invalid {
		path := strings.Join(slices.Collect(ptr.Tokens()), ".")
		if top := topFieldName(path, fields); top != "" {
			names[top] = true
		}
	}

	return names
}

func selectQueryDrops(
	candidates []string,
	bindingFailed map[string]bool,
	deps map[string][]string,
	implicit map[string]bool,
	fields []dot.Field,
) []string {
	if len(candidates) <= 1 {
		return candidates
	}
	narrow := func(keep func(string) bool) []string {
		var subset []string
		for _, name := range candidates {
			if keep(name) {
				subset = append(subset, name)
			}
		}
		if len(subset) > 0 && len(subset) < len(candidates) {
			return subset
		}

		return nil
	}

	// Drop fields that failed binding first so cross-field checks against them
	// re-evaluate against their restored defaults before dropping valid siblings.
	if subset := narrow(func(name string) bool { return bindingFailed[name] }); subset != nil {
		return subset
	}

	// Drop independent failing fields before fields whose failure depended on
	// another failing candidate via Field.Other.
	inCandidates := make(map[string]bool, len(candidates))
	for _, name := range candidates {
		inCandidates[name] = true
	}
	depTargets := map[string]bool{}
	for path, others := range deps {
		top := topFieldName(path, fields)
		if !inCandidates[top] {
			continue
		}
		for _, otherPath := range others {
			otherTop := topFieldName(otherPath, fields)
			if otherTop != top && inCandidates[otherTop] {
				depTargets[top] = true
				break
			}
		}
	}
	if subset := narrow(func(name string) bool { return !depTargets[name] }); subset != nil {
		return subset
	}

	// Drop optional failing fields before required ones so conditional rules
	// (such as rule.When) re-evaluate against restored defaults.
	requiredTop := map[string]bool{}
	for path := range implicit {
		requiredTop[topFieldName(path, fields)] = true
	}
	if subset := narrow(func(name string) bool { return !requiredTop[name] }); subset != nil {
		return subset
	}

	return candidates
}

func restoreFields(elem reflect.Value, fields []dot.Field, defaults map[string]reflect.Value, dropped map[string]bool) {
	for _, named := range fields {
		if !dropped[named.Name] {
			continue
		}
		if field, ok := fieldAt(elem, named.Index, false, nil); ok {
			if saved, had := defaults[named.Name]; had {
				field.Set(saved)
			} else {
				field.SetZero()
			}
		}
	}
}

func snapshotFields(target reflect.Value, fields []dot.Field) map[string]reflect.Value {
	saved := make(map[string]reflect.Value, len(fields))
	for _, named := range fields {
		if field, ok := fieldAt(target, named.Index, false, nil); ok {
			copyVal := reflect.New(field.Type()).Elem()
			copyVal.Set(field)
			saved[named.Name] = copyVal
		}
	}

	return saved
}

func failingTopFields(failed validation.Errors, fields []dot.Field) map[string]bool {
	names := make(map[string]bool, len(failed))
	for path := range failed.All() {
		if top := topFieldName(path, fields); top != "" {
			names[top] = true
		}
	}

	return names
}

func topFieldName(path string, fields []dot.Field) string {
	best := ""
	for _, named := range fields {
		if (path == named.Name || strings.HasPrefix(path, named.Name+".")) && len(named.Name) > len(best) {
			best = named.Name
		}
	}
	if best != "" {
		return best
	}
	name, _, _ := strings.Cut(path, ".")

	return name
}

// requestRuleResolver invokes Rules(*Request) (validation.Rules, error) on
// root, embedded, and nested form structs.
type requestRuleResolver struct {
	r *Request
}

var requestRulesType = reflect.TypeFor[interface {
	Rules(r *Request) (validation.Rules, error)
}]()

func (rr requestRuleResolver) SupportsRules(t reflect.Type) bool {
	return t.Implements(requestRulesType)
}

func (rr requestRuleResolver) ResolveRules(target any) (validation.Rules, error) {
	return target.(interface {
		Rules(r *Request) (validation.Rules, error)
	}).Rules(rr.r)
}

// Invalid returns a failed [*Response] attaching message as a validation error
// on field, matching the response produced by a failed [Request.Validate]:
//
//	if startsOn.Before(today) {
//		return web.Invalid("starts_on", "The arrival date can't be in the past.")
//	}
//
// To report errors on multiple fields or in a named error bag, call [Fail]
// with an [*InputError].
func Invalid(field, message string) *Response {
	return Fail(&InputError{Fields: validation.Errors{{Field: field, Messages: []string{message}}}})
}

// InvalidErrors returns a failed [*Response] attaching fields as validation
// errors, matching the response produced by a failed [Request.Validate]:
//
//	var invalid validation.Errors
//	invalid.Add("starts_on", "The arrival date can't be in the past.")
//	if len(invalid) > 0 {
//		return web.InvalidErrors(invalid)
//	}
func InvalidErrors(fields validation.Errors) *Response {
	return Fail(&InputError{Fields: fields})
}

// check binds body input into elem (the target of dst) and, when validate is
// true, runs dst's rules (or explicit fields), reporting every problem as one
// InputError. Without validate, it checks only that the input fits elem.
func (r *Request) check(elem reflect.Value, dst any, validate bool, fields []validation.FieldRules) error {
	if err := r.ParseInput(); err != nil {
		return err
	}

	in := r.state.input
	// ParseInput leaves nil for requests without a body to avoid allocating
	// on GET routes, while validation treats a nil Data map as direct struct
	// validation without request input.
	raw := in.data
	if raw == nil {
		raw = map[string]any{}
	}
	data, mixed := shaped(raw, in.files)
	b := binder{files: in.files, mixed: mixed, failed: &bindFailures{}, numberText: in.numberText}
	b.decode(elem, data)

	var files map[jsontext.Pointer][]validation.File
	if len(in.files) > 0 {
		files = make(map[jsontext.Pointer][]validation.File, len(in.files))
		for path, uploads := range in.files {
			for _, upload := range uploads {
				files[path] = append(files[path], uploadFile{upload})
			}
		}
	}

	input := validation.Input{
		Data:         raw,
		Files:        files,
		Target:       dst,
		Invalid:      b.failed.entries,
		NumberText:   in.numberText,
		RuleResolver: requestRuleResolver{r},
		Fields:       fields,
	}
	var failed validation.Errors
	if !validate {
		failed = input.Mismatches()
	} else {
		var err error
		if failed, err = (validation.Validator{}).Validate(r.Context(), input); err != nil {
			return err
		}
	}
	if len(failed) == 0 {
		return nil
	}

	return &InputError{Fields: failed, Bag: r.errorBag()}
}

// errorBag returns the bag that the request's input errors go in when they
// don't name one: the bag its last ValidateIn chose, or else the form's
// _form input.
func (r *Request) errorBag() string {
	if r.state.bag != "" {
		return r.state.bag
	}
	form, _ := r.data()["_form"].(string)

	return form
}

// uploadFile is an upload as the file rules see it.
type uploadFile struct {
	upload *Upload
}

func (f uploadFile) Name() string                 { return f.upload.Name }
func (f uploadFile) Size() int64                  { return f.upload.Size }
func (f uploadFile) ContentType() string          { return f.upload.ContentType() }
func (f uploadFile) Extension() string            { return f.upload.Extension() }
func (f uploadFile) Open() (io.ReadCloser, error) { return f.upload.Open() }
