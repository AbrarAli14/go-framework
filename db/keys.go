package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// pageKeys are the columns that ChunkByID and CursorPaginate page by, such
// as posts.id. A page selects each under a reserved name, laravel_key_0 and
// on, so a joined table's column of the same name can't stand in for it,
// and [Query.Get] records each row's values of them, whatever fields the
// row's type has.
type pageKeys struct {
	// columns name each key as the order names it.
	columns []string
	// types are the Go types to read each key as, or nil for the type its
	// driver reads.
	types []reflect.Type
	// rows hold the keys of each row that the page read, in order. A NULL
	// key is nil.
	rows [][]any
}

const keyPrefix = "laravel_key_"

// keyName returns the name a page selects its i-th key under.
func keyName(i int) string {
	return keyPrefix + strconv.Itoa(i)
}

// keyTypes returns the types to read columns as for rows of type t, which
// q reads: the type of the field for each column of q's own table, t itself
// when t scans a single selected column matching that key, or nil otherwise
// so the key reads as its driver reads it.
func keyTypes(q *Query, t reflect.Type, columns []string) []reflect.Type {
	types := make([]reflect.Type, len(columns))
	if scansWhole(t) {
		for i, column := range columns {
			if q.keyReadsScalar(column) {
				types[i] = t
			}
		}
		return types
	}

	fields := Fields(t)
	for i, column := range columns {
		if !q.ownColumn(column) {
			continue
		}
		name := withoutTable(column)
		if f := slices.IndexFunc(fields, func(f Field) bool { return f.Column == name }); f >= 0 {
			types[i] = t.FieldByIndex(fields[f].Index).Type
		}
	}

	return types
}

// keyReadsScalar reports whether q explicitly selects column as its sole
// projected column, meaning a scalar row type represents column itself.
func (q *Query) keyReadsScalar(column string) bool {
	if len(q.columns) != 1 || q.columns[0].name == "" || q.columns[0].wildcard() {
		return false
	}
	source := q.columns[0].source()
	switch {
	case source == column:
		return true
	case qualifier(column) == "" && qualifier(source) != "":
		return q.ownColumn(source) && withoutTable(source) == column
	case qualifier(column) != "" && qualifier(source) == "":
		return q.ownColumn(column) && source == withoutTable(column)
	default:
		return false
	}
}

// ownColumn reports whether column names a column of the table the query
// reads, by its name, its alias, or no table at all.
func (q *Query) ownColumn(column string) bool {
	table := qualifier(column)

	return table == "" || table == q.alias()
}

// keySQL returns the select list's items for the keys, after its columns.
func (k *pageKeys) keySQL(d Dialect) (string, error) {
	var sb strings.Builder
	for i, column := range k.columns {
		sql, err := d.column(column)
		if err != nil {
			return "", err
		}
		sb.WriteString(", " + sql + " as " + d.Quote(keyName(i)))
	}

	return sb.String(), nil
}

// A keyScan reads the key columns of a result set into a page's keys.
type keyScan struct {
	keys *pageKeys
	// at holds the key each column holds, or -1 for a column of the row.
	at    []int
	types []*sql.ColumnType
}

// scanKeys returns the scan of keys' columns among columns, and the
// columns that the row's type reads. It returns a nil scan when there are
// no keys.
func scanKeys(rows *rows, columns []string, keys *pageKeys) (*keyScan, []string, error) {
	if keys == nil {
		return nil, columns, nil
	}
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, err
	}

	s := &keyScan{keys: keys, at: make([]int, len(columns)), types: types}
	var plain []string
	for i, column := range columns {
		s.at[i] = -1
		if n, ok := strings.CutPrefix(column, keyPrefix); ok {
			if k, err := strconv.Atoi(n); err == nil && k < len(keys.columns) {
				s.at[i] = k
				continue
			}
		}
		plain = append(plain, column)
	}

	return s, plain, nil
}

// targets returns a destination for each key column of a row, which add
// records once the row is scanned.
func (s *keyScan) targets() []reflect.Value {
	values := make([]reflect.Value, len(s.keys.columns))
	for i, k := range s.at {
		if k < 0 {
			continue
		}
		t := s.keys.types[k]
		if t == nil {
			t = s.types[i].ScanType()
		}
		if t == nil {
			t = reflect.TypeFor[any]()
		}
		values[k] = reflect.New(t).Elem()
	}

	return values
}

// add records the keys of a scanned row.
func (s *keyScan) add(values []reflect.Value) {
	row := make([]any, len(values))
	for k, v := range values {
		if s.keys.types[k] != nil {
			row[k] = v.Interface()
			continue
		}
		i := slices.Index(s.at, k)
		row[k] = driverKey(v, s.types[i])
	}
	s.keys.rows = append(s.keys.rows, row)
}

// driverKey returns a key that its driver read as the value it binds: text
// as a string, NULL as nil, and a database/sql Null type as its value.
func driverKey(v reflect.Value, column *sql.ColumnType) any {
	value := v.Interface()
	if valuer, ok := value.(driver.Valuer); ok {
		value, _ = valuer.Value()
	}
	var b []byte
	switch v := value.(type) {
	case []byte:
		b = v
	case sql.RawBytes:
		b = v
	default:
		return widened(value)
	}
	if b == nil {
		return nil
	}
	kind := strings.ToUpper(column.DatabaseTypeName())
	if strings.Contains(kind, "BLOB") || strings.Contains(kind, "BINARY") || strings.Contains(kind, "BYTEA") {
		return slices.Clone(b)
	}

	return string(b)
}

// widened returns an integer as an int64 and a float as a float64, as a
// parsed cursor holds them, whatever width the driver read.
func widened(value any) any {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
		return v.Int()
	case reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return int64(v.Uint())
	case reflect.Float32:
		return v.Float()
	}

	return value
}

// rowKeys returns the keys that get recorded for the rows it returned. Get
// records each row that the page reads, so a get that reads the page in
// another way can't page.
func rowKeys[T any](method string, keys *pageKeys, rows []T) ([][]any, error) {
	if len(keys.rows) != len(rows) {
		return nil, fmt.Errorf("db: %s pages by the keys of each row that the page's Get reads, but get returned %d rows for %d that Get read: read the page with Get, and return its rows in order", method, len(rows), len(keys.rows))
	}

	return keys.rows, nil
}
