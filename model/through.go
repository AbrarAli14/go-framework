package model

import (
	"fmt"

	"go.laravel.com/db"
)

// hops returns the relationships that r, a through relationship of parent,
// reaches related through: parent's relationship to the intermediate
// model, the intermediate model's schema, and its relationship to related.
// It panics when either isn't a has_one, has_many, morph_one, or
// morph_many relationship without of_many, or the second doesn't read
// related's model.
func (r *relation) hops(parent, related *schema) (first *relation, intermediate *schema, second *relation) {
	first = parent.relation(r.through[0])
	r.checkHop(parent, first)
	intermediate = schemaFor(first.related)
	second = intermediate.relation(r.through[1])
	r.checkHop(intermediate, second)
	if schemaFor(second.related).model != related.model {
		panic(fmt.Sprintf("model: %s.%s reads %s models, but %s's %s reads %s models", r.owner, r.fieldName, related.model, intermediate.name, second.name, second.related))
	}

	return first, intermediate, second
}

// checkHop panics unless hop, a relationship of s, is one that a through
// relationship reaches its rows through.
func (r *relation) checkHop(s *schema, hop *relation) {
	switch hop.kind {
	case hasOne, hasMany, morphOne, morphMany:
		if hop.ofMany == nil {
			return
		}
	}
	panic(fmt.Sprintf("model: %s.%s reaches its models through %s's %s, which is a %s relationship, but a through relationship reaches them through has_one, has_many, morph_one, or morph_many relationships without of_many", r.owner, r.fieldName, s.name, hop.name, hop.kind))
}

const throughAlias = "laravel_through"

// throughBase starts a query of the related rows of r, a through
// relationship: the rows of the intermediate model's relationship, joined
// to the intermediate table, so the parent's key is there to filter by.
// It keeps the intermediate rows that the first relationship holds, and
// the related rows that the second holds.
func (r *relation) throughBase(parent, related *schema) *db.Query {
	first, intermediate, second := r.hops(parent, related)
	k := second.keys(intermediate, related)
	q := second.rows(intermediate, related, nil)
	if intermediate.table == related.table {
		// Alias the intermediate table so joining intermediate -> related on
		// the same table avoids duplicate table names across SQL dialects,
		// isolating any first-hop scope in a subquery against that alias.
		if first.scope != "" {
			mid := applyFirstMorph(db.Table(intermediate.table).Select(intermediate.table+".*"), intermediate.table, first, parent)
			return q.JoinSub(first.scoped(mid, intermediate), throughAlias, throughAlias+"."+k.local, "=", k.remote)
		}
		q = q.Join(intermediate.table+" as "+throughAlias, throughAlias+"."+k.local, "=", k.remote)
		return applyFirstMorph(q, throughAlias, first, parent)
	}

	q = q.Join(intermediate.table, intermediate.table+"."+k.local, "=", k.remote)
	return first.scoped(applyFirstMorph(q, intermediate.table, first, parent), intermediate)
}

func applyFirstMorph(q *db.Query, table string, first *relation, parent *schema) *db.Query {
	if first.kind == morphOne || first.kind == morphMany {
		return q.Where(table+"."+first.morph+"_type", "=", morphNameOf(parent.model))
	}

	return q
}

// readOnly panics when r, a relationship of s, is a through relationship,
// which can't choose the intermediate model that a new related model
// belongs to.
func (r *relation) readOnly(s *schema, operation string) {
	if !r.kind.isThrough() {
		return
	}
	intermediate := schemaFor(s.relation(r.through[0]).related)
	panic(fmt.Sprintf("model: %s writes through %s's %s, but a through relationship only reads: write through %s's %s relationship instead", operation, s.name, r.name, intermediate.name, r.through[1]))
}
