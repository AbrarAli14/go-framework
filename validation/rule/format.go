package rule

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
	"math/big"
	"net"
	"net/netip"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"

	"golang.org/x/net/idna"

	"go.laravel.com/numeric"
	"go.laravel.com/validation"
)

var (
	// Email requires a single valid email address such as "taylor@example.com".
	// Unicode local parts, quoted local parts (such as "first last"@example.com),
	// and internationalized domains are accepted. Display names, comments, IP
	// domain literals such as [127.0.0.1], local parts over 64 bytes, and total
	// addresses over 254 bytes fail.
	Email = Check{name: "email", passes: func(f validation.Field) bool {
		text, ok := stringValue(f.Value)
		return ok && validEmail(text)
	}}
	// URL requires an http or https URL with a valid host. Whitespace, control
	// characters, and port numbers above 65535 fail.
	URL = URLSchemes("http", "https")
	// UUID requires a 36-character hyphenated UUID.
	UUID = Check{name: "uuid", passes: func(f validation.Field) bool {
		_, ok := parseUUID(f.String())
		return ok
	}}
	// ULID requires a 26-character ULID, such as "01ARZ3NDEKTSV4RRFFQ69G5FAV".
	ULID = matching("ulid", regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$`))
	// IP requires a valid IPv4 or IPv6 address without a zone identifier.
	IP = ip("ip", func(netip.Addr) bool { return true })
	// IPv4 requires a valid IPv4 address.
	IPv4 = ip("ipv4", netip.Addr.Is4)
	// IPv6 requires a valid IPv6 address without a zone identifier.
	IPv6 = ip("ipv6", netip.Addr.Is6)
	// MACAddress requires a 6-byte MAC address, such as "00:1A:2B:3C:4D:5E".
	MACAddress = Check{name: "mac_address", passes: func(f validation.Field) bool {
		address, err := net.ParseMAC(f.String())
		return err == nil && len(address) == 6
	}}
	// HexColor requires a 3-, 4-, 6-, or 8-digit hexadecimal color prefixed with
	// "#", such as "#1e90ff" or "#fff".
	HexColor = matching("hex_color", regexp.MustCompile(`(?i)^#(?:(?:[0-9a-f]{3}){1,2}|(?:[0-9a-f]{4}){1,2})\n?$`))
	// JSON requires a valid JSON string nested at most 511 levels deep. Finite
	// numeric values and true also pass because HTML forms send them as text.
	JSON = Check{name: "json", passes: func(f validation.Field) bool {
		switch value := f.Value.(type) {
		case nil:
			return false
		case float64:
			return !math.IsNaN(value) && !math.IsInf(value, 0)
		case float32:
			v := float64(value)
			return !math.IsNaN(v) && !math.IsInf(v, 0)
		case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, big.Int:
			return true
		case *big.Int:
			return value != nil
		case numeric.Decimal:
			return validJSON(value.String())
		case bool:
			return value
		case string:
			return validJSON(value)
		default:
			rv := reflect.ValueOf(value)
			switch {
			case rv.Kind() == reflect.String:
				return validJSON(rv.String())
			case rv.Kind() == reflect.Bool:
				return rv.Bool()
			case rv.CanInt(), rv.CanUint():
				return true
			case rv.CanFloat():
				v := rv.Float()
				return !math.IsNaN(v) && !math.IsInf(v, 0)
			}
		}
		return false
	}}
	// Base64 requires strict, padded standard Base64 text without line breaks.
	Base64 = Check{name: "base64", passes: func(f validation.Field) bool {
		text, ok := stringValue(f.Value)
		if !ok || strings.ContainsAny(text, "\r\n") {
			return false
		}
		_, err := base64.StdEncoding.Strict().DecodeString(text)
		return err == nil
	}}
)

// URLSchemes requires a URL with a valid host and one of the listed schemes,
// such as URLSchemes("https", "wss").
func URLSchemes(schemes ...string) Check {
	return Check{name: "url", passes: func(f validation.Field) bool {
		text, ok := stringValue(f.Value)
		return ok && validURL(text, schemes)
	}}
}

// domains checks an email address's domain as DNS would have it.
var domains = idna.New(idna.MapForLookup(), idna.StrictDomainName(true), idna.ValidateLabels(true), idna.VerifyDNSLength(true), idna.BidiRule())

func validEmail(text string) bool {
	if strings.ContainsFunc(text, unicode.IsControl) {
		return false
	}
	at := strings.LastIndexByte(text, '@')
	if at < 0 {
		return false
	}
	local, domain := text[:at], text[at+1:]
	quoted := len(local) >= 2 && local[0] == '"' && local[len(local)-1] == '"'
	if local == "" || len(local) > 64 || !quoted && strings.ContainsFunc(local, func(r rune) bool { return unicode.IsSpace(r) || r == '(' || r == ')' }) {
		return false
	}
	ascii, err := domains.ToASCII(domain)
	if err != nil || ascii == "" || strings.HasSuffix(ascii, ".") || len(local)+1+len(ascii) > 254 {
		return false
	}
	if quoted {
		return validQuoted(local[1 : len(local)-1])
	}

	return validAtoms(local)
}

// validAtoms reports whether a local part is words of letters, digits, and
// the symbols an address allows, joined by single dots.
func validAtoms(local string) bool {
	for word := range strings.SplitSeq(local, ".") {
		if word == "" || strings.ContainsFunc(word, func(r rune) bool {
			return r < utf8.RuneSelf && !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("!#$%&'*+-/=?^_`{|}~", r))
		}) {
			return false
		}
	}

	return true
}

// validQuoted reports whether the text between a local part's quotes
// escapes every quote and backslash.
func validQuoted(text string) bool {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
			if i == len(text) {
				return false
			}
		case '"':
			return false
		}
	}

	return true
}

func validURL(text string, schemes []string) bool {
	if strings.ContainsFunc(text, func(r rune) bool {
		return r < utf8.RuneSelf && !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("!$&'()*+,-./:;=?@_~%#[]", r)) ||
			unicode.IsControl(r) || unicode.IsSpace(r)
	}) {
		return false
	}
	scheme, rest, ok := strings.Cut(text, "://")
	authority, _, _ := strings.Cut(rest, "/")
	authority, _, _ = strings.Cut(authority, "?")
	authority, _, _ = strings.Cut(authority, "#")
	if !ok || authority == "" || !slices.ContainsFunc(schemes, func(allowed string) bool { return strings.EqualFold(allowed, scheme) }) {
		return false
	}

	link, err := url.Parse(text)
	if err != nil || link.Host == "" {
		return false
	}
	if port := link.Port(); port != "" {
		if number, err := strconv.Atoi(port); err != nil || number > 65535 {
			return false
		}
	}

	return validHost(link.Hostname(), strings.HasPrefix(link.Host, "["))
}

// validHost reports whether a URL's host is an IP address or a domain. A
// host whose last label is a number must be an IPv4 address.
func validHost(host string, bracketed bool) bool {
	if host == "" {
		return false
	}
	if bracketed {
		address, err := netip.ParseAddr(host)
		return err == nil && address.Is6()
	}
	labels := strings.Split(host, ".")
	if last := labels[len(labels)-1]; last != "" && strings.Trim(last, "0123456789") == "" {
		address, err := netip.ParseAddr(host)
		return err == nil && address.Is4()
	}
	ascii, err := domains.ToASCII(host)

	return err == nil && ascii != "" && ascii != "."
}

// UUIDVersion requires a hyphenated UUID of the given version, such as 4 or 7.
func UUIDVersion(version int) Check {
	return Check{name: "uuid", passes: func(f validation.Field) bool {
		id, ok := parseUUID(f.String())
		return ok && int(id[6]>>4) == version
	}}
}

// Regex requires text that matches the regular expression pattern. Patterns
// use Go's RE2 syntax, which does not support lookarounds or backreferences.
// Regex panics if pattern is not a valid regular expression.
func Regex(pattern string) Check {
	return matching("regex", regexp.MustCompile(pattern))
}

// NotRegex requires text that does not match the regular expression pattern.
// NotRegex panics if pattern is not a valid regular expression.
func NotRegex(pattern string) Check {
	compiled := regexp.MustCompile(pattern)

	return Check{name: "not_regex", passes: func(f validation.Field) bool {
		text, ok := textOf(f)
		return ok && !compiled.MatchString(text)
	}}
}

// validJSON reports whether text is one JSON value. An object may repeat a
// name, and the value may nest at most 511 levels deep, as Laravel allows.
func validJSON(text string) bool {
	dec := jsontext.NewDecoder(strings.NewReader(text), jsontext.AllowDuplicateNames(true))
	for {
		if _, err := dec.ReadToken(); err != nil || dec.StackDepth() > 511 {
			return false
		}
		if dec.StackDepth() == 0 {
			_, err := dec.ReadToken()
			return errors.Is(err, io.EOF)
		}
	}
}

func parseUUID(text string) (uuid.UUID, bool) {
	if len(text) != 36 {
		return uuid.UUID{}, false
	}
	id, err := uuid.Parse(text)

	return id, err == nil
}

func ip(name string, version func(netip.Addr) bool) Check {
	return Check{name: name, passes: func(f validation.Field) bool {
		address, err := netip.ParseAddr(f.String())
		return err == nil && address.Zone() == "" && version(address)
	}}
}
