package factory_test

import (
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"go.laravel.com/date"
	"go.laravel.com/factory"
	"go.laravel.com/hash"
	"go.laravel.com/numeric"
)

func TestFakersWithTheSameSeedMakeTheSameValues(t *testing.T) {
	values := func(fake *factory.Faker) []string {
		return []string{fake.Name(), fake.Email(), fake.Sentence(), fake.UUID(), fake.Alphanumeric(8)}
	}

	first, second := values(&factory.Faker{Seed: 42}), values(&factory.Faker{Seed: 42})
	if strings.Join(first, "|") != strings.Join(second, "|") {
		t.Errorf("two fakers seeded with 42 made %q and %q", first, second)
	}
	if other := values(&factory.Faker{Seed: 43}); strings.Join(first, "|") == strings.Join(other, "|") {
		t.Errorf("fakers seeded with 42 and 43 both made %q", first)
	}
}

func TestFakeValuesHaveTheirShape(t *testing.T) {
	fake := &factory.Faker{Seed: 7}

	for range 200 {
		email := fake.Email()
		local, domain, ok := strings.Cut(email, "@")
		if !ok || (domain != "example.com" && domain != "example.org" && domain != "example.net") {
			t.Fatalf("Email returned %q, want an address at a reserved domain", email)
		}
		first, last, ok := strings.Cut(local, ".")
		if !ok || first == "" || last == "" || strings.IndexFunc(first+last, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) >= 0 {
			t.Fatalf("Email returned %q, want lowercase ASCII first.last local-part", email)
		}
		if n := fake.Number(3, 5); n < 3 || n > 5 {
			t.Fatalf("Number(3, 5) returned %d", n)
		}
		if uuid := fake.UUID(); len(uuid) != 36 || uuid[14] != '4' || !strings.ContainsRune("89ab", rune(uuid[19])) {
			t.Fatalf("UUID returned %q, want a version 4 UUID", uuid)
		}
		if sentence := fake.Sentence(); !strings.HasSuffix(sentence, ".") || strings.ToUpper(sentence[:1]) != sentence[:1] {
			t.Fatalf("Sentence returned %q", sentence)
		}
	}
	if fake.Boolean(0) || !fake.Boolean(100) {
		t.Error("Boolean(0) returned true or Boolean(100) returned false")
	}
	if got := fake.Pick("draft"); got != "draft" {
		t.Errorf("Pick(%q) returned %q", "draft", got)
	}
}

func TestFakeNumbersTimesAndAddressesStayInTheirRanges(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 123_000_000, time.UTC)
	fake := &factory.Faker{Seed: 9, Clock: func() time.Time { return now }}
	start, end := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, 6, 2, 0, 0, 0, 0, time.UTC)
	low, high := numeric.FromInt(1), numeric.FromInt(999)
	documentation := []netip.Prefix{
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
	documented := func(address string) bool {
		ip, err := netip.ParseAddr(address)
		return err == nil && slices.ContainsFunc(documentation, func(p netip.Prefix) bool { return p.Contains(ip) })
	}

	cents := false
	for range 500 {
		price := fake.Decimal(1, 999, 2)
		if price.Scale() != 2 || price.Cmp(low) < 0 || price.Cmp(high) > 0 {
			t.Fatalf("Decimal(1, 999, 2) returned %v, want 1.00 to 999.00", price)
		}
		cents = cents || !price.Equal(price.Round(0))
		if rating := fake.Float(1.5, 2); rating < 1.5 || rating > 2 {
			t.Fatalf("Float(1.5, 2) returned %v", rating)
		}
		if at := fake.Between(start, end); at.Before(start) || at.After(end) || at.Nanosecond() != 0 || at.Location() != time.UTC {
			t.Fatalf("Between returned %v, want a whole second of June 1 in UTC", at)
		}
		if at := fake.Past(time.Hour); at.Before(now.Truncate(time.Second).Add(-time.Hour)) || at.After(now) || at.Nanosecond() != 0 {
			t.Fatalf("Past(time.Hour) returned %v, want a whole second in the hour before %v", at, now)
		}
		if at := fake.Future(time.Hour); at.Before(now) || at.After(now.Add(time.Hour)) || at.Nanosecond() != 0 {
			t.Fatalf("Future(time.Hour) returned %v, want a whole second in the hour after %v", at, now)
		}
		if ip := fake.IPv4(); !documented(ip) || !strings.Contains(ip, ".") {
			t.Fatalf("IPv4 returned %q, want an address reserved for documentation", ip)
		}
		if ip := fake.IPv6(); !documented(ip) {
			t.Fatalf("IPv6 returned %q, want an address in 2001:db8::/32", ip)
		}
		if slug := fake.Slug(); strings.Count(slug, "-") != 2 || slug != strings.ToLower(slug) || strings.Contains(slug, " ") {
			t.Fatalf("Slug returned %q, want three lowercase words joined by hyphens", slug)
		}
		if code := fake.PostalCode(); len(code) != 5 || strings.Trim(code, "0123456789") != "" {
			t.Fatalf("PostalCode returned %q", code)
		}
		if code := fake.CountryCode(); len(code) != 2 || code != strings.ToUpper(code) {
			t.Fatalf("CountryCode returned %q", code)
		}
	}
	if !cents {
		t.Error("Decimal(1, 999, 2) never returned a price with cents")
	}

	// 01kdvdna3v is 2026-01-01T00:00:00.123Z in Crockford's base32.
	first, second := fake.ULID(), fake.ULID()
	if len(first) != 26 || !strings.HasPrefix(first, "01kdvdna3v") || strings.Trim(first, "0123456789abcdefghjkmnpqrstvwxyz") != "" || first == second {
		t.Errorf("ULID returned %q and %q, want two lowercase ULIDs of the faker's time", first, second)
	}
}

func TestUniqueValuesDontRepeat(t *testing.T) {
	fake := &factory.Faker{Seed: 1}

	// Far more emails than the lists of names can make, so Unique has to
	// add numbers to them.
	seen := map[string]bool{}
	for range 20_000 {
		email := fake.Unique().Email()
		if seen[email] {
			t.Fatalf("Unique().Email returned %q twice", email)
		}
		seen[email] = true
	}

	// Three words from the list repeat soon, and so do phone numbers in the
	// 555 range.
	for name, next := range map[string]func() string{"Slug": fake.Unique().Slug, "PhoneNumber": fake.Unique().PhoneNumber, "URL": fake.Unique().URL} {
		seen := map[string]bool{}
		for range 5_000 {
			value := next()
			if seen[value] {
				t.Fatalf("Unique().%s returned %q twice", name, value)
			}
			seen[value] = true
		}
	}
	codes := map[string]bool{}
	for range 62 * 2 {
		codes[fake.Unique().Alphanumeric(2)] = true
	}
	if len(codes) != 124 {
		t.Errorf("124 calls of Unique().Alphanumeric(2) returned %d different strings", len(codes))
	}

	numbers := map[int]bool{}
	for range 10 {
		numbers[fake.Unique().Number(1, 10)] = true
	}
	if len(numbers) != 10 {
		t.Errorf("ten calls of Unique().Number(1, 10) returned %d different numbers, want 10", len(numbers))
	}
	defer func() {
		if recover() == nil {
			t.Error("Unique().Number(1, 10) didn't panic once it gave out every number")
		}
	}()
	fake.Unique().Number(1, 10)
}

func TestUniqueValuesDontRepeatAcrossGoroutines(t *testing.T) {
	fake := &factory.Faker{}

	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 500 {
				name := fake.Unique().Name()
				mu.Lock()
				if seen[name] {
					t.Errorf("Unique().Name returned %q twice", name)
				}
				seen[name] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
}

func TestPasswordIsHashedOnceWithTheFakersHasher(t *testing.T) {
	fake := &factory.Faker{Hasher: hash.Hasher{Rounds: 5}}

	hashed := fake.Password()
	if !hash.Check("password", hashed) {
		t.Fatalf("Password returned %q, which isn't a hash of \"password\"", hashed)
	}
	if cost, err := bcrypt.Cost([]byte(hashed)); err != nil || cost != 5 {
		t.Errorf("Password's hash has cost %d (%v), want the hasher's 5 rounds", cost, err)
	}
	if again := fake.Password(); again != hashed {
		t.Errorf("a second Password returned %q, want the first hash %q", again, hashed)
	}
}

func TestFakersFromWithShareRandomValuesButKeepTheirClocksAndHashers(t *testing.T) {
	base := &factory.Faker{Seed: 42}
	morning := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	evening := time.Date(2030, 6, 1, 18, 0, 0, 0, time.UTC)
	first := base.With(func() time.Time { return morning }, hash.Hasher{Rounds: 4})
	second := base.With(func() time.Time { return evening }, hash.Hasher{Rounds: 5})

	alone := &factory.Faker{Seed: 42}
	want := []string{alone.Name(), alone.Name(), alone.Name()}
	if got := []string{first.Name(), second.Name(), first.Name()}; !slices.Equal(got, want) {
		t.Errorf("fakers from With made %q, want the next values of their base's seed, %q", got, want)
	}

	numbers := map[int]bool{}
	for range 100 {
		for _, fake := range []*factory.Faker{base, first, second} {
			n := fake.Unique().Number(1, 300)
			if numbers[n] {
				t.Fatalf("Unique().Number gave out %d twice across fakers from one base", n)
			}
			numbers[n] = true
		}
	}

	if got := first.Now(); !got.Equal(morning) {
		t.Errorf("the first faker's Now is %v, want its clock's %v", got, morning)
	}
	if past := second.Past(time.Hour); past.Before(evening.Add(-time.Hour)) || past.After(evening) {
		t.Errorf("the second faker's Past(time.Hour) is %v, want a time in the hour before %v", past, evening)
	}
	for fake, rounds := range map[*factory.Faker]int{first: 4, second: 5} {
		if cost, err := bcrypt.Cost([]byte(fake.Password())); err != nil || cost != rounds {
			t.Errorf("a faker's Password has cost %d (%v), want its own hasher's %d rounds", cost, err, rounds)
		}
	}
}

type draft struct {
	Title string
	Votes int
}

var drafts = factory.New(func(fake *factory.Faker) draft {
	return draft{Title: fake.Sentence(), Votes: 1}
})

func TestMakeAppliesStatesInOrder(t *testing.T) {
	fake := &factory.Faker{}
	doubled := drafts.State(func(_ *factory.Faker, d *draft) { d.Title = "Draft"; d.Votes = 10 })

	got := doubled.Make(factory.WithFaker(t.Context(), fake), func(d *draft) { d.Votes *= 2 })
	if got != (draft{Title: "Draft", Votes: 20}) {
		t.Errorf("Make returned %+v, want the factory's state, then the call's", got)
	}
	if again := drafts.Make(factory.WithFaker(t.Context(), fake)); again.Votes != 1 {
		t.Errorf("State changed the factory it was called on: Make returned %+v", again)
	}
}

func TestAfterMakingRunsAfterTheStates(t *testing.T) {
	fake := &factory.Faker{}
	counted := drafts.AfterMaking(func(d *draft) { d.Title = fmt.Sprintf("%d votes", d.Votes) })

	if got := counted.Make(factory.WithFaker(t.Context(), fake), func(d *draft) { d.Votes = 7 }); got.Title != "7 votes" {
		t.Errorf("Make returned %+v, want the callback to see the state's votes", got)
	}
}

func TestDateHelpersStayWithinBoundsAndFollowClock(t *testing.T) {
	now := time.Date(2026, time.June, 15, 14, 30, 0, 0, time.UTC)
	today := date.Of(now)
	fake := &factory.Faker{Seed: 12, Clock: func() time.Time { return now }}

	start := date.Date{Year: 2026, Month: time.January, Day: 1}
	end := date.Date{Year: 2026, Month: time.January, Day: 31}
	for range 200 {
		between := fake.DateBetween(start, end)
		if between.Before(start) || between.After(end) {
			t.Fatalf("DateBetween returned %s, want between %s and %s", between, start, end)
		}

		past := fake.PastDate(30 * 24 * time.Hour)
		if past.Before(today.AddDays(-30)) || past.After(today) {
			t.Fatalf("PastDate returned %s, want within 30 days before %s", past, today)
		}

		future := fake.FutureDate(14 * 24 * time.Hour)
		if future.Before(today) || future.After(today.AddDays(14)) {
			t.Fatalf("FutureDate returned %s, want within 14 days after %s", future, today)
		}
	}

	if got := fake.PastDate(0); got != today {
		t.Errorf("PastDate(0) = %s, want %s", got, today)
	}
	if got := fake.FutureDate(0); got != today {
		t.Errorf("FutureDate(0) = %s, want %s", got, today)
	}
	if got := fake.DateBetween(today, today); got != today {
		t.Errorf("DateBetween(today, today) = %s, want %s", got, today)
	}
}

func TestInvalidRangesPanicWithClearMessages(t *testing.T) {
	fake := &factory.Faker{Seed: 1}
	now := time.Date(2026, time.June, 15, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		call func()
		want string
	}{
		{"Number inverted", func() { fake.Number(10, 5) }, "factory: Number requires low to be less than or equal to high"},
		{"Decimal scale negative", func() { fake.Decimal(1, 10, -1) }, "factory: Decimal supports 0 to 18 decimal places"},
		{"Decimal scale too large", func() { fake.Decimal(1, 10, 19) }, "factory: Decimal supports 0 to 18 decimal places"},
		{"Decimal inverted", func() { fake.Decimal(10, 5, 2) }, "factory: Decimal requires low to be less than or equal to high"},
		{"Decimal overflow", func() { fake.Decimal(0, math.MaxInt64, 2) }, "factory: Decimal range overflows when scaled"},
		{"Float inverted", func() { fake.Float(5, 1) }, "factory: Float requires low to be less than or equal to high"},
		{"Float NaN", func() { fake.Float(math.NaN(), 1) }, "factory: Float bounds must be finite numbers"},
		{"Float Inf", func() { fake.Float(0, math.Inf(1)) }, "factory: Float bounds must be finite numbers"},
		{"Pick empty", func() { fake.Pick[string]() }, "factory: Pick needs at least one item"},
		{"Between inverted", func() { fake.Between(now, now.Add(-time.Hour)) }, "factory: Between requires start to be on or before end"},
		{"Past negative", func() { fake.Past(-time.Second) }, "factory: Past requires a non-negative duration"},
		{"Future negative", func() { fake.Future(-time.Second) }, "factory: Future requires a non-negative duration"},
		{"PastDate negative", func() { fake.PastDate(-time.Hour) }, "factory: PastDate requires a non-negative duration"},
		{"FutureDate negative", func() { fake.FutureDate(-time.Hour) }, "factory: FutureDate requires a non-negative duration"},
		{"DateBetween inverted", func() {
			fake.DateBetween(date.Date{Year: 2026, Month: time.February, Day: 1}, date.Date{Year: 2026, Month: time.January, Day: 1})
		}, "factory: DateBetween requires start to be on or before end"},
		{"Words negative", func() { fake.Words(-1) }, "factory: Words requires a non-negative count"},
		{"Paragraphs negative", func() { fake.Paragraphs(-1) }, "factory: Paragraphs requires a non-negative count"},
		{"Alphanumeric negative", func() { fake.Alphanumeric(-1) }, "factory: Alphanumeric requires a non-negative length"},
		{"Unique Number inverted", func() { fake.Unique().Number(10, 5) }, "factory: Unique().Number requires low to be less than or equal to high"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				got := recover()
				if got != tc.want {
					t.Errorf("panic = %v, want %q", got, tc.want)
				}
			}()
			tc.call()
		})
	}
}
