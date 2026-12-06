// Package querycheck carries omitted-default conflict attribution from package
// validation back to web.Request.QueryInto without exposing query-stripping
// plumbing in validation's public API.
package querycheck

import (
	"context"
	"slices"
)

type key struct{}

// Tracker records omitted-default conflict attribution, failing cross-field
// dependencies, and evaluated implicit presence rules for web.Request.QueryInto.
type Tracker struct {
	Conflicts map[string][]string
	Deps      map[string][]string
	Implicit  map[string]bool
}

// With attaches a new [Tracker] to ctx and returns both.
func With(ctx context.Context) (context.Context, *Tracker) {
	t := &Tracker{}

	return context.WithValue(ctx, key{}, t), t
}

// From returns the [Tracker] attached to ctx, or nil if none is present.
func From(ctx context.Context) *Tracker {
	t, _ := ctx.Value(key{}).(*Tracker)

	return t
}

// Record associates field with the submitted sibling paths that contributed to
// an omitted-default validation failure when ctx carries a [Tracker].
func Record(ctx context.Context, field string, others []string) {
	if t := From(ctx); t != nil {
		t.Conflicts = merge(t.Conflicts, field, others)
	}
}

// RecordDeps associates a failing field with the sibling paths read through
// validation.Field.Other by the failing rule when ctx carries a [Tracker].
func RecordDeps(ctx context.Context, field string, others []string) {
	if t := From(ctx); t != nil && len(others) > 0 {
		t.Deps = merge(t.Deps, field, others)
	}
}

// merge adds the others that paths doesn't hold yet to field's paths.
func merge(paths map[string][]string, field string, others []string) map[string][]string {
	if paths == nil {
		paths = map[string][]string{}
	}
	existing := paths[field]
	for _, other := range others {
		if !slices.Contains(existing, other) {
			existing = append(existing, other)
		}
	}
	paths[field] = existing

	return paths
}

// RecordImplicit records that field had an active implicit rule evaluated.
func RecordImplicit(ctx context.Context, field string) {
	t := From(ctx)
	if t == nil {
		return
	}
	if t.Implicit == nil {
		t.Implicit = map[string]bool{}
	}
	t.Implicit[field] = true
}
