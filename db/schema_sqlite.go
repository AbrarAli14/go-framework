package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// SQLite changes few things about a table in place. For the rest, such as
// changing a column or adding a foreign key, Alter rebuilds the table as
// SQLite's guide to schema changes says: it creates the new table, copies
// the rows into it, drops the old one, renames the new one, and creates the
// indexes and triggers again.

// alterSQLite runs the commands that SQLite makes in place as they are, and
// rebuilds the table once for each run of the others.
func (s *SchemaBuilder) alterSQLite(ctx context.Context, b *Blueprint) error {
	if !s.db.InTransaction() {
		return s.db.sqliteWithoutForeignKeys(ctx, true, func(tx *DB) error {
			return tx.Schema().alterSQLite(ctx, b)
		})
	}

	var rebuilding []*schemaCommand
	rebuild := func() error {
		if len(rebuilding) == 0 {
			return nil
		}
		err := s.rebuild(ctx, b, rebuilding)
		rebuilding = nil

		return err
	}

	for _, command := range b.commands {
		if needsRebuild(command) {
			rebuilding = append(rebuilding, command)
			continue
		}
		if err := rebuild(); err != nil {
			return err
		}

		statements, err := s.sqliteInPlace(ctx, b, command)
		if err != nil {
			return err
		}
		if err := s.run(ctx, statements); err != nil {
			return err
		}
	}

	return rebuild()
}

// needsRebuild reports whether SQLite can make the command's change only by
// rebuilding the table.
func needsRebuild(command *schemaCommand) bool {
	switch command.kind {
	case changeColumn, dropColumn, addForeign, dropForeign, dropPrimary, addCheck, dropCheck:
		return true
	case addIndex:
		return command.index.kind == primaryIndex
	case addColumn:
		// ALTER TABLE ADD COLUMN refuses a key, a stored column, a default
		// that isn't a constant, and a not null column without a default,
		// even on an empty table.
		c := command.column
		_, expression := c.defaultValue.(Expr)
		required := !c.nullable && c.defaultValue == nil && !c.useCurrent && !c.generated()

		return c.autoIncrement || c.storedAs != "" || c.useCurrent || expression || required
	}

	return false
}

// sqliteInPlace returns the statements for a command that SQLite makes in
// place. It renames an index by creating it again with its new name.
func (s *SchemaBuilder) sqliteInPlace(ctx context.Context, b *Blueprint, command *schemaCommand) ([]string, error) {
	if command.kind != renameIndex {
		return b.alterSQL(command)
	}

	unique, err := s.db.SelectOne[bool](ctx, "select \"unique\" from pragma_index_list(?) where name = ?", b.table, command.name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("db: `%s` has no index named `%s`", b.table, command.name)
	}
	if err != nil {
		return nil, err
	}
	columns, err := s.db.Select[string](ctx, "select name from pragma_index_info(?) order by seqno", command.name)
	if err != nil {
		return nil, err
	}
	kind := plainIndex
	if unique {
		kind = uniqueIndex
	}
	statements, err := b.indexSQL(&Index{kind: kind, name: command.to, columns: columns})

	return append([]string{"drop index " + b.quote(command.name)}, statements...), err
}

// rebuild rebuilds the table with the commands' changes.
func (s *SchemaBuilder) rebuild(ctx context.Context, b *Blueprint, commands []*schemaCommand) error {
	if err := s.checkRebuildable(ctx, b.table); err != nil {
		return err
	}

	table, err := s.loadSQLiteTable(ctx, b.table)
	if err != nil {
		return err
	}
	for _, command := range commands {
		if err := table.apply(b, command); err != nil {
			return err
		}
	}

	return s.run(ctx, table.rebuildSQL(b))
}

// checkRebuildable fails when foreign key checks are on and another table
// refers to the one to rebuild, since dropping the old table would delete
// or orphan the rows that refer to it. A migration turns the checks off.
func (s *SchemaBuilder) checkRebuildable(ctx context.Context, table string) error {
	enforced, err := s.db.SelectOne[int64](ctx, "pragma foreign_keys")
	if err != nil || enforced == 0 {
		return err
	}

	referencing, err := s.db.Select[string](ctx, "select distinct m.name from sqlite_master m join pragma_foreign_key_list(m.name) f where m.type = 'table' and f.\"table\" = ? collate nocase order by m.name = ? collate nocase", table, table)
	if err != nil || len(referencing) == 0 {
		return err
	}

	return fmt.Errorf("db: SQLite rebuilds `%s` to make this change, which it can't do in a transaction with foreign key checks on while `%s` refers to it: change the table in a migration, which turns the checks off", table, referencing[0])
}

// sqliteTable is a table as its create table statement describes it: the
// column definitions and table constraints, kept as SQL so the rebuild
// copies what it doesn't change as it was written.
type sqliteTable struct {
	name   string
	items  []sqliteItem
	suffix string
	// indexes and triggers are the statements that create them.
	indexes  []sqliteIndex
	triggers []string
}

type sqliteItem struct {
	sql string
	// column is the column's name, or "" for a table constraint.
	column string
	// source is the column the rebuild copies values from, or "" for a new
	// or generated column.
	source string
	// constraint is the table constraint's kind and the columns it names.
	constraint sqliteConstraint
}

type sqliteConstraint struct {
	kind    string
	name    string
	columns []string
}

type sqliteIndex struct {
	sql     string
	columns []string
}

func (s *SchemaBuilder) loadSQLiteTable(ctx context.Context, name string) (*sqliteTable, error) {
	create, err := s.db.SelectOne[string](ctx, "select sql from sqlite_master where type = 'table' and name = ?", name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("db: the table `%s` doesn't exist", name)
	}
	if err != nil {
		return nil, err
	}

	table := &sqliteTable{name: name}
	open, closing := outerParens(create)
	if open < 0 {
		return nil, fmt.Errorf("db: the definition of `%s` can't be read: %s", name, create)
	}
	table.suffix = create[closing+1:]

	generated, err := s.db.Select[string](ctx, "select name from pragma_table_xinfo(?) where hidden in (2, 3)", name)
	if err != nil {
		return nil, err
	}
	for _, part := range splitTopLevel(create[open+1 : closing]) {
		item := sqliteItem{sql: part}
		if constraint, ok := parseConstraint(part); ok {
			item.constraint = constraint
		} else {
			item.column, _ = leadingIdentifier(part)
			if !containsFold(generated, item.column) {
				item.source = item.column
			}
		}
		table.items = append(table.items, item)
	}

	type sqliteIndexRow struct {
		Name string `db:"name"`
		SQL  string `db:"sql"`
	}
	indexes, err := s.db.Select[sqliteIndexRow](ctx, "select name, sql from sqlite_master where type = 'index' and tbl_name = ? and sql is not null", name)
	if err != nil {
		return nil, err
	}
	for _, index := range indexes {
		columns, err := s.db.Select[string](ctx, "select coalesce(name, '') from pragma_index_info(?)", index.Name)
		if err != nil {
			return nil, err
		}
		table.indexes = append(table.indexes, sqliteIndex{sql: index.SQL, columns: columns})
	}

	table.triggers, err = s.db.Select[string](ctx, "select sql from sqlite_master where type = 'trigger' and tbl_name = ? and sql is not null", name)

	return table, err
}

func (t *sqliteTable) apply(b *Blueprint, command *schemaCommand) error {
	switch command.kind {
	case addColumn, changeColumn:
		item := sqliteItem{sql: b.columnSQL(command.column), column: command.column.name}
		if command.kind == addColumn {
			// Table constraints come after every column.
			at := slices.IndexFunc(t.items, func(item sqliteItem) bool { return item.column == "" })
			if at < 0 {
				at = len(t.items)
			}
			t.items = slices.Insert(t.items, at, item)

			return nil
		}

		at := t.column(command.column.name)
		if at < 0 {
			return fmt.Errorf("db: `%s` has no column `%s` to change", t.name, command.column.name)
		}
		if !command.column.generated() {
			item.source = t.items[at].source
		}
		t.items[at] = item
	case dropColumn:
		for _, column := range command.columns {
			at := t.column(column)
			if at < 0 {
				return fmt.Errorf("db: `%s` has no column `%s` to drop", t.name, column)
			}
			t.items = slices.Delete(t.items, at, at+1)
			t.items = slices.DeleteFunc(t.items, func(item sqliteItem) bool { return containsFold(item.constraint.columns, column) })
			t.indexes = slices.DeleteFunc(t.indexes, func(index sqliteIndex) bool { return containsFold(index.columns, column) })
		}
	case addIndex:
		if err := t.dropPrimary(); err != nil {
			return err
		}
		t.items = append(t.items, sqliteItem{sql: "primary key (" + quoteAll(b.dialect, command.index.columns) + ")"})
	case dropPrimary:
		return t.dropPrimary()
	case addForeign:
		t.items = append(t.items, sqliteItem{sql: b.foreignKeySQL(command.foreign)})
	case addCheck:
		t.items = append(t.items, sqliteItem{sql: b.checkSQL(command)})
	case dropForeign, dropCheck:
		kind := "check"
		if command.kind == dropForeign {
			kind = "foreign key"
		}
		at := slices.IndexFunc(t.items, func(item sqliteItem) bool {
			return item.constraint.kind == kind && strings.EqualFold(item.constraint.name, command.name)
		})
		if at < 0 {
			return fmt.Errorf("db: `%s` has no %s named `%s`", t.name, kind, command.name)
		}
		t.items = slices.Delete(t.items, at, at+1)
	}

	return nil
}

func (t *sqliteTable) column(name string) int {
	return slices.IndexFunc(t.items, func(item sqliteItem) bool { return item.column != "" && strings.EqualFold(item.column, name) })
}

func (t *sqliteTable) dropPrimary() error {
	for _, item := range t.items {
		if item.column != "" && containsWord(item.sql, "primary key") {
			return fmt.Errorf("db: the column `%s` of `%s` is its primary key: change the column to give the table another one", item.column, t.name)
		}
	}
	t.items = slices.DeleteFunc(t.items, func(item sqliteItem) bool { return item.constraint.kind == "primary key" })

	return nil
}

func (t *sqliteTable) rebuildSQL(b *Blueprint) []string {
	temporary := b.quote("__temp__" + t.name)
	table := b.quote(t.name)

	definitions := make([]string, len(t.items))
	var columns, sources []string
	for i, item := range t.items {
		definitions[i] = item.sql
		if item.column != "" && item.source != "" {
			columns = append(columns, b.quote(item.column))
			sources = append(sources, b.quote(item.source))
		}
	}

	statements := []string{"create table " + temporary + " (" + strings.Join(definitions, ", ") + ")" + t.suffix}
	if len(columns) > 0 {
		statements = append(statements, "insert into "+temporary+" ("+strings.Join(columns, ", ")+") select "+strings.Join(sources, ", ")+" from "+table)
	}
	// The legacy setting renames the table without checking the views that
	// refer to it, which have no table until the rename.
	statements = append(statements,
		"drop table "+table,
		"pragma legacy_alter_table = on",
		"alter table "+temporary+" rename to "+table,
		"pragma legacy_alter_table = off",
	)
	for _, index := range t.indexes {
		statements = append(statements, index.sql)
	}

	return append(statements, t.triggers...)
}

// sqliteWithoutForeignKeys runs fn in a transaction with SQLite's foreign key
// checks off, on one connection, since the setting is per connection and a
// transaction can't change it. When check is set, the transaction fails if it
// leaves a row that refers to a missing one. A transaction already under way
// runs fn as a savepoint, with the checks as they are.
func (d *DB) sqliteWithoutForeignKeys(ctx context.Context, check bool, fn func(tx *DB) error) error {
	if d.err != nil {
		return d.err
	}
	if d.tx != nil {
		return d.transaction(ctx, fn)
	}

	conn, err := d.pool.Conn(ctx)
	if err != nil {
		return d.wrap("connect", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "pragma foreign_keys = off"); err != nil {
		return d.wrap("pragma foreign_keys = off", err)
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), "pragma foreign_keys = on"); err != nil {
			// The pool mustn't hand out a connection without the checks.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	sqlTx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return d.wrap("begin", err)
	}

	return d.complete(ctx, d.child(transaction{Tx: sqlTx, depth: 1, frame: &frame{}}), func(tx *DB) error {
		if err := fn(tx); err != nil || !check {
			return err
		}

		return tx.checkForeignKeys(ctx)
	})
}

func (d *DB) checkForeignKeys(ctx context.Context) error {
	type fkViolation struct {
		Table  string `db:"table"`
		Parent string `db:"parent"`
	}
	violations, err := d.Select[fkViolation](ctx, "select \"table\", parent from pragma_foreign_key_check")
	if err != nil {
		return err
	}
	if len(violations) == 0 {
		return nil
	}

	return fmt.Errorf("db: the change leaves rows in `%s` that refer to rows missing from `%s`", violations[0].Table, violations[0].Parent)
}

// outerParens returns the positions of the first opening parenthesis outside
// quotes and of the one that closes it.
func outerParens(sql string) (open, closing int) {
	open, depth := -1, 0
	scan(sql, func(i int, c byte) {
		switch c {
		case '(':
			if depth == 0 && open < 0 {
				open = i
			}
			depth++
		case ')':
			depth--
			if depth == 0 && open >= 0 && closing == 0 {
				closing = i
			}
		}
	})
	if closing == 0 {
		return -1, -1
	}

	return open, closing
}

// splitTopLevel splits a table's definitions at the commas outside quotes and
// parentheses.
func splitTopLevel(body string) []string {
	var parts []string
	depth, start := 0, 0
	scan(body, func(i int, c byte) {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(body[start:i]))
				start = i + 1
			}
		}
	})

	return append(parts, strings.TrimSpace(body[start:]))
}

// scan calls fn with each byte of sql that isn't inside a quoted string or
// identifier.
func scan(sql string, fn func(i int, c byte)) {
	var closing byte
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case closing != 0:
			if c == closing {
				closing = 0
			}
		case c == '\'' || c == '"' || c == '`':
			closing = c
		case c == '[':
			closing = ']'
		default:
			fn(i, c)
		}
	}
}

// leadingIdentifier returns the identifier that sql starts with, unquoted,
// and the rest of sql.
func leadingIdentifier(sql string) (string, string) {
	sql = strings.TrimSpace(sql)
	if sql == "" {
		return "", ""
	}

	var closing byte
	switch sql[0] {
	case '"', '`':
		closing = sql[0]
	case '[':
		closing = ']'
	}
	if closing == 0 {
		end := strings.IndexAny(sql, " \t\n(")
		if end < 0 {
			return sql, ""
		}

		return sql[:end], sql[end:]
	}

	var name strings.Builder
	for i := 1; i < len(sql); i++ {
		if sql[i] != closing {
			name.WriteByte(sql[i])
			continue
		}
		if i+1 < len(sql) && sql[i+1] == closing && closing != ']' {
			name.WriteByte(closing)
			i++
			continue
		}

		return name.String(), sql[i+1:]
	}

	return name.String(), ""
}

// parseConstraint reads a table constraint, such as constraint
// "posts_user_id_foreign" foreign key ("user_id") references "users" ("id").
// It reports false for a column definition.
func parseConstraint(sql string) (sqliteConstraint, bool) {
	var constraint sqliteConstraint
	rest := strings.TrimSpace(sql)
	if hasKeyword(rest, "constraint") {
		constraint.name, rest = leadingIdentifier(rest[len("constraint"):])
		rest = strings.TrimSpace(rest)
	}

	for _, kind := range []string{"primary key", "foreign key", "unique", "check"} {
		if !hasKeyword(rest, kind) {
			continue
		}
		constraint.kind = kind
		if kind != "check" {
			if open, closing := outerParens(rest); open >= 0 {
				for _, column := range splitTopLevel(rest[open+1 : closing]) {
					name, _ := leadingIdentifier(column)
					constraint.columns = append(constraint.columns, name)
				}
			}
		}

		return constraint, true
	}

	return constraint, constraint.name != ""
}

// hasKeyword reports whether sql starts with the keyword, in any case, as a
// whole word.
func hasKeyword(sql, keyword string) bool {
	if len(sql) < len(keyword) || !strings.EqualFold(sql[:len(keyword)], keyword) {
		return false
	}

	return len(sql) == len(keyword) || strings.ContainsRune(" \t\n(", rune(sql[len(keyword)]))
}

// containsWord reports whether sql has the words outside quotes, in any
// case.
func containsWord(sql, words string) bool {
	var unquoted strings.Builder
	scan(sql, func(_ int, c byte) { unquoted.WriteByte(c) })

	return strings.Contains(strings.ToLower(unquoted.String()), words)
}

func containsFold(names []string, name string) bool {
	return slices.ContainsFunc(names, func(candidate string) bool { return strings.EqualFold(candidate, name) })
}
