package laraveltest_test

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"go.laravel.com/db"
	"go.laravel.com/factory"
	"go.laravel.com/hash"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
)

type flight struct {
	ID     int64
	Name   string
	Status *string
}

func (flight) TableName() string { return "laraveltest_flights" }

var flightFactory = factory.New(func(fake *factory.Faker) flight {
	return flight{Name: fake.Unique().Word()}
})

func delayed(f *flight) {
	f.Status = new("delayed")
}

func TestCreateInsertsTheFactorysModels(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		client := laraveltest.New(t, flights(databaseURL), laraveltest.RefreshDatabase)

		one := client.Create(flightFactory, delayed)
		if one.ID == 0 {
			t.Errorf("Create returned %+v, want the row's ID", one)
		}
		client.AssertDatabaseHas("laraveltest_flights", db.Values{"id": one.ID, "name": one.Name, "status": "delayed"})

		many := client.CreateMany(3, flightFactory)
		if len(many) != 3 || many[0].ID == 0 || many[0].Name == many[1].Name {
			t.Errorf("CreateMany returned %+v, want three rows with IDs and different names", many)
		}
		client.AssertDatabaseCount("laraveltest_flights", 4).
			AssertDatabaseHas("laraveltest_flights", db.Values{"id": many[2].ID, "status": nil})

		made := client.Make(flightFactory, delayed)
		if made.ID != 0 || made.Name == "" || *made.Status != "delayed" {
			t.Errorf("Make returned %+v, want an unsaved, delayed flight", made)
		}
		client.AssertDatabaseCount("laraveltest_flights", 4)

		client.InsertMany(10, flightFactory, delayed)
		client.AssertDatabaseCount("laraveltest_flights", 14)
	})
}

func TestModelAssertionsFindTheRowByItsID(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		failing := &recorder{TB: t}
		client := laraveltest.New(failing, flights(databaseURL), laraveltest.RefreshDatabase)
		kept, deleted := client.Create(flightFactory), client.Create(flightFactory)
		if err := model.Delete(client.Context(), &deleted); err != nil {
			t.Fatal(err)
		}

		client.AssertModelExists(&kept).AssertModelMissing(&deleted)
		if len(failing.failures) != 0 {
			t.Fatalf("the right assertions failed with %q", failing.failures)
		}
		client.AssertModelExists(&deleted).AssertModelMissing(&kept)
		if len(failing.failures) != 2 || !strings.Contains(failing.failures[0], "doesn't exist") || !strings.Contains(failing.failures[1], "want it missing") {
			t.Errorf("the wrong assertions reported %q, want two failures", failing.failures)
		}
	})
}

func TestCreateManyKeepsNoneWhenOneFails(t *testing.T) {
	eachDatabase(t, func(t *testing.T, databaseURL string) {
		client := laraveltest.New(t, flights(databaseURL), laraveltest.RefreshDatabase)

		// Every flight has the same name, so the second insert breaks the unique index.
		_, err := flightFactory.CreateMany(client.Context(), 3, func(f *flight) { f.Name = "LAX" })
		if !db.IsUniqueViolation(err) {
			t.Fatalf("CreateMany returned %v, want a unique violation", err)
		}
		client.AssertDatabaseCount("laraveltest_flights", 0)
	})
}

func TestATestsClientsShareRandomValuesButKeepTheirClocks(t *testing.T) {
	first := laraveltest.New(t, flights("sqlite::memory:"), laraveltest.RefreshDatabase)
	second := laraveltest.New(t, flights("sqlite::memory:"), laraveltest.RefreshDatabase)

	second.TravelTo(time.Date(2030, time.January, 1, 9, 0, 0, 0, time.UTC))
	if year := second.Faker().Now().Year(); year != 2030 {
		t.Errorf("the second client's faker says it's %d after the client traveled to 2030", year)
	}
	if year := first.Faker().Now().Year(); year == 2030 {
		t.Error("the first client's faker traveled with the second client")
	}

	words := map[string]bool{}
	for range 50 {
		words[first.Make(flightFactory).Name] = true
		words[second.Make(flightFactory).Name] = true
	}
	if len(words) != 100 {
		t.Errorf("100 flights from two clients have %d different names, want 100", len(words))
	}

	password := first.Faker().Password()
	if cost, err := bcrypt.Cost([]byte(password)); err != nil || cost != 4 || !hash.Check("password", password) {
		t.Errorf("the faker's password is %q, with cost %d (%v), want a 4-round hash of \"password\"", password, cost, err)
	}
}
