// Package validation validates incoming request data against declarative rules
// before a handler uses it.
//
// Define a form struct with json tags and a Rules method that binds rules to
// its fields with [For] and [go.laravel.com/validation/rule.Field]:
//
//	type StorePost struct {
//		Title string   `json:"title"`
//		Tags  []string `json:"tags"`
//	}
//
//	func (f *StorePost) Rules() validation.Rules {
//		return validation.For(f,
//			rule.Field(&f.Title, rule.Required, rule.Max(255)),
//			rule.Field(&f.Tags, rule.Each(rule.Distinct)),
//		)
//	}
//
// Validate and bind the request in a handler in one step:
//
//	form, err := r.Validate[StorePost]()
//	if err != nil {
//		return web.Fail(err)
//	}
//
// Built-in rules live in the rule subpackage. Call [Validate] directly when
// validating a struct outside an HTTP request, or implement [Rule] for custom
// checks.
package validation

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"go.laravel.com/internal/dot"
	"go.laravel.com/internal/querycheck"
)

// Rule validates a single [Field]. Validate returns nil when the field passes,
// a [*Failure] when it fails validation, or any other error when validation
// cannot complete (such as a failed database query). Non-Failure errors abort
// validation and propagate to the caller.
//
// Rules are skipped for missing, null, or blank fields unless the rule also
// implements an Implicit() bool method that returns true. When an implicit
// rule fails, no further rules run on that field.
type Rule interface {
	Validate(ctx context.Context, field Field) error
}

type fieldRuleSpec struct {
	pattern string
	rules   []Rule
}

// Rules holds the validation rules, field labels, and type-mismatch messages
// for a struct. Build Rules with [For] and [go.laravel.com/validation/rule.Field].
type Rules struct {
	set     bool
	fields  []fieldRuleSpec
	labels  map[string]string
	invalid map[string]string
}

func (rs *Rules) fieldRulesPtr(pattern string, capHint int) *[]Rule {
	for i := range rs.fields {
		if rs.fields[i].pattern == pattern {
			return &rs.fields[i].rules
		}
	}
	rs.fields = append(rs.fields, fieldRuleSpec{
		pattern: pattern,
		rules:   make([]Rule, 0, capHint),
	})

	return &rs.fields[len(rs.fields)-1].rules
}

// File represents an uploaded file inspected by file validation rules.
type File interface {
	// Name returns the original filename sent by the client.
	Name() string
	// Size returns the file size in bytes.
	Size() int64
	// ContentType returns the MIME type detected from the file contents.
	ContentType() string
	// Extension returns the file extension inferred from the file contents,
	// without a leading dot.
	Extension() string
	// Open opens the uploaded file for reading.
	Open() (io.ReadCloser, error)
}

// Failure reports that a [Field] did not satisfy a [Rule].
type Failure struct {
	// Rule names the failed rule, such as "max", used to look up the default
	// message.
	Rule string
	// Message is an explicit message template supporting placeholders such as
	// :attribute. Leave it empty to use the default message for Rule.
	Message string
	// Replace supplies values for additional message placeholders, such as
	// "max": "255" for :max.
	Replace map[string]string
}

// Error returns f.Message if set, or a fallback description naming f.Rule.
func (f *Failure) Error() string {
	return cmp.Or(f.Message, "the "+f.Rule+" rule failed")
}

// Validation stops collecting errors after this many bytes of error keys and
// messages (always keeping at least the first error), so a large list of bad
// items or a long key over many items can't inflate a 422 response.
const maxErrorBytes = 256 << 10

func errorsFull(count, bytes int) bool {
	return count > 0 && bytes >= maxErrorBytes
}

// FieldError holds the validation error messages for a single failed field.
type FieldError struct {
	Field    string
	Messages []string
}

// Errors lists all fields that failed validation, ordered to match the target
// struct's field declaration order. It marshals to JSON as an object mapping
// each field path to its slice of messages in that same order.
type Errors []FieldError

// Messages returns the error messages for the field at path, or nil if that
// field has no errors.
func (e Errors) Messages(path string) []string {
	for _, field := range e {
		if field.Field == path {
			return field.Messages
		}
	}

	return nil
}

// Add appends message to the errors for path, creating a new [FieldError] at
// the end if path has no errors yet:
//
//	var invalid validation.Errors
//	invalid.Add("items.0.quantity", "Only 3 are left in stock.")
func (e *Errors) Add(path, message string) {
	for i := range *e {
		if (*e)[i].Field == path {
			(*e)[i].Messages = append((*e)[i].Messages, message)
			return
		}
	}

	*e = append(*e, FieldError{Field: path, Messages: []string{message}})
}

// All yields each failed field's path and error messages in order.
func (e Errors) All() iter.Seq2[string, []string] {
	return func(yield func(string, []string) bool) {
		for _, field := range e {
			if !yield(field.Field, field.Messages) {
				return
			}
		}
	}
}

// MarshalJSONTo encodes e as a JSON object mapping each field path to its
// slice of error messages, preserving field order.
func (e Errors) MarshalJSONTo(enc *jsontext.Encoder) error {
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	for _, field := range e {
		if err := enc.WriteToken(jsontext.String(field.Field)); err != nil {
			return err
		}
		if err := json.MarshalEncode(enc, field.Messages); err != nil {
			return err
		}
	}

	return enc.WriteToken(jsontext.EndObject)
}

// RuleResolver resolves validation rules for structs that declare a Rules
// method with a caller-specific signature beyond Rules() Rules, such as web's
// Rules(*web.Request) (Rules, error).
type RuleResolver interface {
	// SupportsRules reports whether ResolveRules can invoke the Rules method on
	// pointer type t.
	SupportsRules(t reflect.Type) bool
	// ResolveRules invokes target's Rules method and returns its rules or any
	// error it produces.
	ResolveRules(target any) (Rules, error)
}

// Input holds the bound target struct pointer and optional request data,
// uploaded files, binding mismatches, and numeric tokens checked by a
// [Validator].
type Input struct {
	// Target is a required non-nil pointer to the bound struct being validated.
	// When Data and Files are empty, Validate inspects Target's Go fields
	// directly. Nested structs' Rules methods run on each bound instance so
	// rules may inspect bound values with rule.When.
	Target any
	// Data optionally holds the merged request parameters (such as query or
	// body input) that were bound into Target. When nil (and Files is empty),
	// presence and values are read directly from Target.
	Data map[string]any
	// Files holds uploaded files keyed by JSON Pointer (RFC 6901), such as
	// "/attachment" or "/items/0/file".
	Files map[jsontext.Pointer][]File
	// Invalid holds fields whose raw values could not bind to Target (such as
	// non-numeric text for an int field), keyed by JSON Pointer and mapped to
	// the [Failure] to report. Rules are skipped for fields present in Invalid.
	Invalid map[jsontext.Pointer]Failure
	// NumberText holds original JSON number tokens keyed by JSON Pointer when
	// numeric values lose their spelling or precision during decoding.
	NumberText map[jsontext.Pointer]string
	// DefaultsFromTarget, when true alongside Data, evaluates non-implicit
	// rules on omitted fields and cross-field Field.Other lookups against
	// non-zero values already held on Target (as web.Request.QueryInto does)
	// while implicit presence rules such as Required still check Data.
	DefaultsFromTarget bool
	// RuleResolver optionally invokes caller-specific Rules signatures on the
	// root form, embedded structs, and nested structs.
	RuleResolver RuleResolver
	// Fields optionally supplies inline field rules built with
	// [go.laravel.com/validation/rule.Field] for Target, replacing Target's own
	// Rules method when non-empty.
	Fields []FieldRules
}

// Validate checks target's fields directly, without an HTTP request, and
// returns any failing fields as [Errors], ordered to match target's struct
// fields. If a rule returns an error that is not a [*Failure], Validate stops
// and returns that error.
//
// When no fields are passed, Validate runs target's Rules() Rules method if it
// defines one. When fields are passed, Validate builds rules for target with
// [For] and uses them in place of target's own Rules method. Embedded and
// nested structs inside target that define a Rules method are validated
// automatically; pointer fields to nested structs are validated only when
// non-nil.
//
// Validate panics if target is nil or not a pointer to a struct, or if any
// passed [FieldRules] does not refer to an exported field of target.
func Validate[S any](ctx context.Context, target *S, fields ...FieldRules) (Errors, error) {
	if target == nil {
		panic(fmt.Sprintf("validation: Validate requires a non-nil pointer to a struct, not nil %T", target))
	}
	if reflect.ValueOf(target).Elem().Kind() != reflect.Struct {
		panic(fmt.Sprintf("validation: Validate requires a pointer to a struct, not %T", target))
	}

	var v Validator
	if len(fields) > 0 {
		v.Rules = For(target, fields...)
	}

	return v.Validate(ctx, Input{Target: target})
}

// Validator checks an [Input] against a set of rules.
//
// When Rules is empty and Input.Target implements Rules() Rules, Validator
// calls that method automatically.
type Validator struct {
	Rules Rules
}

// Validate checks in against v's rules and returns any failing fields as
// [Errors], ordered to match the struct fields in in.Target. If a rule returns
// an error that is not a [*Failure], Validate stops and returns that error.
//
// Validate panics if in.Target is nil or not a pointer to a struct.
//
// Nested structs inside in.Target that define their own Rules method (such as
// an Address field or an OrderItem slice element) are validated automatically.
// Pointer fields to nested structs are validated only when non-nil.
func (v Validator) Validate(ctx context.Context, in Input) (Errors, error) {
	rv := reflect.ValueOf(in.Target)
	if !rv.IsValid() || rv.Kind() != reflect.Pointer || rv.IsNil() || rv.Elem().Kind() != reflect.Struct {
		panic(fmt.Sprintf("validation: Input.Target must be a non-nil pointer to a struct, not %T", in.Target))
	}
	if !v.Rules.set && len(in.Fields) > 0 {
		v.Rules = forTarget(in.Target, in.Fields...)
	}

	run, err := v.prepare(in, rv)
	if err != nil {
		return nil, err
	}
	failed, failedBytes := run.mismatches(in)
	if errorsFull(len(failed), failedBytes) {
		return run.ordered(failed), nil
	}
	buckets := run.plan(in)
	for i := range buckets {
		if errorsFull(len(failed), failedBytes) {
			break
		}
		b := &buckets[i]
		messages, err := run.checkBucket(ctx, b)
		if err != nil {
			return nil, err
		}
		if len(messages) == 0 {
			continue
		}
		if failed == nil {
			failed = map[jsontext.Pointer][]string{}
		}
		existing, had := failed[b.ptr]
		if !had {
			failedBytes += len(b.ptr)
		}
		// A rule failure replaces the required message reported for a
		// value that could not bind.
		if failure, invalid := in.Invalid[b.ptr]; invalid && failure.Rule == "required" {
			for _, msg := range existing {
				failedBytes -= len(msg)
			}
			failed[b.ptr] = messages
		} else {
			failed[b.ptr] = append(existing, messages...)
		}
		for _, msg := range messages {
			failedBytes += len(msg)
		}
	}

	return run.ordered(failed), nil
}

type planned struct {
	found   match
	group   ruleGroupEntry
	place   place
	leftOut bool
}

// A plannedBucket holds every planned check on one field, so rules from
// several declarations on the same field share its Bail.
type plannedBucket struct {
	ptr   jsontext.Pointer
	first planned
	extra []planned
}

// plan expands each rule group to the concrete fields it names, skipping
// fields that failed binding or that the input leaves out, and buckets them by
// field in rule order.
func (r *run) plan(in Input) []plannedBucket {
	buckets := make([]plannedBucket, 0, len(r.groups))
	bucketIndex := make(map[jsontext.Pointer]int, len(r.groups))
	add := func(g ruleGroupEntry, found match) {
		if len(in.Invalid) > 0 {
			if hasInvalidAncestor(in.Invalid, found.pointer) {
				return
			}
			if failure, invalid := in.Invalid[found.pointer]; invalid && failure.Rule != "required" {
				return
			}
		}
		place, _ := walkSegments(r.root, found.segments, false)
		leftOut := found.leftOut ||
			(r.hasData && len(place.sometimes) > 0 && r.leftOut(found.segments, place.sometimes)) ||
			(r.hasData && len(g.optional) > 0 && r.absent(found.segments, g.optional))
		if leftOut && !r.hasDefaultAt(found.segments) {
			return
		}
		item := planned{found: found, group: g, place: place, leftOut: leftOut}
		if idx, seen := bucketIndex[found.pointer]; seen {
			buckets[idx].extra = append(buckets[idx].extra, item)
		} else {
			bucketIndex[found.pointer] = len(buckets)
			buckets = append(buckets, plannedBucket{ptr: found.pointer, first: item})
		}
	}

	for _, g := range r.groups {
		if !strings.Contains(g.pattern, "*") {
			add(g, r.expandConcrete(g.base, g.pattern))
			continue
		}
		for _, found := range r.expand(g.base, g.pattern) {
			add(g, found)
		}
	}

	return buckets
}

// checkBucket runs every planned check on one field and returns its failure
// messages, stopping after the first failure when any of its rules is Bail.
func (r *run) checkBucket(ctx context.Context, b *plannedBucket) ([]string, error) {
	bail := slices.ContainsFunc(b.first.group.rules, isBail)
	for i := 0; !bail && i < len(b.extra); i++ {
		bail = slices.ContainsFunc(b.extra[i].group.rules, isBail)
	}
	var messages []string
	check := func(p *planned) (bool, error) {
		stars := p.found.stars
		if len(stars) == 0 {
			stars = p.place.stars
		}
		field := Field{
			Path:       p.found.path,
			Value:      p.found.value,
			Present:    p.found.present,
			segments:   p.found.segments,
			pointer:    p.found.pointer,
			relPattern: p.group.pattern,
			stars:      stars,
			base:       p.found.base,
			typ:        p.place.typ,
			transform:  p.place.transform,
			run:        r,
		}
		got, stopped, err := r.checkOne(ctx, field, p.group.rules, bail, p.leftOut)
		messages = append(messages, got...)
		return stopped, err
	}
	stopped, err := check(&b.first)
	for i := 0; err == nil && !stopped && i < len(b.extra); i++ {
		stopped, err = check(&b.extra[i])
	}
	if err != nil {
		return nil, err
	}

	return messages, nil
}

// prepare returns a run over in with v's rules (or the root struct's) and the
// rules of every embedded and nested struct inside in.Target.
func (v Validator) prepare(in Input, rv reflect.Value) (*run, error) {
	run := newRun(in)
	own := v.Rules
	t := rv.Elem().Type()
	run.checkSchemaCached(t, own.set)
	if !own.set && structMetaFor(t).hasOwnRules {
		rs, ok, err := run.rulesOf(in.Target, rv.Type())
		if err != nil {
			return nil, err
		}
		if ok {
			own = rs
		}
	}
	if own.set {
		run.addRules(nil, nil, own, nil)
	}
	if err := run.gatherValue(rv, nil, nil, nil); err != nil {
		return nil, err
	}

	return run, nil
}

// Mismatches returns [Errors] for every entry in in.Invalid, ordered to match
// the struct fields in in.Target, without running any validation rules.
func (in Input) Mismatches() Errors {
	run := newRun(in)
	failed, _ := run.mismatches(in)

	return run.ordered(failed)
}

func newRun(in Input) *run {
	var target reflect.Value
	var root reflect.Type
	if in.Target != nil {
		rv := reflect.ValueOf(in.Target)
		if rv.Kind() == reflect.Pointer && !rv.IsNil() {
			target = rv.Elem()
			root = target.Type()
		}
	}
	hasData := in.Data != nil || len(in.Files) > 0

	return &run{
		data:               withFiles(in, root),
		hasData:            hasData,
		defaultsFromTarget: hasData && in.DefaultsFromTarget,
		root:               root,
		target:             target,
		resolver:           in.RuleResolver,
		numbers:            in.NumberText,
		invalidInputs:      in.Invalid,
	}
}

// mismatches returns the message of each value in in.Invalid, by pointer,
// along with the approximate byte size of the accumulated keys and messages.
func (r *run) mismatches(in Input) (map[jsontext.Pointer][]string, int) {
	if len(in.Invalid) == 0 {
		return nil, 0
	}
	failed := make(map[jsontext.Pointer][]string, len(in.Invalid))
	bytes := 0
	for ptr, failure := range in.Invalid {
		field := r.field(ptr)
		if failure.Rule != "required" {
			if text, ok := scopedTextAt(r.invalidMsgs, field.pathSegments()); ok {
				failure.Message = text
			}
		}
		msg := r.message(field, &failure)
		failed[ptr] = []string{msg}
		bytes += len(field.Path) + len(msg)
	}

	return failed, bytes
}

type repeatKey struct {
	base    jsontext.Pointer
	pattern string
}

type confirmTransformKey struct {
	pointer   jsontext.Pointer
	transform string
	typ       reflect.Type
}

type omittedCheckState struct {
	called    bool
	anyFound  bool
	submitted []string
}

type run struct {
	groups                   []ruleGroupEntry
	labels                   []scopedText
	invalidMsgs              []scopedText
	data                     map[string]any
	hasData                  bool
	defaultsFromTarget       bool
	root                     reflect.Type
	target                   reflect.Value
	resolver                 RuleResolver
	counts                   map[repeatKey]map[any]int
	transformedConfirmations map[confirmTransformKey]any
	numbers                  map[jsontext.Pointer]string
	invalidInputs            map[jsontext.Pointer]Failure
	omittedCheck             *omittedCheckState
	ruleOtherReads           *[]string
}

func hasInvalidAncestor(invalid map[jsontext.Pointer]Failure, ptr jsontext.Pointer) bool {
	if len(invalid) == 0 {
		return false
	}
	for p := ptr.Parent(); p != ""; p = p.Parent() {
		if _, ok := invalid[p]; ok {
			return true
		}
	}

	return false
}

func (r *run) hasDefaultAt(segments []string) bool {
	if !r.defaultsFromTarget {
		return false
	}
	_, ok := r.targetDefaultAt(segments)

	return ok
}

func (r *run) field(ptr jsontext.Pointer) Field {
	segments := segmentsOf(ptr)
	place, _ := walkSegments(r.root, segments, false)
	value, present := lookupSegments(r.data, segments)
	path := strings.Join(segments, ".")

	return Field{
		Path:       path,
		Value:      value,
		Present:    present,
		segments:   segments,
		pointer:    ptr,
		relPattern: path,
		stars:      place.stars,
		typ:        place.typ,
		run:        r,
	}
}

// leftOut reports whether the input leaves out a [Sometimes] that holds
// the field at segments, sometimes being the number of segments that lead to
// each.
func (r *run) leftOut(segments []string, sometimes []int) bool {
	for _, depth := range sometimes {
		if _, present := lookupSegments(r.data, segments[:depth]); !present {
			return true
		}
	}

	return false
}

// absent reports whether the input leaves out, or sends null for, a
// pointer to a struct, slice, or map that holds the field at segments,
// optional being the number of segments that lead to each.
func (r *run) absent(segments []string, optional []int) bool {
	for _, depth := range optional {
		if value, _ := lookupSegments(r.data, segments[:depth]); value == nil {
			return true
		}
	}

	return false
}

// checkOne runs rules on field and returns their failure messages, and
// whether a failure stopped the remaining rules: any failure when bail is
// set, or an implicit rule's failure.
func (r *run) checkOne(ctx context.Context, field Field, rules []Rule, bail, leftOut bool) (messages []string, stopped bool, err error) {
	blank := isBlank(field.Value)
	defaultField := field
	hasDefault := false
	if r.defaultsFromTarget && blank {
		if _, invalid := r.invalidInputs[field.pointer]; !invalid {
			defaultField.Value, hasDefault = r.targetDefaultAt(field.segments)
			defaultField.Present = true
		}
	}
	hasQueryCheck := querycheck.From(ctx) != nil

	for _, rule := range rules {
		if isBail(rule) {
			continue
		}

		implicit := isImplicit(rule)
		if implicit {
			if leftOut {
				continue
			}
			if hasQueryCheck {
				querycheck.RecordImplicit(ctx, field.Path)
			}
		} else if blank {
			// A blank field skips non-implicit rules unless the target holds
			// a default for it. A rule that compares the default only with
			// siblings that hold no value doesn't fail it.
			if !hasDefault {
				continue
			}
			oc := &omittedCheckState{}
			r.omittedCheck = oc
			err := rule.Validate(ctx, defaultField)
			r.omittedCheck = nil
			if err == nil {
				continue
			}
			failures, ok := extractFailures(err)
			if !ok {
				return nil, false, fmt.Errorf("validation: %s: %w", field.Path, err)
			}
			if oc.called && !oc.anyFound {
				continue
			}
			messages = r.appendMessages(messages, defaultField, failures)
			querycheck.Record(ctx, field.Path, oc.submitted)
			if bail {
				return messages, true, nil
			}
			continue
		}

		var reads *[]string
		if hasQueryCheck {
			reads = new([]string)
			r.ruleOtherReads = reads
		}
		err := rule.Validate(ctx, field)
		r.ruleOtherReads = nil
		if err == nil {
			continue
		}
		failures, ok := extractFailures(err)
		if !ok {
			return nil, false, fmt.Errorf("validation: %s: %w", field.Path, err)
		}
		if hasQueryCheck {
			querycheck.RecordDeps(ctx, field.Path, *reads)
		}
		messages = r.appendMessages(messages, field, failures)
		if bail || implicit {
			return messages, true, nil
		}
	}

	return messages, false, nil
}

func (r *run) appendMessages(messages []string, field Field, failures []*Failure) []string {
	for _, failure := range failures {
		messages = append(messages, r.message(field, failure))
	}

	return messages
}

func extractFailures(err error) ([]*Failure, bool) {
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		errs := multi.Unwrap()
		if len(errs) == 0 {
			return nil, false
		}
		out := make([]*Failure, 0, len(errs))
		for _, item := range errs {
			var failure *Failure
			if !errors.As(item, &failure) {
				return nil, false
			}
			out = append(out, failure)
		}

		return out, true
	}

	var failure *Failure
	if !errors.As(err, &failure) {
		return nil, false
	}

	return []*Failure{failure}, true
}

func isImplicit(rule Rule) bool {
	implicit, ok := rule.(interface{ Implicit() bool })

	return ok && implicit.Implicit()
}

func isBail(rule Rule) bool {
	bail, ok := rule.(interface{ Bail() bool })

	return ok && bail.Bail()
}

func isBlank(value any) bool {
	if value == nil {
		return true
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text) == ""
	}
	if rv := reflect.ValueOf(value); rv.Kind() == reflect.String {
		return strings.TrimSpace(rv.String()) == ""
	}

	return false
}

// withFiles returns the input with each upload at its path, so rules see
// files as they see other values.
func withFiles(in Input, root reflect.Type) map[string]any {
	if len(in.Files) == 0 {
		if in.Data == nil {
			return map[string]any{}
		}
		return in.Data
	}

	data := dot.Clone(in.Data)
	for _, ptr := range slices.Sorted(maps.Keys(in.Files)) {
		files := in.Files[ptr]
		if len(files) == 0 {
			continue
		}
		segments := segmentsOf(ptr)
		place, _ := walkSegments(root, segments, false)
		var value any = files[0]
		if len(files) > 1 || kindOfType(place.typ) == List {
			list := make([]any, len(files))
			for i, file := range files {
				list[i] = file
			}
			value = list
		}
		data = setAt(data, segments, value).(map[string]any)
	}

	return data
}

// setAt stores value at segments in node without discarding sibling fields or
// elements of existing slices. When a slice receives an out-of-bounds or
// non-numeric key, it becomes a map carrying its existing indexed items.
func setAt(node any, segments []string, value any) any {
	if len(segments) == 0 {
		return value
	}

	key, rest := segments[0], segments[1:]
	if list, ok := node.([]any); ok {
		if index, err := strconv.Atoi(key); err == nil && index >= 0 && index < len(list) && strconv.Itoa(index) == key {
			list[index] = setAt(list[index], rest, value)
			return list
		}
		fields := make(map[string]any, len(list)+1)
		for i, item := range list {
			fields[strconv.Itoa(i)] = item
		}
		fields[key] = setAt(nil, rest, value)
		return fields
	}

	fields, ok := node.(map[string]any)
	if !ok {
		fields = map[string]any{}
	}
	fields[key] = setAt(fields[key], rest, value)

	return fields
}

func (r *run) ordered(failed map[jsontext.Pointer][]string) Errors {
	if len(failed) == 0 {
		return nil
	}

	type entry struct {
		ptr  jsontext.Pointer
		segs []string
		key  []part
	}
	entries := make([]entry, 0, len(failed))
	if len(failed) == 1 {
		for ptr := range failed {
			entries = append(entries, entry{ptr: ptr, segs: segmentsOf(ptr)})
		}
	} else {
		for ptr := range failed {
			segs := segmentsOf(ptr)
			place, _ := walkSegments(r.root, segs, true)
			entries = append(entries, entry{ptr: ptr, segs: segs, key: place.key})
		}
		slices.SortFunc(entries, func(a, b entry) int {
			return cmp.Or(compareKeys(a.key, b.key), strings.Compare(string(a.ptr), string(b.ptr)))
		})
	}

	fields := make(Errors, 0, len(entries))
	seen := make(map[string]int, len(entries))
	bytes := 0
	for _, e := range entries {
		var path string
		if len(e.segs) == 1 {
			path = e.segs[0]
		} else {
			path = strings.Join(e.segs, ".")
		}
		idx, exists := seen[path]
		if !exists && errorsFull(len(fields), bytes) {
			break
		}
		for _, message := range failed[e.ptr] {
			if !exists {
				idx = len(fields)
				seen[path] = idx
				fields = append(fields, FieldError{Field: path, Messages: []string{message}})
				bytes += len(path) + len(message)
				exists = true
				continue
			}
			// A field shows each message once, as in Laravel, even when two
			// rules or two keys give it the same one.
			if !slices.Contains(fields[idx].Messages, message) {
				fields[idx].Messages = append(fields[idx].Messages, message)
				bytes += len(message)
			}
		}
	}

	return fields
}
