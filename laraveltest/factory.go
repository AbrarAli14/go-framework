package laraveltest

import (
	"errors"
	"hash/fnv"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/factory"
	"go.laravel.com/hash"
	"go.laravel.com/model"
)

// Create builds and inserts a model using factory f with [Client.Context],
// applying any states functions after the factory's own states, and returns
// the inserted model with its populated ID. Create fails the test if inserting
// the model returns an error:
//
//	user := client.Create(factories.User)
//	unverified := client.Create(factories.User.State(factories.Unverified))
//	taylor := client.Create(factories.User, func(u *models.User) { u.Name = "Taylor" })
//	post := client.Create(factories.Post.For("user", user))
func (c *Client) Create[M any](f *factory.Factory[M], states ...func(m *M)) M {
	c.t.Helper()

	m, err := f.Create(c.Context(), states...)
	if err != nil {
		c.t.Fatalf("creating a %T with a factory: %v", m, err)
	}

	return m
}

// CreateMany builds and inserts count models using factory f in a single
// transaction, applying any states functions to each model, and returns the
// inserted slice. CreateMany fails the test if inserting returns an error.
func (c *Client) CreateMany[M any](count int, f *factory.Factory[M], states ...func(m *M)) []M {
	c.t.Helper()

	models, err := f.CreateMany(c.Context(), count, states...)
	if err != nil {
		var m M
		c.t.Fatalf("creating %d of %T with a factory: %v", count, m, err)
	}

	return models
}

// InsertMany inserts count models built by factory f using multi-row inserts
// without firing model hooks or events, matching [factory.Factory.InsertMany].
// InsertMany fails the test if inserting returns an error.
func (c *Client) InsertMany[M any](count int, f *factory.Factory[M], states ...func(m *M)) {
	c.t.Helper()

	if err := f.InsertMany(c.Context(), count, states...); err != nil {
		var m M
		c.t.Fatalf("inserting %d of %T with a factory: %v", count, m, err)
	}
}

// Make builds a model using factory f with any states functions applied,
// without inserting it into the database. Use it when passing an unsaved model
// to code such as a policy or validator.
func (c *Client) Make[M any](f *factory.Factory[M], states ...func(m *M)) M {
	return f.Make(c.Context(), states...)
}

// AssertModelExists fails the test unless a database row exists for m's ID,
// and returns c for chaining.
func (c *Client) AssertModelExists[M any](m *M) *Client {
	c.t.Helper()

	if !c.modelExists(m) {
		c.t.Errorf("the row of %T %+v doesn't exist", *m, *m)
	}

	return c
}

// AssertModelMissing fails the test if a database row exists for m's ID (for
// example, after a request deletes the record), and returns c for chaining.
func (c *Client) AssertModelMissing[M any](m *M) *Client {
	c.t.Helper()

	if c.modelExists(m) {
		c.t.Errorf("the row of %T %+v exists, want it missing", *m, *m)
	}

	return c
}

func (c *Client) modelExists[M any](m *M) bool {
	c.t.Helper()

	_, err := model.Fresh(c.Context(), m)
	if _, notFound := errors.AsType[*db.NotFoundError](err); notFound {
		return false
	}
	if err != nil {
		c.t.Fatalf("finding the row of %T: %v", *m, err)
	}

	return true
}

// fakers holds each running test's seeded faker, whose random values and
// Unique set every client of the test draws from.
var fakers sync.Map

// Faker returns the client's [*factory.Faker], which [Client.Context] carries
// automatically for factories called through [Client.Create] and friends. It
// hashes passwords with the application's hasher, reads timestamps from the
// application's clock (which [Client.Travel] controls), and seeds its random
// generator from the test name so failing tests reproduce the same values on
// rerun.
//
// All clients created within the same test share one underlying seeded faker,
// so Unique values do not collide across clients in that test.
func (c *Client) Faker() *factory.Faker {
	return c.faker
}

func fakerFor(t testing.TB, app *laravel.App) *factory.Faker {
	name := fnv.New64a()
	name.Write([]byte(t.Name()))
	base, loaded := fakers.LoadOrStore(t, &factory.Faker{Seed: name.Sum64()})
	if !loaded {
		t.Cleanup(func() { fakers.Delete(t) })
	}
	ctx := app.Context(t.Context())

	return base.(*factory.Faker).With(func() time.Time { return date.Now(ctx) }, hash.From(ctx))
}
