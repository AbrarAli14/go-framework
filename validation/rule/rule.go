// Package rule provides the built-in validation rules used in a form's Rules
// method with [validation.For] and [Field]:
//
//	func (f *StorePost) Rules() validation.Rules {
//		return validation.For(f,
//			rule.Field(&f.Title, rule.Required, rule.Max(100)),
//			rule.Field(&f.Status, rule.Required, rule.In("draft", "published")),
//		)
//	}
//
// Rules other than implicit presence rules (such as [Required] and [Present])
// skip fields that are missing, null, or blank. Size rules such as [Min] and
// [Max] measure each field by its Go type: Unicode characters for strings,
// numeric value for numbers, item count for slices and maps, and kilobytes for
// uploaded files. Use [When] for conditional rules, [Each] for elements of a
// slice or map, [Func] for one-off custom checks, [Bail] to stop on a field's
// first failure, and [Unique] or [Exists] for database checks.
package rule

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.laravel.com/internal/dot"
	"go.laravel.com/validation"
)

func init() {
	dot.RuleSkipResolve = func(r any) bool {
		c, ok := r.(Check)
		return ok && c.otherPtr == nil
	}
}

type sizeOp uint8

const (
	sizeOpNone sizeOp = iota
	sizeOpMin
	sizeOpMax
	sizeOpBetween
	sizeOpEq
)

type stringListOp uint8

const (
	stringListNone stringListOp = iota
	stringListIn
	stringListNotIn
)

// Check is a built-in [validation.Rule] whose error message can be customized
// with [Check.Message].
type Check struct {
	name         string
	implicit     bool
	sizeOp       sizeOp
	boundAKind   numBoundKind
	boundBKind   numBoundKind
	stringListOp stringListOp
	message      string
	otherPtr     any
	otherPath    string
	passes       func(f validation.Field) bool
	passesCtx    func(ctx context.Context, f validation.Field) bool
	passesRef    func(f validation.Field, other string) bool
	replace      func(f validation.Field) map[string]string
	replaceRef   func(f validation.Field, other string) map[string]string
	boundA       uint64
	boundB       uint64
	stringList   []string
}

// Message returns a copy of c that reports text instead of the rule's default
// message when validation fails. Placeholders such as :attribute, :max, and
// :position are still expanded.
func (c Check) Message(text string) Check {
	c.message = text

	return c
}

// Validate checks f against c and returns a [*validation.Failure] when it fails.
func (c Check) Validate(ctx context.Context, f validation.Field) error {
	var ok bool
	switch {
	case c.sizeOp != sizeOpNone:
		ok = c.checkSize(f)
	case c.stringListOp != stringListNone:
		ok = c.checkStringList(f)
	case c.passesRef != nil:
		if c.otherPath == "" && c.otherPtr != nil {
			panic(fmt.Sprintf("validation: rule.%s must be used inside validation.For", c.name))
		}
		ok = c.passesRef(f, c.otherPath)
	case c.passesCtx != nil:
		ok = c.passesCtx(ctx, f)
	default:
		ok = c.passes(f)
	}
	if ok {
		return nil
	}

	failure := &validation.Failure{Rule: c.name, Message: c.message}
	switch {
	case c.sizeOp != sizeOpNone:
		failure.Replace = c.sizeReplace()
	case c.replaceRef != nil:
		failure.Replace = c.replaceRef(f, c.otherPath)
	case c.replace != nil:
		failure.Replace = c.replace(f)
	}

	return failure
}

// Implicit reports whether c runs even when a field is missing, null, or blank.
func (c Check) Implicit() bool {
	return c.implicit
}

// ResolveField resolves any referenced sibling field pointer against the
// enclosing struct during [validation.For].
func (c Check) ResolveField(resolve func(ptr any) string) validation.Rule {
	if c.otherPtr == nil {
		return c
	}
	c.otherPath = resolve(c.otherPtr)
	c.otherPtr = nil

	return c
}

// FieldRules holds the rules, display label, and type-mismatch message for one
// struct field. Build it with [Field] and pass it to [validation.For].
type FieldRules struct {
	ptr     any
	rules   []validation.Rule
	label   string
	invalid string
}

// Field attaches rules to the struct field pointed to by ptr inside
// [validation.For]:
//
//	rule.Field(&f.Title, rule.Required, rule.Max(255))
func Field[T any](ptr *T, rules ...validation.Rule) FieldRules {
	return FieldRules{ptr: ptr, rules: rules}
}

// Label sets the display name used for :attribute (and :other or :date when
// another field compares against this one) in validation error messages.
func (f FieldRules) Label(label string) FieldRules {
	f.label = label

	return f
}

// Invalid sets the error message reported when the submitted input does not fit
// the field's Go type, such as non-numeric text for an int field. Rule failures
// keep their own messages.
func (f FieldRules) Invalid(message string) FieldRules {
	f.invalid = message

	return f
}

// FieldSpec implements [validation.FieldRules].
func (f FieldRules) FieldSpec() (ptr any, rules []validation.Rule, label, invalid string) {
	return f.ptr, f.rules, f.label, f.invalid
}

// EachRule validates every element of a slice, array, or map field inside
// [Field]:
//
//	rule.Field(&f.Tags, rule.Max(10), rule.Each(rule.Required, rule.Max(50), rule.Distinct))
type EachRule struct {
	rules   []validation.Rule
	label   string
	invalid string
}

// Each applies rules to every element of a slice, array, or string-keyed map
// field. Put rules for the list or map itself outside Each, and rules for each
// element inside Each.
func Each(rules ...validation.Rule) EachRule {
	return EachRule{rules: rules}
}

// Label sets the display name used for each item in error messages. Labels may
// use :index and :position for the item's 0-based index or 1-based position.
func (e EachRule) Label(label string) EachRule {
	e.label = label

	return e
}

// Invalid sets the error message reported when a submitted element does not fit
// the slice or map's element Go type.
func (e EachRule) Invalid(message string) EachRule {
	e.invalid = message

	return e
}

// EachSpec returns the item rules, label, and type-mismatch message for
// [validation.For].
func (e EachRule) EachSpec() (rules []validation.Rule, label, invalid string) {
	return e.rules, e.label, e.invalid
}

// Validate panics if Each is evaluated outside [validation.For].
func (EachRule) Validate(context.Context, validation.Field) error {
	panic("validation: rule.Each must be used inside validation.For")
}

// When applies rules only when cond is true, allowing conditional validation
// with ordinary Go expressions:
//
//	rule.Field(&s.Address, rule.When(s.Delivery == "ship", rule.Required))
func When(cond bool, rules ...validation.Rule) validation.Rule {
	if !cond {
		return whenGroup{}
	}

	return whenGroup{rules: slices.Clone(rules)}
}

type whenGroup struct {
	rules []validation.Rule
}

func (whenGroup) Validate(context.Context, validation.Field) error {
	panic("validation: rule.When must be used directly inside validation.For")
}

func (w whenGroup) UnwrapRules() []validation.Rule {
	return w.rules
}

// Message wraps any [validation.Rule] so its failure reports text instead of
// its default message. Built-in rules also provide a .Message(text) method
// directly.
func Message(r validation.Rule, text string) validation.Rule {
	if r == nil {
		return nil
	}
	if each, ok := r.(EachRule); ok {
		each.rules = wrapMessages(each.rules, text)
		return each
	}
	if group, ok := r.(interface{ UnwrapRules() []validation.Rule }); ok {
		return whenGroup{rules: wrapMessages(group.UnwrapRules(), text)}
	}

	return customMessage{inner: r, text: text}
}

func wrapMessages(rules []validation.Rule, text string) []validation.Rule {
	wrapped := make([]validation.Rule, 0, len(rules))
	for _, item := range rules {
		if item == nil {
			continue
		}
		wrapped = append(wrapped, Message(item, text))
	}

	return wrapped
}

type customMessage struct {
	inner validation.Rule
	text  string
}

func (m customMessage) Validate(ctx context.Context, f validation.Field) error {
	err := m.inner.Validate(ctx, f)
	if err == nil {
		return nil
	}
	var failure *validation.Failure
	if errors.As(err, &failure) {
		copyFailure := *failure
		copyFailure.Message = m.text
		return &copyFailure
	}

	return err
}

func (m customMessage) Implicit() bool {
	if imp, ok := m.inner.(interface{ Implicit() bool }); ok {
		return imp.Implicit()
	}

	return false
}

func (m customMessage) Bail() bool {
	if b, ok := m.inner.(interface{ Bail() bool }); ok {
		return b.Bail()
	}

	return false
}

func (m customMessage) ResolveField(resolve func(ptr any) string) validation.Rule {
	if res, ok := m.inner.(interface {
		ResolveField(func(any) string) validation.Rule
	}); ok {
		m.inner = res.ResolveField(resolve)
	}

	return m
}

func fixed(values map[string]string) func(validation.Field) map[string]string {
	return func(validation.Field) map[string]string { return values }
}

func otherLabelRef(f validation.Field, other string) map[string]string {
	return map[string]string{"other": f.Other(other).Label()}
}

// Func adapts a function to a [validation.Rule] for one-off checks specific to
// a single form:
//
//	rule.Field(&f.Username, rule.Func(func(ctx context.Context, field validation.Field) error {
//		if field.String() == "admin" {
//			return field.Fail("The :attribute is reserved.")
//		}
//		return nil
//	}))
type Func func(ctx context.Context, field validation.Field) error

// Validate calls fn with ctx and field.
func (fn Func) Validate(ctx context.Context, field validation.Field) error {
	return fn(ctx, field)
}

// Bail stops evaluating remaining rules on a field after its first failure.
// Other fields still run their rules.
var Bail validation.Rule = bail{}

type bail struct{}

func (bail) Validate(context.Context, validation.Field) error { return nil }
func (bail) Bail() bool                                       { return true }

// Number constrains numeric limits accepted by size rules such as [Min],
// [Max], [Between], [Size], and [MultipleOf], allowing integer and floating-point
// arguments alike.
type Number interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 |
		~float32 | ~float64
}
