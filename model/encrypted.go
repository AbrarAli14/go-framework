package model

import (
	"fmt"
	"maps"
	"reflect"

	"go.laravel.com/crypt"
	"go.laravel.com/db"
)

var encryptedType = reflect.TypeFor[interface {
	Decrypt(*crypt.Encrypter, string) error
}]()

// isEncrypted reports whether t is a [crypt.Encrypted] or a pointer to one.
func isEncrypted(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	return reflect.PointerTo(t).Implements(encryptedType)
}

// encrypting returns values with the plain value of each encrypted column,
// such as a string for a crypt.Encrypted[string] field, in the field's
// type, so that the write encrypts it.
func (s *schema) encrypting(values db.Values) (db.Values, error) {
	encrypted, cloned := values, false
	for _, f := range s.fields {
		value, ok := values[f.Column]
		if _, expr := value.(db.Expr); !ok || value == nil || expr || reflect.TypeOf(value) == f.typ || !isEncrypted(f.typ) {
			continue
		}
		filled := reflect.New(f.typ).Elem()
		if err := assign(filled, value); err != nil {
			return nil, fmt.Errorf("model: %s's %s column is a %s, which the value can't fill: %w", s.name, f.Column, f.typ, err)
		}
		if !cloned {
			encrypted, cloned = maps.Clone(values), true
		}
		encrypted[f.Column] = filled.Interface()
	}

	return encrypted, nil
}

// fillEncrypted sets field, a [crypt.Encrypted], to hold the plain value. It
// reports false when field isn't encrypted.
func fillEncrypted(field reflect.Value, value any) (bool, error) {
	if !isEncrypted(field.Type()) {
		return false, nil
	}

	return true, assign(field.FieldByName("Value"), value)
}
