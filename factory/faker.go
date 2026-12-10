package factory

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/hash"
	"go.laravel.com/internal/scope"
	"go.laravel.com/numeric"
)

type fakerKey struct{}

// WithFaker returns a copy of ctx carrying fake so factories executed with that
// context generate their values from fake.
func WithFaker(ctx context.Context, fake *Faker) context.Context {
	return context.WithValue(ctx, fakerKey{}, fake)
}

// FakerOf returns the [Faker] attached to ctx by [WithFaker]. If ctx has no
// faker, FakerOf returns a fresh [Faker] configured with the application's
// hashing rounds and clock when ctx carries an application scope.
func FakerOf(ctx context.Context) *Faker {
	if fake, ok := ctx.Value(fakerKey{}).(*Faker); ok {
		return fake
	}
	fake := &Faker{}
	if app, ok := scope.Find[interface{ Config() *config.Config }](ctx); ok {
		fake.Hasher = hash.Hasher{Rounds: app.Config().Hashing.Rounds}
		fake.Clock = func() time.Time { return scope.Now(ctx) }
	}

	return fake
}

// Faker generates realistic fake data such as names, email addresses, text, and
// timestamps for factory definitions and states. All methods on Faker are safe
// for concurrent use.
//
// The zero value of Faker is ready to use with a random seed, time.Now, and 12
// bcrypt rounds. Factories read their faker from the context via [FakerOf];
// db:seed and laraveltest attach a configured faker automatically.
type Faker struct {
	// Hasher hashes the default password returned by [Faker.Password]. The zero
	// value uses 12 bcrypt rounds.
	Hasher hash.Hasher
	// Seed initializes the random generator so fakers with the same seed
	// produce the same sequence of values. Zero selects a random seed.
	// laraveltest seeds each test's faker from the test name so failures are
	// reproducible.
	Seed uint64
	// Clock returns the current time used by [Faker.Now], [Faker.Past], and
	// [Faker.Future]. When nil, Faker calls time.Now. Fakers created by
	// [FakerOf] or laraveltest read the application clock so time travel moves
	// generated timestamps.
	Clock func() time.Time

	// once makes source, which fakers from With share.
	once   sync.Once
	source *source

	mu       sync.Mutex
	password string
}

// A source is the random values of a faker, and the values that its Unique
// gave out, by the method that made them.
type source struct {
	mu     sync.Mutex
	rand   *rand.Rand
	unique map[string]map[string]bool
}

// With returns a new [Faker] that shares f's random stream, seed, and unique
// value history, while using clock for time lookups and hasher for
// [Faker.Password]. Use With when a test runs multiple applications that should
// draw from one seeded faker without repeating unique values:
//
//	fake := base.With(func() time.Time { return date.Now(ctx) }, hash.Hasher{Rounds: 4})
func (f *Faker) With(clock func() time.Time, hasher hash.Hasher) *Faker {
	return &Faker{Hasher: hasher, Seed: f.Seed, Clock: clock, source: f.shared()}
}

// shared returns the faker's source, made from its Seed on first use.
func (f *Faker) shared() *source {
	f.once.Do(func() {
		if f.source != nil {
			return
		}
		seed := f.Seed
		if seed == 0 {
			seed = rand.Uint64()
		}
		f.source = &source{rand: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
	})

	return f.source
}

// draw calls value with the faker's random values, while it holds their
// lock.
func draw[T any](f *Faker, value func(r *rand.Rand) T) T {
	s := f.shared()
	s.mu.Lock()
	defer s.mu.Unlock()

	return value(s.rand)
}

func pick[T any](r *rand.Rand, items []T) T {
	return items[r.IntN(len(items))]
}

// Name returns a random full name, such as "Ayla Hirthe".
func (f *Faker) Name() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, firstNames) + " " + pick(r, lastNames) })
}

// FirstName returns a random first name.
func (f *Faker) FirstName() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, firstNames) })
}

// LastName returns a random last name.
func (f *Faker) LastName() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, lastNames) })
}

// UserName returns a random username, such as "ayla.hirthe" or "ayla42".
func (f *Faker) UserName() string {
	return draw(f, func(r *rand.Rand) string {
		first := emailPart(pick(r, firstNames))
		if r.IntN(2) == 0 {
			return first + "." + emailPart(pick(r, lastNames))
		}

		return first + strconv.Itoa(r.IntN(100))
	})
}

// Email returns a random email address at a reserved example domain
// (example.com, example.org, or example.net), so mail sent to it cannot reach
// a real inbox.
func (f *Faker) Email() string {
	return draw(f, func(r *rand.Rand) string {
		return emailPart(pick(r, firstNames)) + "." + emailPart(pick(r, lastNames)) + "@" + pick(r, emailDomains)
	})
}

// emailPart lowercases an ASCII name for an email local part or username,
// dropping punctuation, so O'Reilly becomes oreilly.
func emailPart(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := range len(name) {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
		}
	}

	return b.String()
}

// Word returns a random lorem ipsum word.
func (f *Faker) Word() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, words) })
}

// Words returns count random lorem ipsum words separated by spaces. It panics
// if count is negative.
func (f *Faker) Words(count int) string {
	if count < 0 {
		panic("factory: Words requires a non-negative count")
	}

	return draw(f, func(r *rand.Rand) string { return wordsOf(r, count) })
}

func wordsOf(r *rand.Rand, count int) string {
	picked := make([]string, count)
	for i := range picked {
		picked[i] = pick(r, words)
	}

	return strings.Join(picked, " ")
}

// Slug returns three random lorem ipsum words joined by hyphens, such as
// "dolor-sit-amet".
func (f *Faker) Slug() string {
	return draw(f, func(r *rand.Rand) string { return strings.ReplaceAll(wordsOf(r, 3), " ", "-") })
}

// Sentence returns a lorem ipsum sentence containing four to ten words.
func (f *Faker) Sentence() string {
	return draw(f, sentence)
}

func sentence(r *rand.Rand) string {
	text := wordsOf(r, 4+r.IntN(7))

	return strings.ToUpper(text[:1]) + text[1:] + "."
}

// Paragraph returns a lorem ipsum paragraph containing three to six sentences.
func (f *Faker) Paragraph() string {
	return draw(f, paragraph)
}

func paragraph(r *rand.Rand) string {
	sentences := make([]string, 3+r.IntN(4))
	for i := range sentences {
		sentences[i] = sentence(r)
	}

	return strings.Join(sentences, " ")
}

// Paragraphs returns count lorem ipsum paragraphs separated by blank lines. It
// panics if count is negative.
func (f *Faker) Paragraphs(count int) string {
	if count < 0 {
		panic("factory: Paragraphs requires a non-negative count")
	}

	return draw(f, func(r *rand.Rand) string {
		paragraphs := make([]string, count)
		for i := range paragraphs {
			paragraphs[i] = paragraph(r)
		}

		return strings.Join(paragraphs, "\n\n")
	})
}

// Number returns a random integer in the inclusive range [low, high]. It panics
// if low is greater than high.
func (f *Faker) Number(low, high int) int {
	if low > high {
		panic("factory: Number requires low to be less than or equal to high")
	}
	span := uint64(high) - uint64(low)
	if span == math.MaxUint64 {
		return draw(f, func(r *rand.Rand) int { return int(r.Uint64()) })
	}

	return draw(f, func(r *rand.Rand) int { return int(uint64(low) + r.Uint64N(span+1)) })
}

// Decimal returns a random [numeric.Decimal] in the inclusive range [low, high]
// with scale digits after the decimal point, such as a price from
// Decimal(1, 999, 2). It panics if scale is outside 0..18, low is greater than
// high, or either bound overflows int64 when scaled.
func (f *Faker) Decimal(low, high int64, scale int) numeric.Decimal {
	if scale < 0 || scale > 18 {
		panic("factory: Decimal supports 0 to 18 decimal places")
	}
	if low > high {
		panic("factory: Decimal requires low to be less than or equal to high")
	}
	factor := int64(1)
	for range scale {
		factor *= 10
	}
	lowScaled, lowOK := mulInt64(low, factor)
	highScaled, highOK := mulInt64(high, factor)
	if !lowOK || !highOK {
		panic("factory: Decimal range overflows when scaled")
	}
	span := uint64(highScaled) - uint64(lowScaled)

	return draw(f, func(r *rand.Rand) numeric.Decimal {
		if span == math.MaxUint64 {
			return numeric.New(int64(r.Uint64()), int32(scale))
		}

		return numeric.New(int64(uint64(lowScaled)+r.Uint64N(span+1)), int32(scale))
	})
}

func mulInt64(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	product := a * b
	if product/b != a {
		return 0, false
	}

	return product, true
}

// Float returns a random float64 in the half-open range [low, high), such as a
// rating from Float(0, 5). When low equals high, Float returns low. It panics
// if either bound is non-finite or low is greater than high.
func (f *Faker) Float(low, high float64) float64 {
	if math.IsNaN(low) || math.IsInf(low, 0) || math.IsNaN(high) || math.IsInf(high, 0) {
		panic("factory: Float bounds must be finite numbers")
	}
	if low > high {
		panic("factory: Float requires low to be less than or equal to high")
	}
	if low == high {
		return low
	}

	return draw(f, func(r *rand.Rand) float64 { return low + r.Float64()*(high-low) })
}

// Boolean returns true with the given percentage probability (0 to 100), so
// Boolean(25) returns true roughly one in four calls.
func (f *Faker) Boolean(percent int) bool {
	return draw(f, func(r *rand.Rand) bool { return r.IntN(100) < percent })
}

// Pick returns a random element from items. It panics if items is empty.
func (f *Faker) Pick[T any](items ...T) T {
	if len(items) == 0 {
		panic("factory: Pick needs at least one item")
	}

	return draw(f, func(r *rand.Rand) T { return pick(r, items) })
}

// Past returns a random time within duration d before [Faker.Now], truncated to
// whole seconds. It panics if d is negative.
func (f *Faker) Past(d time.Duration) time.Time {
	return f.shifted("Past", d, -1)
}

// Future returns a random time within duration d after [Faker.Now], truncated
// to whole seconds. It panics if d is negative.
func (f *Faker) Future(d time.Duration) time.Time {
	return f.shifted("Future", d, 1)
}

// shifted returns [Faker.Now] in whole seconds, moved a random whole number
// of seconds up to d in the direction of sign.
func (f *Faker) shifted(method string, d time.Duration, sign time.Duration) time.Time {
	if d < 0 {
		panic("factory: " + method + " requires a non-negative duration")
	}
	now := f.Now().Truncate(time.Second)
	if d == 0 {
		return now
	}

	return draw(f, func(r *rand.Rand) time.Time { return now.Add(sign * randomSpan(r, d)) })
}

// Between returns a random time in the inclusive range [start, end], truncated
// to whole seconds in start's location. It panics if start is after end.
func (f *Faker) Between(start, end time.Time) time.Time {
	if start.After(end) {
		panic("factory: Between requires start to be on or before end")
	}
	span := uint64(end.Unix() - start.Unix())

	return draw(f, func(r *rand.Rand) time.Time {
		return time.Unix(start.Unix()+int64(r.Uint64N(span+1)), 0).In(start.Location())
	})
}

// PastDate returns a calendar [date.Date] within duration d before today (from
// [Faker.Now]). It panics if d is negative.
func (f *Faker) PastDate(d time.Duration) date.Date {
	if d < 0 {
		panic("factory: PastDate requires a non-negative duration")
	}
	now := f.Now()

	return f.DateBetween(date.Of(now.Add(-d)), date.Of(now))
}

// FutureDate returns a calendar [date.Date] within duration d after today (from
// [Faker.Now]). It panics if d is negative.
func (f *Faker) FutureDate(d time.Duration) date.Date {
	if d < 0 {
		panic("factory: FutureDate requires a non-negative duration")
	}
	now := f.Now()

	return f.DateBetween(date.Of(now), date.Of(now.Add(d)))
}

// DateBetween returns a calendar [date.Date] in the inclusive range
// [start, end]. It panics if start is after end.
func (f *Faker) DateBetween(start, end date.Date) date.Date {
	if start.After(end) {
		panic("factory: DateBetween requires start to be on or before end")
	}
	days := start.DaysUntil(end)

	return draw(f, func(r *rand.Rand) date.Date { return start.AddDays(r.IntN(days + 1)) })
}

// Now returns the current time from the faker's clock. Use it for timestamps in
// factory definitions so tests that travel in time shift generated values:
//
//	EmailVerifiedAt: new(fake.Now()),
func (f *Faker) Now() time.Time {
	if f.Clock == nil {
		return time.Now()
	}

	return f.Clock()
}

// randomSpan returns a whole number of seconds from one to d.
func randomSpan(r *rand.Rand, d time.Duration) time.Duration {
	return time.Duration(1+r.Int64N(max(int64(d/time.Second), 1))) * time.Second
}

// Company returns a random company name, such as "Hirthe Group".
func (f *Faker) Company() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, lastNames) + " " + pick(r, companySuffixes) })
}

// City returns a random city name.
func (f *Faker) City() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, cities) })
}

// State returns the name of a random US state, such as "Texas".
func (f *Faker) State() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, states) })
}

// PostalCode returns a random five-digit postal code, such as "04102".
func (f *Faker) PostalCode() string {
	return draw(f, func(r *rand.Rand) string { return fmt.Sprintf("%05d", 501+r.IntN(99000)) })
}

// Country returns a random country name, such as "Portugal".
func (f *Faker) Country() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, countries).name })
}

// CountryCode returns a random two-letter ISO 3166 country code, such as "PT".
func (f *Faker) CountryCode() string {
	return draw(f, func(r *rand.Rand) string { return pick(r, countries).code })
}

// StreetAddress returns a random street address, such as "4120 Maple Avenue".
func (f *Faker) StreetAddress() string {
	return draw(f, func(r *rand.Rand) string {
		return fmt.Sprintf("%d %s %s", 1+r.IntN(9999), pick(r, streetNames), pick(r, streetSuffixes))
	})
}

// PhoneNumber returns a random phone number in the reserved 555 fiction range,
// such as "(412) 555-0187".
func (f *Faker) PhoneNumber() string {
	return draw(f, func(r *rand.Rand) string {
		return fmt.Sprintf("(%d) 555-%04d", 201+r.IntN(780), 100+r.IntN(100))
	})
}

// URL returns a random HTTPS URL on one of the reserved example domains.
func (f *Faker) URL() string {
	return draw(f, func(r *rand.Rand) string {
		return "https://" + pick(r, words) + "." + pick(r, emailDomains)
	})
}

// IPv4 returns a random IPv4 address in a documentation range (192.0.2.0/24,
// 198.51.100.0/24, or 203.0.113.0/24) so it never targets a real host.
func (f *Faker) IPv4() string {
	return draw(f, func(r *rand.Rand) string {
		return pick(r, []string{"192.0.2", "198.51.100", "203.0.113"}) + "." + strconv.Itoa(1+r.IntN(254))
	})
}

// IPv6 returns a random IPv6 address in the 2001:db8::/32 documentation range,
// such as "2001:db8:85a3:8d3:1319:8a2e:370:7348".
func (f *Faker) IPv6() string {
	return draw(f, func(r *rand.Rand) string {
		groups := []string{"2001", "db8"}
		for range 6 {
			groups = append(groups, strconv.FormatUint(r.Uint64N(1<<16), 16))
		}

		return strings.Join(groups, ":")
	})
}

// UUID returns a random version 4 UUID, such as
// "1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed".
func (f *Faker) UUID() string {
	return draw(f, func(r *rand.Rand) string {
		var b [16]byte
		for i := range b {
			b[i] = byte(r.UintN(256))
		}
		b[6] = b[6]&0x0f | 0x40
		b[8] = b[8]&0x3f | 0x80

		return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
	})
}

// ULID returns a random lowercase ULID stamped with [Faker.Now], such as
// "01jd4v9q8y6x0f3w2k7rnc5mzb".
func (f *Faker) ULID() string {
	ms := uint64(f.Now().UnixMilli())

	return draw(f, func(r *rand.Rand) string {
		hi, lo := ms<<16|r.Uint64N(1<<16), r.Uint64()
		var b [26]byte
		for i := len(b) - 1; i >= 0; i-- {
			b[i] = crockford[lo&31]
			lo = lo>>5 | hi<<59
			hi >>= 5
		}

		return string(b[:])
	})
}

// crockford is the alphabet of Crockford's base32, which a ULID is written
// in.
const crockford = "0123456789abcdefghjkmnpqrstvwxyz"

const alphanumerics = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// Alphanumeric returns a random string of length ASCII letters and digits. It
// panics if length is negative.
func (f *Faker) Alphanumeric(length int) string {
	if length < 0 {
		panic("factory: Alphanumeric requires a non-negative length")
	}

	return draw(f, func(r *rand.Rand) string {
		b := make([]byte, length)
		for i := range b {
			b[i] = alphanumerics[r.IntN(len(alphanumerics))]
		}

		return string(b)
	})
}

// Password returns a bcrypt hash of "password" so tests can authenticate as
// factory-created users. Faker computes the hash once with f.Hasher and reuses
// it on subsequent calls so creating many users only hashes once.
//
// Password panics if f.Hasher fails to hash, which happens only when its
// configured rounds fall outside [hash.MinRounds] and [hash.MaxRounds].
func (f *Faker) Password() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.password == "" {
		hashed, err := f.Hasher.Make("password")
		if err != nil {
			panic("factory: the faker's hasher can't hash a password: " + err.Error())
		}
		f.password = hashed
	}

	return f.password
}

// Unique returns a [Unique] generator backed by f that avoids repeating values
// within the same method, which is useful for columns with a unique index:
//
//	Email: fake.Unique().Email(),
//
// Uniqueness is tracked in memory across f and any fakers derived from it with
// [Faker.With], not against existing database rows.
func (f *Faker) Unique() Unique {
	return Unique{f}
}

// Unique generates values that its [Faker] has not previously returned from the
// same method. After ten consecutive collisions on a text method, Unique
// appends an incrementing counter (such as "ayla.hirthe.2@example.net") so it
// never runs out of values.
type Unique struct {
	f *Faker
}

// draws is how many repeated values Unique draws before it adds a number.
const draws = 10

func numbered(value string, n int) string {
	return value + " " + strconv.Itoa(n)
}

// Name returns a full name not previously returned by Unique.Name.
func (u Unique) Name() string {
	return u.text("name", u.f.Name, numbered)
}

// FirstName returns a first name not previously returned by Unique.FirstName.
func (u Unique) FirstName() string {
	return u.text("first_name", u.f.FirstName, numbered)
}

// LastName returns a last name not previously returned by Unique.LastName.
func (u Unique) LastName() string {
	return u.text("last_name", u.f.LastName, numbered)
}

// UserName returns a username not previously returned by Unique.UserName.
func (u Unique) UserName() string {
	return u.text("user_name", u.f.UserName, func(name string, n int) string { return fmt.Sprintf("%s%d", name, n) })
}

// Email returns an email address not previously returned by Unique.Email.
func (u Unique) Email() string {
	return u.text("email", u.f.Email, func(email string, n int) string {
		local, domain, _ := strings.Cut(email, "@")

		return fmt.Sprintf("%s.%d@%s", local, n, domain)
	})
}

// Word returns a word not previously returned by Unique.Word.
func (u Unique) Word() string {
	return u.text("word", u.f.Word, func(word string, n int) string { return fmt.Sprintf("%s%d", word, n) })
}

// Slug returns a slug not previously returned by Unique.Slug, such as
// "dolor-sit-amet-2".
func (u Unique) Slug() string {
	return u.text("slug", u.f.Slug, func(slug string, n int) string { return fmt.Sprintf("%s-%d", slug, n) })
}

// Company returns a company name not previously returned by Unique.Company.
func (u Unique) Company() string {
	return u.text("company", u.f.Company, numbered)
}

// PhoneNumber returns a phone number not previously returned by
// Unique.PhoneNumber, such as "(412) 555-0187 x2".
func (u Unique) PhoneNumber() string {
	return u.text("phone_number", u.f.PhoneNumber, func(phone string, n int) string { return fmt.Sprintf("%s x%d", phone, n) })
}

// URL returns an HTTPS URL not previously returned by Unique.URL.
func (u Unique) URL() string {
	return u.text("url", u.f.URL, func(url string, n int) string { return fmt.Sprintf("%s/%d", url, n) })
}

// Alphanumeric returns a random string of length ASCII letters and digits not
// previously returned by Unique.Alphanumeric. Because appending a counter would
// change the length, Alphanumeric panics after 1,000 consecutive collisions. It
// also panics if length is negative.
func (u Unique) Alphanumeric(length int) string {
	if length < 0 {
		panic("factory: Unique().Alphanumeric requires a non-negative length")
	}
	for range 1000 {
		if text := u.f.Alphanumeric(length); u.claim("alphanumeric", text) {
			return text
		}
	}

	panic(fmt.Sprintf("factory: Unique().Alphanumeric(%d) gave out nearly every string of %[1]d characters", length))
}

// Number returns an integer in the inclusive range [low, high] not previously
// returned by Unique.Number. Number panics if low is greater than high or once
// every integer in the range has been returned.
func (u Unique) Number(low, high int) int {
	if low > high {
		panic("factory: Unique().Number requires low to be less than or equal to high")
	}
	for range draws {
		n := u.f.Number(low, high)
		if u.claim("number", strconv.Itoa(n)) {
			return n
		}
	}
	for n := low; ; n++ {
		if u.claim("number", strconv.Itoa(n)) {
			return n
		}
		if n == high {
			break
		}
	}

	panic(fmt.Sprintf("factory: Unique().Number gave out every number from %d to %d", low, high))
}

// text returns a value of next that method hasn't given out. After draws
// repeats, vary adds a number to a value until it's new.
func (u Unique) text(method string, next func() string, vary func(value string, n int) string) string {
	for range draws {
		if value := next(); u.claim(method, value) {
			return value
		}
	}
	value := next()
	for n := 2; ; n++ {
		if varied := vary(value, n); u.claim(method, varied) {
			return varied
		}
	}
}

// claim records value for method, and reports whether it's new.
func (u Unique) claim(method, value string) bool {
	s := u.f.shared()
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.unique == nil {
		s.unique = map[string]map[string]bool{}
	}
	given := s.unique[method]
	if given == nil {
		given = map[string]bool{}
		s.unique[method] = given
	}
	if given[value] {
		return false
	}
	given[value] = true

	return true
}
