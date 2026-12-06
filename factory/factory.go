// Package factory builds models populated with realistic fake data for tests
// and database seeders.
//
// A [Factory] wraps a definition function that returns a model with default
// values, and optional state functions that modify those values. Both receive
// a [Faker] whose clock tracks the application's time. Applications typically
// define factories in database/factories:
//
//	var User = factory.New(func(fake *factory.Faker) models.User {
//		return models.User{
//			Name:            fake.Name(),
//			Email:           fake.Unique().Email(),
//			EmailVerifiedAt: new(fake.Now()),
//			Password:        fake.Password(),
//		}
//	})
//
//	func Unverified(_ *factory.Faker, user *models.User) {
//		user.EmailVerifiedAt = nil
//	}
//
// Builder methods such as [Factory.State], [Factory.For], [Factory.Has], and
// [Factory.AfterCreating] return a new [Factory] without mutating the receiver,
// so package-level factories can be shared safely across tests:
//
//	var Post = factory.New(func(fake *factory.Faker) models.Post {
//		return models.Post{Title: fake.Sentence()}
//	}).For("user", User)
//
// [Factory.Create] and [Factory.CreateMany] insert models with model.Create
// inside a transaction using ctx, so hooks, events, and timestamps run as they
// do in application code:
//
//	users, err := factories.User.State(factories.Unverified).CreateMany(ctx, 50)
//
// Factories draw random values from the [Faker] attached to ctx via
// [WithFaker] (set automatically by db:seed and laraveltest). In tests, you
// can call laraveltest's client.Create helper to create models and fail the
// test automatically on error.
package factory

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"go.laravel.com/db"
	"go.laravel.com/model"
)

// Factory builds and persists models of type M from a base definition combined
// with states, sequences, related models, and lifecycle callbacks. Every
// configuration method returns a new Factory and leaves the receiver unchanged,
// making package-level factories safe to share across tests.
type Factory[M any] struct {
	definition func(fake *Faker) M
	states     []func(fake *Faker, m *M)
	sequences  []func(fake *Faker, m *M, i int)
	parents    []parent
	children   []child[M]
	making     []func(m *M)
	after      []func(ctx context.Context, m *M) error
	recycled   pool
}

// A parent is the model, or the factory of the model, that For gives a
// belongs_to or morph_to relationship.
type parent struct {
	relation string
	// model is the parent with an ID, or invalid when factory makes one.
	model   reflect.Value
	factory creator
}

// A child is the work that Has or Attach does once its model is created.
type child[M any] struct {
	// loads are the relationship paths that the work writes, which the
	// created model is loaded with.
	loads  []string
	create func(ctx context.Context, fake *Faker, recycled pool, m *M) error
}

// A creator is a factory of another model type, which For creates a parent
// with.
type creator interface {
	modelType() reflect.Type
	createAny(ctx context.Context, fake *Faker, recycled pool) (any, error)
}

// New creates a [Factory] for model type M using definition to produce each
// model's default attributes.
func New[M any](definition func(fake *Faker) M) *Factory[M] {
	return &Factory[M]{definition: definition}
}

// State returns a new [Factory] that applies states in order after the base
// definition and any previously added states. Each state receives the same
// [Faker] as the definition, so fake.Now follows any time travel in tests:
//
//	func Published(fake *factory.Faker, post *models.Post) {
//		post.PublishedAt = new(fake.Now().AddDate(0, 0, -1))
//	}
//
//	post := client.Create(factories.Post.State(factories.Published))
func (f *Factory[M]) State(states ...func(fake *Faker, m *M)) *Factory[M] {
	g := f.clone()
	g.states = append(g.states, states...)

	return g
}

// Sequence returns a new [Factory] that calls state with the [Faker], each
// model, and its 0-based index in the current creation batch. Use Sequence to
// alternate or vary attributes across records created with [Factory.CreateMany]
// or [Factory.InsertMany]:
//
//	users, err := factories.User.Sequence(func(_ *factory.Faker, user *models.User, i int) {
//		user.IsAdmin = i%2 == 0
//	}).CreateMany(ctx, 10)
func (f *Factory[M]) Sequence(state func(fake *Faker, m *M, i int)) *Factory[M] {
	g := f.clone()
	g.sequences = append(g.sequences, state)

	return g
}

// For returns a new [Factory] that associates each created model with a parent
// through its belongs_to or morph_to relationship. Pass an existing persisted
// model (value or pointer) to share one parent, or pass a [Factory] to create a
// new parent for each model. To share a parent across models created by nested
// factories, use [Factory.Recycle]:
//
//	factories.Post.For("user", user)
//	factories.Post.For("user", factories.User.State(factories.Unverified))
//
// For a morph_to relationship, pass a model or factory whose model implements
// the relationship interface; For sets both the type and ID columns:
//
//	factories.Comment.For("commentable", factories.Video)
//
// The created model stores a copy of its parent in the relationship field.
// Calling For again for the same relationship replaces the previous entry. If a
// state already sets the foreign key directly, For skips creating a parent.
//
// For panics if relation is not a belongs_to or morph_to relationship on M, or
// if of is neither a factory nor a persisted model with a non-zero ID.
func (f *Factory[M]) For(relation string, of any) *Factory[M] {
	model.Associated(new(M), relation)

	p := parent{relation: relation}
	if maker, ok := of.(creator); ok {
		p.factory = maker
	} else {
		p.model = modelValue(of, "For")
	}
	g := f.clone()
	g.parents = append(slices.DeleteFunc(g.parents, func(q parent) bool { return q.relation == relation }), p)

	return g
}

// Has returns a new [Factory] that creates count related child models for each
// model using children, through a has_one, has_many, belongs_to_many,
// morph_one, or morph_many relationship:
//
//	user, err := factories.User.Has("posts", 3, factories.Post).Create(ctx)
//
// For has_one and has_many relationships, Has sets each child's foreign key to
// the parent's primary key before evaluating the child factory's [Factory.For]
// entries, so the child does not create a duplicate parent. The same applies to
// morph_one and morph_many type and key columns. For belongs_to_many
// relationships, Has inserts the join table rows. The created model has its
// children (and their nested relationships) loaded in the relationship field.
//
// Has panics if relation is not a valid relationship from M to R.
func (f *Factory[M]) Has[R any](relation string, count int, children *Factory[R]) *Factory[M] {
	_ = model.Relate(new(M), relation, new(R))

	return f.has(relation, count, children, nil)
}

// HasOne returns a new [Factory] that creates one related model using child for
// a has_one or morph_one relationship, as in [Factory.Has] with count 1:
//
//	user, err := factories.User.HasOne("profile", factories.Profile).Create(ctx)
//
// HasOne panics if relation is not a valid relationship from M to R.
func (f *Factory[M]) HasOne[R any](relation string, child *Factory[R]) *Factory[M] {
	return f.Has(relation, 1, child)
}

// HasWith returns a new [Factory] that creates count related models through a
// belongs_to_many relationship like [Factory.Has], and populates extra join
// table columns for the ith child from values(i):
//
//	factories.Post.HasWith("tags", 2, factories.Tag, func(i int) db.Values {
//		return db.Values{"pinned": i == 0}
//	})
//
// HasWith panics if relation is not a belongs_to_many relationship from M to R.
func (f *Factory[M]) HasWith[R any](relation string, count int, children *Factory[R], values func(i int) db.Values) *Factory[M] {
	_ = model.Relate(new(M), relation, new(R))
	_ = model.AttachWith(context.Background(), new(M), relation, map[any]db.Values{})

	return f.has(relation, count, children, values)
}

func (f *Factory[M]) has[R any](relation string, count int, children *Factory[R], values func(i int) db.Values) *Factory[M] {
	g := f.clone()
	g.children = append(g.children, child[M]{
		loads: append([]string{relation}, prefixed(relation, children.loads())...),
		create: func(ctx context.Context, fake *Faker, recycled pool, m *M) error {
			recycled = recycled.with(children.recycled)
			relate := func(r *R) error { return model.Relate(m, relation, r) }
			for i := range count {
				insert := func(ctx context.Context, r *R) error {
					if values == nil {
						return model.CreateRelated(ctx, m, relation, r)
					}
					return createAttached(ctx, m, relation, r, values(i))
				}
				if _, err := children.create(ctx, fake, recycled, i, nil, relate, insert); err != nil {
					return err
				}
			}

			return nil
		},
	})

	return g
}

// createAttached creates r and links it to m through m's belongs_to_many
// relationship, with values in its join row.
func createAttached[M, R any](ctx context.Context, m *M, relation string, r *R, values db.Values) error {
	if err := model.Create(ctx, r); err != nil {
		return err
	}
	key := reflect.ValueOf(r).Elem().FieldByName("ID").Interface()

	return model.AttachWith(ctx, m, relation, map[any]db.Values{key: values})
}

// Attach returns a new [Factory] that attaches existing related records with
// the given keys or persisted models to each created model through a
// belongs_to_many relationship, using [model.Attach]:
//
//	posts, err := factories.Post.Attach("tags", goTag, laravelTag).CreateMany(ctx, 5)
//	posts, err := factories.Post.Attach("tags", tags...).CreateMany(ctx, 5)
//	posts, err := factories.Post.Attach("tags", goTag.ID, laravelTag.ID).CreateMany(ctx, 5)
func (f *Factory[M]) Attach[K any](relation string, keys ...K) *Factory[M] {
	return f.child(relation, func(ctx context.Context, m *M) error {
		return model.Attach(ctx, m, relation, keys...)
	})
}

// AttachWith returns a new [Factory] that attaches existing related records
// through a belongs_to_many relationship like [Factory.Attach], while setting
// extra join table columns for each key using model.AttachWith.
func (f *Factory[M]) AttachWith[K comparable](relation string, links map[K]db.Values) *Factory[M] {
	return f.child(relation, func(ctx context.Context, m *M) error {
		return model.AttachWith(ctx, m, relation, links)
	})
}

func (f *Factory[M]) child(relation string, create func(ctx context.Context, m *M) error) *Factory[M] {
	g := f.clone()
	g.children = append(g.children, child[M]{
		loads: []string{relation},
		create: func(ctx context.Context, _ *Faker, _ pool, m *M) error {
			return create(ctx, m)
		},
	})

	return g
}

// Recycle returns a new [Factory] that reuses existing models whenever a
// [Factory.For] call on this factory or any nested parent or child factory
// needs a parent of a matching type. Pass persisted model structs, pointers to
// them, or slices of them; when multiple models of a type are provided, one is
// picked at random for each association:
//
//	comments, err := factories.Comment.Recycle(user).CreateMany(ctx, 3)
//
// In this example, every comment and the post created for each comment belong
// to user instead of creating a new user each time.
//
// Recycle panics if any argument is not a persisted model struct (or pointer
// or slice of them) with a non-zero ID.
func (f *Factory[M]) Recycle(models ...any) *Factory[M] {
	g := f.clone()
	for _, m := range models {
		v := reflect.ValueOf(m)
		if v.Kind() != reflect.Slice {
			g.recycled = append(g.recycled, modelValue(m, "Recycle"))
			continue
		}
		for i := range v.Len() {
			g.recycled = append(g.recycled, modelValue(v.Index(i).Interface(), "Recycle"))
		}
	}

	return g
}

// AfterMaking returns a new [Factory] that runs callback on each built model
// after states, sequences, and parent associations have been applied, and
// before [Factory.Create] inserts it. [Factory.Make] runs callback as well.
func (f *Factory[M]) AfterMaking(callback func(m *M)) *Factory[M] {
	g := f.clone()
	g.making = append(g.making, callback)

	return g
}

// AfterCreating returns a new [Factory] that runs callback after each model
// and its children have been inserted, inside the same transaction. The model
// passed to callback already has the relationships created by the factory
// loaded. If callback returns an error, the entire transaction rolls back.
func (f *Factory[M]) AfterCreating(callback func(ctx context.Context, m *M) error) *Factory[M] {
	g := f.clone()
	g.after = append(g.after, callback)

	return g
}

// Make builds and returns a model in memory without inserting it into the
// database, applying any inline states after the factory's own states and
// sequences. Make creates no parents or children, though a [Factory.For] with
// an already-persisted model still sets the foreign key. Random values come
// from the [Faker] attached to ctx.
func (f *Factory[M]) Make(ctx context.Context, states ...func(m *M)) M {
	m, _ := f.build(ctx, FakerOf(ctx), f.recycled, 0, states, nil, making)

	return m
}

// Create builds and inserts one model along with its configured parents and
// children in a single database transaction, applying any inline states after
// the factory's own states and sequences. It returns the persisted model with
// its generated ID, timestamps, database defaults, and created relationships
// loaded.
func (f *Factory[M]) Create(ctx context.Context, states ...func(m *M)) (M, error) {
	models, err := f.CreateMany(ctx, 1, states...)
	if err != nil {
		var zero M

		return zero, err
	}

	return models[0], nil
}

// CreateMany builds and inserts count models in a single database transaction,
// applying any inline states to each model. If any insert or callback fails,
// the transaction rolls back so no records are persisted.
func (f *Factory[M]) CreateMany(ctx context.Context, count int, states ...func(m *M)) ([]M, error) {
	fake := FakerOf(ctx)
	models := make([]M, count)
	err := db.Transaction(ctx, func(ctx context.Context) error {
		for i := range models {
			m, err := f.create(ctx, fake, f.recycled, i, states, nil, model.Create[M])
			if err != nil {
				return err
			}
			models[i] = m
		}
		if len(f.children) > 0 {
			return model.LoadMany(ctx, models, f.loads()...)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return models, nil
}

// InsertMany bulk-inserts count models using model.InsertMany for fast seeding
// of large datasets. Unlike [Factory.CreateMany], it does not return the
// inserted models, run model hooks, dispatch events, or invoke
// [Factory.AfterCreating] callbacks.
//
// Because InsertMany cannot create related records, parents must come from a
// [Factory.For] with an existing model, from [Factory.Recycle], or from a state
// that sets the foreign key directly. InsertMany returns an error without
// writing anything if the factory has [Factory.Has], [Factory.Attach], or a
// [Factory.For] that would create a new parent.
func (f *Factory[M]) InsertMany(ctx context.Context, count int, states ...func(m *M)) error {
	fake := FakerOf(ctx)
	if len(f.children) > 0 {
		return fmt.Errorf("factory: InsertMany doesn't create related models, but the %s factory has a Has or Attach: use CreateMany", reflect.TypeFor[M]())
	}
	models := make([]M, count)
	for i := range models {
		m, err := f.build(ctx, fake, f.recycled, i, states, nil, inserting)
		if err != nil {
			return err
		}
		models[i] = m
	}

	return model.InsertMany(ctx, models)
}

// A mode is what a build is for.
type mode int

const (
	// making builds a model without a database, so it skips the parents
	// that a For would create.
	making mode = iota
	creating
	// inserting can't create parents, so a For that would is an error.
	inserting
)

// build returns the model the factory builds as the ith of a call: the
// definition's, with the factory's states, its sequences, then states,
// then before, such as setting the foreign key of a Has, then the parents
// whose foreign keys aren't set yet, then the AfterMaking callbacks.
func (f *Factory[M]) build(ctx context.Context, fake *Faker, recycled pool, i int, states []func(m *M), before func(m *M) error, how mode) (M, error) {
	m := f.definition(fake)
	for _, state := range f.states {
		state(fake, &m)
	}
	for _, state := range f.sequences {
		state(fake, &m, i)
	}
	for _, state := range states {
		state(&m)
	}
	if before != nil {
		if err := before(&m); err != nil {
			return m, err
		}
	}

	for _, p := range f.parents {
		if model.Associated(&m, p.relation) {
			continue
		}
		parent, err := p.resolve(ctx, fake, recycled, how)
		if err != nil {
			return m, err
		}
		if parent != nil {
			model.Associate(&m, p.relation, parent)
		}
	}
	for _, callback := range f.making {
		callback(&m)
	}

	return m, nil
}

// resolve returns the parent to associate: the model, a recycled one, or
// one that the parent's factory creates. It returns nil when making skips
// the parent.
func (p parent) resolve(ctx context.Context, fake *Faker, recycled pool, how mode) (any, error) {
	if p.factory == nil {
		return p.model.Interface(), nil
	}
	if m, ok := recycled.pick(p.factory.modelType(), fake); ok {
		return m, nil
	}

	switch how {
	case making:
		return nil, nil
	case inserting:
		return nil, fmt.Errorf("factory: InsertMany can't create a %s for the %s relationship: pass For a model that exists, or Recycle one", p.factory.modelType(), p.relation)
	}

	return p.factory.createAny(ctx, fake, recycled)
}

func (f *Factory[M]) create(ctx context.Context, fake *Faker, recycled pool, i int, states []func(m *M), before func(m *M) error, insert func(context.Context, *M) error) (M, error) {
	m, err := f.build(ctx, fake, recycled, i, states, before, creating)
	if err != nil {
		return m, err
	}
	if err := insert(ctx, &m); err != nil {
		return m, err
	}

	return m, f.finish(ctx, fake, recycled, &m)
}

// finish creates the model's children and calls its AfterCreating
// callbacks, which see the relationships the children wrote.
func (f *Factory[M]) finish(ctx context.Context, fake *Faker, recycled pool, m *M) error {
	for _, child := range f.children {
		if err := child.create(ctx, fake, recycled, m); err != nil {
			return err
		}
	}
	if len(f.after) == 0 {
		return nil
	}
	if len(f.children) > 0 {
		if err := model.Load(ctx, m, f.loads()...); err != nil {
			return err
		}
	}
	for _, callback := range f.after {
		if err := callback(ctx, m); err != nil {
			return err
		}
	}

	return nil
}

func (f *Factory[M]) modelType() reflect.Type {
	return reflect.TypeFor[M]()
}

// createAny creates a model as the parent of another factory's model, with
// that factory's recycled models.
func (f *Factory[M]) createAny(ctx context.Context, fake *Faker, recycled pool) (any, error) {
	m, err := f.create(ctx, fake, recycled.with(f.recycled), 0, nil, nil, model.Create[M])
	if err != nil {
		return nil, err
	}

	return m, nil
}

// loads returns the relationship paths that the factory writes: its
// parents' and its children's, and theirs in turn.
func (f *Factory[M]) loads() []string {
	var loads []string
	for _, p := range f.parents {
		loads = append(loads, p.relation)
	}
	for _, child := range f.children {
		for _, load := range child.loads {
			if !slices.Contains(loads, load) {
				loads = append(loads, load)
			}
		}
	}

	return loads
}

func prefixed(relation string, loads []string) []string {
	paths := make([]string, len(loads))
	for i, load := range loads {
		paths[i] = relation + "." + load
	}

	return paths
}

func (f *Factory[M]) clone() *Factory[M] {
	return &Factory[M]{
		definition: f.definition,
		states:     slices.Clone(f.states),
		sequences:  slices.Clone(f.sequences),
		parents:    slices.Clone(f.parents),
		children:   slices.Clone(f.children),
		making:     slices.Clone(f.making),
		after:      slices.Clone(f.after),
		recycled:   slices.Clone(f.recycled),
	}
}

// A pool is the models to recycle that one create shares with the
// factories it creates parents and children with.
type pool []reflect.Value

func (p pool) with(more pool) pool {
	if len(more) == 0 {
		return p
	}

	return slices.Concat(p, more)
}

func (p pool) pick(t reflect.Type, fake *Faker) (any, bool) {
	var models []reflect.Value
	for _, v := range p {
		if v.Type() == t {
			models = append(models, v)
		}
	}
	if len(models) == 0 {
		return nil, false
	}

	return models[fake.Number(0, len(models)-1)].Interface(), true
}

// modelValue returns the model that m holds, or that it points to. It
// panics when m isn't a struct, or its ID is zero, since a model that
// doesn't exist yet can't be a parent.
func modelValue(m any, method string) reflect.Value {
	v := reflect.ValueOf(m)
	if v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		panic(fmt.Sprintf("factory: %s takes a model or a factory, but was given a %T", method, m))
	}
	if id := v.FieldByName("ID"); id.IsValid() && id.IsZero() {
		panic(fmt.Sprintf("factory: %s takes a %s that exists, but its ID is zero: create it first", method, v.Type()))
	}

	return v
}
