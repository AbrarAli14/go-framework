package str

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"time"
)

const (
	letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	digits  = "0123456789"
	symbols = `~!#$%^&*()-_.,<>?/\{}[]|:;`
)

// Random returns a cryptographically random string of n ASCII letters and
// digits, suitable for tokens and secrets:
//
//	token := str.Random(40)
//
// Random reads from [crypto/rand]. If n is zero or negative, it returns an
// empty string.
func Random(n int) string {
	alphabet := letters + digits
	b := make([]byte, max(n, 0))
	for i := range b {
		b[i] = alphabet[below(len(alphabet))]
	}

	return string(b)
}

// Password returns a cryptographically random password of n characters drawn
// from ASCII letters, digits, and symbols. When n is 3 or more, the result is
// guaranteed to include at least one character from each group.
func Password(n int) string {
	pools := []string{letters, digits, symbols}
	shuffle(pools)
	b := make([]byte, 0, max(n, 0))
	for _, pool := range pools[:min(max(n, 0), len(pools))] {
		b = append(b, pool[below(len(pool))])
	}
	all := letters + digits + symbols
	for len(b) < n {
		b = append(b, all[below(len(all))])
	}
	shuffle(b)

	return string(b)
}

// UUID generates a random version 4 UUID string, such as
// "1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed".
func UUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80

	return formatUUID(b)
}

// UUID7 generates a time-ordered version 7 UUID combining the current Unix
// timestamp in milliseconds with random bits. Values sort chronologically by
// creation millisecond, making them well suited for database primary keys;
// values created within the same millisecond sort in random order.
func UUID7() string {
	var b [16]byte
	rand.Read(b[6:])
	putMilliseconds(b[:6])
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80

	return formatUUID(b)
}

func formatUUID(b [16]byte) string {
	h := hex.EncodeToString(b[:])

	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// crockford is the base-32 alphabet used by ULIDs, omitting I, L, O, and U.
const crockford = "0123456789abcdefghjkmnpqrstvwxyz"

// ULID generates a 26-character lowercase Universally Unique Lexicographically
// Sortable Identifier such as "01arz3ndektsv4rrffq69g5fav", combining the
// current Unix timestamp in milliseconds with random bits. Values sort
// chronologically as both text and bytes; values created within the same
// millisecond sort in random order.
func ULID() string {
	var b [16]byte
	putMilliseconds(b[:6])
	rand.Read(b[6:])

	hi, lo := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	var id [26]byte
	for i := 25; i >= 0; i-- {
		id[i] = crockford[lo&31]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}

	return string(id[:])
}

func putMilliseconds(b []byte) {
	var ms [8]byte
	binary.BigEndian.PutUint64(ms[:], uint64(time.Now().UnixMilli()))
	copy(b, ms[2:])
}

// below returns a random number from 0 to n-1, each as likely as the others.
func below(n int) int {
	bound := uint64(n)
	limit := -bound % bound
	var b [8]byte
	for {
		rand.Read(b[:])
		if r := binary.BigEndian.Uint64(b[:]); r >= limit {
			return int(r % bound)
		}
	}
}

func shuffle[T any](items []T) {
	for i := len(items) - 1; i > 0; i-- {
		j := below(i + 1)
		items[i], items[j] = items[j], items[i]
	}
}
