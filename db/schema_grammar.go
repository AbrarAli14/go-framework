package db

import (
	"fmt"
	"strconv"
	"strings"
)

// The SQL each database gets for a blueprint, following the column types and
// statements of Laravel's schema grammars.

func (b *Blueprint) mysql() bool {
	return b.dialect == MySQL || b.dialect == MariaDB
}

func (b *Blueprint) quote(identifier string) string {
	return b.dialect.Quote(identifier)
}

// createSQL returns the statements that create the table: the create table
// statement, then its indexes, foreign keys, and comments.
func (b *Blueprint) createSQL() ([]string, error) {
	var definitions []string
	for _, command := range b.commands {
		if command.kind != addColumn {
			continue
		}
		definition, err := b.columnSQL(command.column)
		if err != nil {
			return nil, err
		}
		definitions = append(definitions, definition)
	}

	primary := b.primaryKey()
	if b.mysql() && primary != nil {
		definitions = append(definitions, "primary key "+b.algorithm(primary)+"("+quoteAll(b.dialect, primary.columns)+")")
	}
	for _, command := range b.commands {
		if command.kind == addCheck {
			definitions = append(definitions, b.checkSQL(command))
		}
	}
	if b.dialect == SQLite {
		// SQLite can't add a foreign key or a primary key to a table that
		// exists, so the create table statement holds them.
		for _, command := range b.commands {
			if command.kind == addForeign {
				definitions = append(definitions, b.foreignKeySQL(command.foreign))
			}
		}
		if primary != nil {
			definitions = append(definitions, "primary key ("+quoteAll(b.dialect, primary.columns)+")")
		}
	}

	create := "create table "
	if b.temporary {
		create = "create temporary table "
	}
	sql := create + b.quote(b.table) + " (" + strings.Join(definitions, ", ") + ")"
	if b.mysql() {
		sql += b.mysqlTableOptions()
	}
	statements := []string{sql}

	for _, command := range b.commands {
		switch {
		case command.kind == addColumn:
			statements = append(statements, b.columnExtras(command.column)...)
		case command.kind == addIndex && command.index.kind == primaryIndex && b.dialect != Postgres:
		case command.kind == addForeign && b.dialect == SQLite:
		case command.kind == tableComment, command.kind == addCheck:
		default:
			more, err := b.alterSQL(command)
			if err != nil {
				return nil, err
			}
			statements = append(statements, more...)
		}
	}
	if b.comment != nil && b.dialect == Postgres {
		statements = append(statements, "comment on table "+b.quote(b.table)+" is "+b.literal(*b.comment))
	}

	return statements, nil
}

func (b *Blueprint) mysqlTableOptions() string {
	var options string
	if b.charset != "" {
		options += " default character set " + b.charset
	}
	if b.collation != "" {
		options += " collate " + b.literal(b.collation)
	}
	if b.engine != "" {
		options += " engine = " + b.engine
	}
	if b.comment != nil {
		options += " comment = " + b.literal(*b.comment)
	}

	return options
}

func (b *Blueprint) primaryKey() *Index {
	for _, command := range b.commands {
		if command.kind == addIndex && command.index.kind == primaryIndex {
			return command.index
		}
	}

	return nil
}

// alterSQL returns the statements for one command of [SchemaBuilder.Alter] on
// PostgreSQL, MySQL, and MariaDB, and for the commands SQLite makes in
// place.
func (b *Blueprint) alterSQL(command *schemaCommand) ([]string, error) {
	table := b.quote(b.table)

	switch command.kind {
	case addColumn:
		definition, err := b.columnSQL(command.column)
		if err != nil {
			return nil, err
		}
		add := "alter table " + table + " add column "
		if b.mysql() {
			add = "alter table " + table + " add "
		}

		add += definition + algorithmSQL(b.dialect, command.column.instant, command.column.lock)

		return append([]string{add}, b.columnExtras(command.column)...), nil
	case changeColumn:
		return b.changeSQL(command.column)
	case renameColumn:
		return []string{"alter table " + table + " rename column " + b.quote(command.name) + " to " + b.quote(command.to)}, nil
	case dropColumn:
		drop := "drop column "
		if b.mysql() {
			drop = "drop "
		}
		parts := make([]string, len(command.columns))
		for i, column := range command.columns {
			parts[i] = drop + b.quote(column)
		}

		return []string{"alter table " + table + " " + strings.Join(parts, ", ") + algorithmSQL(b.dialect, command.instant, command.lock)}, nil
	case addIndex:
		return b.indexSQL(command.index)
	case addForeign:
		return []string{"alter table " + table + " add " + b.foreignKeySQL(command.foreign) + algorithmSQL(b.dialect, false, command.foreign.lock)}, nil
	case dropPrimary:
		if b.mysql() {
			return []string{"alter table " + table + " drop primary key"}, nil
		}

		return []string{"alter table " + table + " drop constraint " + b.quote(b.table+"_pkey")}, nil
	case dropIndex:
		switch {
		case b.mysql():
			return []string{"alter table " + table + " drop index " + b.quote(command.name)}, nil
		case b.dialect == Postgres && command.index.kind == uniqueIndex:
			return []string{"alter table " + table + " drop constraint " + b.quote(command.name)}, nil
		}

		return []string{"drop index " + b.quote(command.name)}, nil
	case dropForeign:
		if b.mysql() {
			return []string{"alter table " + table + " drop foreign key " + b.quote(command.name)}, nil
		}

		return []string{"alter table " + table + " drop constraint " + b.quote(command.name)}, nil
	case renameIndex:
		if b.mysql() {
			return []string{"alter table " + table + " rename index " + b.quote(command.name) + " to " + b.quote(command.to)}, nil
		}

		return []string{"alter index " + b.quote(command.name) + " rename to " + b.quote(command.to)}, nil
	case addCheck:
		return []string{"alter table " + table + " add " + b.checkSQL(command)}, nil
	case dropCheck:
		if b.dialect == MySQL {
			return []string{"alter table " + table + " drop check " + b.quote(command.name)}, nil
		}

		return []string{"alter table " + table + " drop constraint " + b.quote(command.name)}, nil
	case tableComment:
		switch b.dialect {
		case Postgres:
			return []string{"comment on table " + table + " is " + b.literal(*b.comment)}, nil
		case MySQL, MariaDB:
			return []string{"alter table " + table + " comment = " + b.literal(*b.comment)}, nil
		}

		return nil, nil
	}

	return nil, fmt.Errorf("db: the schema command %d has no SQL", command.kind)
}

// columnExtras returns the statements a new column needs after the one that
// adds it: its comment on PostgreSQL, and its starting value.
func (b *Blueprint) columnExtras(c *Column) []string {
	var statements []string
	if c.comment != nil && b.dialect == Postgres {
		statements = append(statements, "comment on column "+b.quote(b.table)+"."+b.quote(c.name)+" is "+b.literal(*c.comment))
	}
	if c.autoIncrement && c.startingValue != 0 {
		value := strconv.FormatInt(c.startingValue, 10)
		switch b.dialect {
		case Postgres:
			statements = append(statements, "select setval(pg_get_serial_sequence("+b.literal(b.quote(b.table))+", "+b.literal(c.name)+"), "+value+", false)")
		case MySQL, MariaDB:
			statements = append(statements, "alter table "+b.quote(b.table)+" auto_increment = "+value)
		}
	}

	return statements
}

// changeSQL returns the statements that change a column to its new
// definition. MySQL redefines the column, and PostgreSQL changes its type,
// nullability, and default one by one.
func (b *Blueprint) changeSQL(c *Column) ([]string, error) {
	table := b.quote(b.table)
	if b.mysql() {
		definition, err := b.columnSQL(c)
		if err != nil {
			return nil, err
		}

		return []string{"alter table " + table + " modify " + definition + algorithmSQL(b.dialect, c.instant, c.lock)}, nil
	}

	if c.generated() {
		return nil, fmt.Errorf("db: PostgreSQL can't change `%s` to a generated column: drop the column and add it again", c.name)
	}

	// An enum's check can't follow the type in alter column, so the check
	// that PostgreSQL named for the column is replaced instead.
	columnType := b.columnType(c)
	check := b.quote(b.table + "_" + c.name + "_check")
	if c.kind == enumColumn {
		columnType = "varchar(255)"
	}

	alter := "alter column " + b.quote(c.name) + " "
	kind := "type " + columnType + b.collate(c)
	if c.using != "" {
		kind += " using " + c.using
	}
	changes := []string{alter + kind, "drop constraint if exists " + check}
	if c.kind == enumColumn {
		changes = append(changes, "add constraint "+check+" "+b.enumCheck(c))
	}
	if c.nullable {
		changes = append(changes, alter+"drop not null")
	} else {
		changes = append(changes, alter+"set not null")
	}
	switch value, ok, err := b.defaultSQL(c); {
	case err != nil:
		return nil, err
	case ok:
		changes = append(changes, alter+"set default "+value)
	case !c.autoIncrement:
		changes = append(changes, alter+"drop default")
	}

	comment := "NULL"
	if c.comment != nil {
		comment = b.literal(*c.comment)
	}

	return []string{
		"alter table " + table + " " + strings.Join(changes, ", "),
		"comment on column " + table + "." + b.quote(c.name) + " is " + comment,
	}, nil
}

func (b *Blueprint) indexSQL(index *Index) ([]string, error) {
	table, name, columns := b.quote(b.table), b.quote(index.name), quoteAll(b.dialect, index.columns)

	if b.mysql() {
		kind := map[indexKind]string{primaryIndex: "primary key", uniqueIndex: "unique " + name, plainIndex: "index " + name, fullTextIndex: "fulltext " + name, spatialIndex: "spatial index " + name, vectorIndex: "vector index " + name}[index.kind]
		sql := "alter table " + table + " add " + kind + " " + b.algorithm(index) + "(" + columns + ")"
		if index.kind == vectorIndex {
			sql += " distance=cosine"
		}
		sql += algorithmSQL(b.dialect, false, index.lock)

		return []string{sql}, nil
	}

	if index.kind == primaryIndex {
		return []string{"alter table " + table + " add primary key (" + columns + ")"}, nil
	}

	if b.dialect == SQLite {
		create := "create index "
		if index.kind == uniqueIndex {
			create = "create unique index "
		}

		return []string{create + name + " on " + table + " (" + columns + ")"}, nil
	}

	concurrently := ""
	if index.online {
		concurrently = "concurrently "
	}
	using := ""
	if index.algorithm != "" {
		using = " using " + index.algorithm
	}
	switch index.kind {
	case plainIndex:
		return []string{"create index " + concurrently + name + " on " + table + using + " (" + columns + ")"}, nil
	case spatialIndex:
		return []string{"create index " + concurrently + name + " on " + table + " using gist (" + columns + ")"}, nil
	case vectorIndex:
		return []string{"create index " + concurrently + name + " on " + table + " using hnsw (" + columns + " vector_cosine_ops)"}, nil
	case fullTextIndex:
		language, err := searchLanguage(index.language)
		if err != nil {
			return nil, err
		}
		vector := tsvector(b.dialect, language, index.columns)

		return []string{"create index " + concurrently + name + " on " + table + " using gin ((" + vector + "))"}, nil
	}

	// A unique index is a constraint on PostgreSQL, so DropUnique drops the
	// constraint. Building it concurrently or with an algorithm takes an
	// index first, which the constraint then uses.
	if index.online || index.algorithm != "" {
		return []string{
			"create unique index " + concurrently + name + " on " + table + using + " (" + columns + ")",
			"alter table " + table + " add constraint " + name + " unique using index " + name,
		}, nil
	}

	return []string{"alter table " + table + " add constraint " + name + " unique (" + columns + ")"}, nil
}

// algorithm returns MySQL's using clause for an index, with a space after
// it.
func (b *Blueprint) algorithm(index *Index) string {
	if index.algorithm == "" {
		return ""
	}

	return "using " + index.algorithm + " "
}

func (b *Blueprint) foreignKeySQL(fk *ForeignKey) string {
	sql := "constraint " + b.quote(fk.name) + " foreign key (" + quoteAll(b.dialect, fk.columns) + ") references " +
		b.quote(fk.on) + " (" + quoteAll(b.dialect, fk.references) + ")"
	if fk.onDelete != "" {
		sql += " on delete " + fk.onDelete
	}
	if fk.onUpdate != "" {
		sql += " on update " + fk.onUpdate
	}
	if fk.deferrable && !b.mysql() {
		sql += " deferrable"
	}

	return sql
}

func (b *Blueprint) checkSQL(command *schemaCommand) string {
	return "constraint " + b.quote(command.name) + " check (" + command.condition + ")"
}

// columnSQL returns a column's definition: its name, type, and modifiers.
func (b *Blueprint) columnSQL(c *Column) (string, error) {
	sql := b.quote(c.name) + " " + b.columnType(c)

	defaultValue, hasDefault, err := b.defaultSQL(c)
	if err != nil {
		return "", err
	}
	if c.generated() {
		hasDefault = false
	}

	switch b.dialect {
	case Postgres:
		sql += b.collate(c) + nullability(c, true)
		if hasDefault {
			sql += " default " + defaultValue
		}
		sql += b.generatedSQL(c)
		if c.autoIncrement && c.kind.isInteger() && !c.change && b.primaryKey() == nil {
			sql += " primary key"
		}
	case MySQL, MariaDB:
		if c.unsigned && (c.kind.isInteger() || c.kind == floatColumn || c.kind == doubleColumn || c.kind == decimalColumn) {
			sql += " unsigned"
		}
		if c.charset != "" {
			sql += " character set " + c.charset
		}
		sql += b.collate(c) + b.generatedSQL(c) + nullability(c, !c.generated())
		if hasDefault {
			sql += " default " + defaultValue
		}
		if c.useCurrentOnUpdate {
			sql += " on update " + b.currentTimestamp(c)
		}
		if c.invisible {
			sql += " invisible"
		}
		if c.autoIncrement && c.kind.isInteger() {
			if b.primaryKey() != nil || c.change && !c.primary {
				sql += " auto_increment"
			} else {
				sql += " auto_increment primary key"
			}
		}
		if c.comment != nil {
			sql += " comment " + b.literal(*c.comment)
		}
		if c.after != "" {
			sql += " after " + b.quote(c.after)
		}
		if c.first {
			sql += " first"
		}
	case SQLite:
		if c.autoIncrement && c.kind.isInteger() {
			sql += " primary key autoincrement"
		}
		sql += nullability(c, !c.generated())
		if hasDefault {
			sql += " default " + defaultValue
		}
		sql += b.collate(c) + b.generatedSQL(c)
	}

	return sql, nil
}

func nullability(c *Column, required bool) string {
	switch {
	case c.nullable:
		return " null"
	case required:
		return " not null"
	}

	return ""
}

func (b *Blueprint) collate(c *Column) string {
	switch {
	case c.collation == "":
		return ""
	case b.dialect == Postgres:
		return " collate " + b.quote(c.collation)
	}

	return " collate " + b.literal(c.collation)
}

func (b *Blueprint) generatedSQL(c *Column) string {
	prefix := " as ("
	if b.dialect == Postgres {
		prefix = " generated always as ("
	}
	switch {
	case c.storedAs != "":
		return prefix + c.storedAs + ") stored"
	case c.virtualAs != "" && b.dialect == Postgres:
		return prefix + c.virtualAs + ") virtual"
	case c.virtualAs != "":
		return prefix + c.virtualAs + ")"
	}

	return ""
}

// defaultSQL returns the SQL of a column's default, and whether it has one.
func (b *Blueprint) defaultSQL(c *Column) (string, bool, error) {
	if c.defaultValue == nil && c.useCurrent {
		current := b.currentDefault(c)
		return current, current != "", nil
	}

	var sql string
	switch value := c.defaultValue.(type) {
	case nil:
		return "", false, nil
	case Expr:
		return value.SQL, true, nil
	case bool:
		sql = "'0'"
		if value {
			sql = "'1'"
		}
	case string:
		sql = b.literal(value)
	default:
		sql = b.literal(fmt.Sprint(value))
	}

	// MySQL accepts a default for text, binary, and JSON columns only as an
	// expression.
	if b.mysql() && c.kind >= tinyTextColumn && c.kind <= jsonbColumn && c.kind != enumColumn || b.mysql() && c.kind == binaryColumn {
		sql = "(" + sql + ")"
	}

	return sql, true, nil
}

// currentDefault returns the default that UseCurrent gives a column: the
// current date, time, or year.
func (b *Blueprint) currentDefault(c *Column) string {
	switch c.kind {
	case dateColumn:
		if b.mysql() {
			return "(CURDATE())"
		}

		return "CURRENT_DATE"
	case yearColumn:
		switch b.dialect {
		case Postgres:
			return "EXTRACT(YEAR FROM CURRENT_DATE)"
		case SQLite:
			return "(CAST(strftime('%Y', 'now') AS INTEGER))"
		}

		return "(YEAR(CURDATE()))"
	case dateTimeColumn, timestampColumn:
		return b.currentTimestamp(c)
	}

	return ""
}

func (b *Blueprint) currentTimestamp(c *Column) string {
	if b.mysql() && c.precision > 0 {
		return "CURRENT_TIMESTAMP(" + strconv.Itoa(c.precision) + ")"
	}

	return "CURRENT_TIMESTAMP"
}

// columnType returns the column's type on the blueprint's database.
func (b *Blueprint) columnType(c *Column) string {
	pg, sqlite, mysql := b.dialect == Postgres, b.dialect == SQLite, b.mysql()
	serial := c.autoIncrement && !c.change

	switch c.kind {
	case integerColumn, mediumIntegerColumn:
		switch {
		case pg && serial:
			return "serial"
		case pg, sqlite:
			return "integer"
		case c.kind == mediumIntegerColumn:
			return "mediumint"
		}

		return "int"
	case bigIntegerColumn:
		switch {
		case pg && serial:
			return "bigserial"
		case sqlite:
			return "integer"
		}

		return "bigint"
	case smallIntegerColumn, tinyIntegerColumn:
		switch {
		case pg && serial:
			return "smallserial"
		case pg:
			return "smallint"
		case sqlite:
			return "integer"
		case c.kind == tinyIntegerColumn:
			return "tinyint"
		}

		return "smallint"
	case floatColumn:
		if sqlite {
			return "float"
		}

		return "float(" + strconv.Itoa(c.precision) + ")"
	case doubleColumn:
		if pg {
			return "double precision"
		}

		return "double"
	case decimalColumn:
		if sqlite {
			return "numeric"
		}

		return fmt.Sprintf("decimal(%d, %d)", c.total, c.places)
	case booleanColumn:
		if pg {
			return "boolean"
		}

		return "tinyint(1)"
	case charColumn:
		if sqlite {
			return "varchar"
		}

		return "char(" + strconv.Itoa(c.length) + ")"
	case stringColumn:
		if sqlite {
			return "varchar"
		}

		return "varchar(" + strconv.Itoa(c.length) + ")"
	case tinyTextColumn:
		switch {
		case pg:
			return "varchar(255)"
		case mysql:
			return "tinytext"
		}

		return "text"
	case textColumn:
		return "text"
	case mediumTextColumn:
		if mysql {
			return "mediumtext"
		}

		return "text"
	case longTextColumn:
		if mysql {
			return "longtext"
		}

		return "text"
	case enumColumn:
		switch {
		case mysql:
			return "enum(" + b.enumValues(c) + ")"
		case pg:
			return "varchar(255) " + b.enumCheck(c)
		}

		return "varchar " + b.enumCheck(c)
	case jsonColumn:
		if sqlite {
			return "text"
		}

		return "json"
	case jsonbColumn:
		switch {
		case pg:
			return "jsonb"
		case sqlite:
			return "text"
		}

		return "json"
	case dateColumn:
		return "date"
	case timeColumn, timeTZColumn:
		switch {
		case pg && c.kind == timeTZColumn:
			return "time(" + strconv.Itoa(c.precision) + ") with time zone"
		case pg:
			return "time(" + strconv.Itoa(c.precision) + ") without time zone"
		case mysql && c.precision > 0:
			return "time(" + strconv.Itoa(c.precision) + ")"
		}

		return "time"
	case dateTimeColumn, timestampColumn:
		switch {
		case pg:
			return "timestamp(" + strconv.Itoa(c.precision) + ") without time zone"
		case sqlite:
			return "datetime"
		case c.precision > 0:
			return "datetime(" + strconv.Itoa(c.precision) + ")"
		}

		return "datetime"
	case yearColumn:
		if mysql {
			return "year"
		}

		return "integer"
	case binaryColumn:
		switch {
		case pg:
			return "bytea"
		case mysql && c.length > 0 && c.fixed:
			return "binary(" + strconv.Itoa(c.length) + ")"
		case mysql && c.length > 0:
			return "varbinary(" + strconv.Itoa(c.length) + ")"
		}

		return "blob"
	case uuidColumn:
		switch {
		case pg:
			return "uuid"
		case mysql:
			return "char(36)"
		}

		return "varchar"
	case ulidColumn:
		switch {
		case pg:
			// A ULID parameter binds as text, and PostgreSQL compares a char(26)
			// column against text as text, which no index on the column serves.
			return "varchar(" + strconv.Itoa(c.length) + ")"
		case sqlite:
			return "varchar"
		}

		return "char(" + strconv.Itoa(c.length) + ")"
	case ipAddressColumn:
		switch {
		case pg:
			return "inet"
		case mysql:
			return "varchar(45)"
		}

		return "varchar"
	case setColumn:
		return "set(" + b.enumValues(c) + ")"
	case geometryColumn:
		return "geometry"
	case geographyColumn:
		switch {
		case pg:
			return "geography(geometry, 4326)"
		case b.dialect == MariaDB:
			return "geometry ref_system_id=4326"
		case mysql:
			return "geometry srid 4326"
		}

		return "geometry"
	case vectorColumn:
		return "vector(" + strconv.Itoa(c.length) + ")"
	case macAddressColumn:
		switch {
		case pg:
			return "macaddr"
		case mysql:
			return "varchar(17)"
		}

		return "varchar"
	}

	return ""
}

func (b *Blueprint) enumValues(c *Column) string {
	values := make([]string, len(c.values))
	for i, value := range c.values {
		values[i] = b.literal(value)
	}

	return strings.Join(values, ", ")
}

func (b *Blueprint) enumCheck(c *Column) string {
	return "check (" + b.quote(c.name) + " in (" + b.enumValues(c) + "))"
}

// literal returns text as a quoted SQL string. MySQL reads a backslash in a
// string as an escape, so it gets one too.
func (b *Blueprint) literal(text string) string {
	if b.mysql() {
		text = strings.ReplaceAll(text, `\`, `\\`)
	}

	return "'" + strings.ReplaceAll(text, "'", "''") + "'"
}
