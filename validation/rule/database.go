package rule

import (
	"context"
	"slices"

	"go.laravel.com/db"
	"go.laravel.com/internal/dbrule"
	"go.laravel.com/internal/scalar"
	"go.laravel.com/validation"
)

// Unique fails when table already contains a row whose column matches the
// field's value, such as an email address that is already registered:
//
//	rule.Field(&f.Email, rule.Required, rule.Email, rule.Unique("users", "email"))
//
// For tables backed by a model, use [go.laravel.com/model.Unique] instead.
//
// The query runs against the database connection attached to the validation
// context (which r.Validate sets to the request). Comparisons use the column's
// database collation, so a case-insensitive MySQL column treats
// "Taylor@example.com" and "taylor@example.com" as equal, while PostgreSQL
// compares strings strictly by default.
//
// Because Unique checks the table before the handler writes to it, two
// concurrent requests with the same value can both pass validation. Back the
// column with a unique index and translate constraint violations with
// [db.IsUniqueViolation]:
//
//	_, err := db.Table("users").InsertGetID(r, db.Values{"email": form.Email})
//	if db.IsUniqueViolation(err) {
//		return web.Invalid("email", "The email has already been taken.")
//	}
func Unique(table, column string) UniqueRule {
	return UniqueRule{lookup: lookup{table: table, column: column}}
}

// UniqueRule is the [validation.Rule] returned by [Unique].
type UniqueRule struct {
	lookup
	ignore any
}

// Ignore excludes the row whose id column equals id from the uniqueness check,
// such as allowing a user to save their profile without changing their own
// email address:
//
//	rule.Field(&f.Email, rule.Required, rule.Email, rule.Unique("users", "email").Ignore(user.ID))
//
// Passing nil or a typed nil pointer ignores no rows.
func (u UniqueRule) Ignore(id any) UniqueRule {
	if scalar.IsNil(id) {
		u.ignore = nil

		return u
	}
	u.ignore = id

	return u
}

// IgnoreCase makes the uniqueness check compare text without regard to case,
// using lower(column) = lower(value) across PostgreSQL, MySQL, and SQLite:
//
//	rule.Field(&f.Username, rule.Required, rule.Unique("users", "username").IgnoreCase())
func (u UniqueRule) IgnoreCase() UniqueRule {
	u.ignoreCase = true

	return u
}

// Where restricts the uniqueness check to rows where column equals value, or
// where column is NULL when value is nil:
//
//	rule.Unique("members", "email").Where("team_id", teamID)
func (u UniqueRule) Where(column string, value any) UniqueRule {
	u.lookup = u.where(column, value)

	return u
}

// WhereGroup restricts the uniqueness check to rows matching the grouped query
// conditions built by filter, for predicates that [UniqueRule.Where] cannot
// express:
//
//	rule.Unique("members", "email").WhereGroup(func(q *db.Query) *db.Query {
//		return q.Where("role", "<>", "guest").OrWhereNull("left_at")
//	})
//
// Conditions are wrapped in parentheses so OrWhere clauses stay scoped to the
// group.
func (u UniqueRule) WhereGroup(filter func(q *db.Query) *db.Query) UniqueRule {
	u.lookup = u.whereGroup(filter)

	return u
}

// Message returns a copy of u that reports text when validation fails.
func (u UniqueRule) Message(text string) UniqueRule {
	u.message = text

	return u
}

// Validate queries the database and returns a [validation.Failure] if a
// matching row already exists, or any database query error.
func (u UniqueRule) Validate(ctx context.Context, f validation.Field) error {
	l := u.lookup
	if !scalar.IsNil(u.ignore) {
		l = l.whereGroup(func(q *db.Query) *db.Query { return q.Where("id", "<>", u.ignore) })
	}

	return l.check(ctx, f, "unique", true)
}

// Exists requires table to contain a row whose column matches the field's
// value, such as confirming a chosen team exists:
//
//	rule.Field(&f.TeamID, rule.Required, rule.Exists("teams", "id"))
//
// For tables backed by a model, use [go.laravel.com/model.Exists] instead.
//
// When validating elements of a list with [Each], Exists runs one query per
// item. Pair it with [Max] to bound list length and [Bail] to stop after the
// first failure.
func Exists(table, column string) ExistsRule {
	return ExistsRule{lookup{table: table, column: column}}
}

// ExistsRule is the [validation.Rule] returned by [Exists].
type ExistsRule struct {
	lookup
}

// Where restricts the existence check to rows where column equals value, or
// where column is NULL when value is nil:
//
//	rule.Exists("categories", "id").Where("archived_at", nil)
func (e ExistsRule) Where(column string, value any) ExistsRule {
	e.lookup = e.where(column, value)

	return e
}

// WhereGroup restricts the existence check to rows matching the grouped query
// conditions built by filter, for predicates that [ExistsRule.Where] cannot
// express:
//
//	rule.Exists("categories", "id").WhereGroup(func(q *db.Query) *db.Query {
//		return q.Where("visibility", "=", "public").OrWhere("owner_id", "=", userID)
//	})
//
// Conditions are wrapped in parentheses so OrWhere clauses stay scoped to the
// group.
func (e ExistsRule) WhereGroup(filter func(q *db.Query) *db.Query) ExistsRule {
	e.lookup = e.whereGroup(filter)

	return e
}

// Message returns a copy of e that reports text when validation fails.
func (e ExistsRule) Message(text string) ExistsRule {
	e.message = text

	return e
}

// Validate queries the database and returns a [validation.Failure] if no
// matching row exists, or any database query error.
func (e ExistsRule) Validate(ctx context.Context, f validation.Field) error {
	return e.check(ctx, f, "exists", false)
}

// lookup is the query that Unique and Exists share.
type lookup struct {
	table, column string
	message       string
	ignoreCase    bool
	filters       []func(q *db.Query) *db.Query
}

func (l lookup) where(column string, value any) lookup {
	return l.whereGroup(func(q *db.Query) *db.Query {
		if scalar.IsNil(value) {
			return q.WhereNull(column)
		}

		return q.Where(column, "=", value)
	})
}

func (l lookup) whereGroup(filter func(q *db.Query) *db.Query) lookup {
	l.filters = append(slices.Clip(l.filters), filter)

	return l
}

// check fails the field with rule when a row whose column holds the field's
// value exists, or doesn't, as failIfFound says. A list, an object, or an
// upload has no value to compare with a column, so it always fails.
func (l lookup) check(ctx context.Context, f validation.Field, rule string, failIfFound bool) error {
	value, ok := dbrule.QueryValue(f)
	if !ok {
		return &validation.Failure{Rule: rule, Message: l.message}
	}

	var q *db.Query
	if l.ignoreCase {
		q = db.Table(l.table).WhereGroupOn(func(conn *db.DB, inner *db.Query) *db.Query {
			return inner.WhereRaw("lower("+conn.Dialect().Quote(l.column)+") = lower(?)", value)
		})
	} else {
		q = db.Table(l.table).Where(l.column, "=", value)
	}
	for _, filter := range l.filters {
		q = q.WhereGroup(filter)
	}
	found, err := q.Exists(ctx)
	if err != nil || found != failIfFound {
		return err
	}

	return &validation.Failure{Rule: rule, Message: l.message}
}
