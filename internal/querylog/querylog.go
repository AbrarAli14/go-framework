// Package querylog marks the queries that the framework runs over and over
// to wait for work, such as a queue worker's poll, so the debug log leaves
// them out and shows the queries that do work.
package querylog

import "context"

type quietKey struct{}

type mode uint8

const (
	logAll mode = iota
	quiet
	quietWhenEmpty
)

// Quiet returns a copy of ctx whose queries the debug log leaves out. Query
// listeners and tracing still see them.
func Quiet(ctx context.Context) context.Context {
	return context.WithValue(ctx, quietKey{}, quiet)
}

// QuietWhenEmpty returns a copy of ctx whose row-returning queries the debug
// log leaves out only when they return no rows, so an empty poll stays quiet
// while a query that claims work is logged.
func QuietWhenEmpty(ctx context.Context) context.Context {
	return context.WithValue(ctx, quietKey{}, quietWhenEmpty)
}

// IsQuiet reports whether ctx came from [Quiet].
func IsQuiet(ctx context.Context) bool {
	m, _ := ctx.Value(quietKey{}).(mode)

	return m == quiet
}

// IsQuietWhenEmpty reports whether ctx came from [QuietWhenEmpty].
func IsQuietWhenEmpty(ctx context.Context) bool {
	m, _ := ctx.Value(quietKey{}).(mode)

	return m == quietWhenEmpty
}
