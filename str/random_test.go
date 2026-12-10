package str_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.laravel.com/str"
)

func TestRandomUsesEveryLetterAndDigit(t *testing.T) {
	s := str.Random(4000)

	if len(s) != 4000 {
		t.Fatalf("len = %d, want 4000", len(s))
	}
	for _, c := range "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789" {
		if !strings.ContainsRune(s, c) {
			t.Errorf("%c is missing", c)
		}
	}
	if strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
		t.Errorf("%q has characters besides letters and digits", s)
	}
}

func TestPasswordHasEachKindOfCharacter(t *testing.T) {
	for range 50 {
		p := str.Password(3)
		if len(p) != 3 || !strings.ContainsAny(p, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") ||
			!strings.ContainsAny(p, "0123456789") || !strings.ContainsAny(p, `~!#$%^&*()-_.,<>?/\{}[]|:;`) {
			t.Fatalf("Password(3) = %q, want a letter, a digit, and a symbol", p)
		}
	}
	if p := str.Password(0); p != "" {
		t.Errorf("Password(0) = %q", p)
	}
	if p := str.Password(32); len(p) != 32 {
		t.Errorf("len(Password(32)) = %d", len(p))
	}
}

func TestUUIDs(t *testing.T) {
	v4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	v7 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	first, second := str.UUID(), str.UUID()
	if !v4.MatchString(first) {
		t.Errorf("UUID() = %q, want a version 4 UUID", first)
	}
	if first == second {
		t.Error("two UUIDs are equal")
	}

	before := time.Now().UnixMilli()
	id := str.UUID7()
	if !v7.MatchString(id) {
		t.Fatalf("UUID7() = %q, want a version 7 UUID", id)
	}
	if ms, _ := strconv.ParseInt(strings.ReplaceAll(id, "-", "")[:12], 16, 64); ms < before || ms > time.Now().UnixMilli() {
		t.Errorf("UUID7 %q holds %d ms, want the time it was made, %d", id, ms, before)
	}
	time.Sleep(2 * time.Millisecond)
	if later := str.UUID7(); later <= id {
		t.Errorf("a later UUID7 %q sorts before %q", later, id)
	}
}

func TestULID(t *testing.T) {
	before := time.Now().UnixMilli()
	id := str.ULID()

	if !regexp.MustCompile(`^[0-7][0-9a-hjkmnp-tv-z]{25}$`).MatchString(id) {
		t.Fatalf("ULID() = %q, want 26 lowercase characters of Crockford's base 32", id)
	}
	var ms int64
	for _, c := range id[:10] {
		ms = ms<<5 | int64(strings.IndexRune("0123456789abcdefghjkmnpqrstvwxyz", c))
	}
	if ms < before || ms > time.Now().UnixMilli() {
		t.Errorf("ULID %q holds %d ms, want the time it was made, %d", id, ms, before)
	}
	time.Sleep(2 * time.Millisecond)
	if later := str.ULID(); later <= id {
		t.Errorf("a later ULID %q sorts before %q", later, id)
	}
}
