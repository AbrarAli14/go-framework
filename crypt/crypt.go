// Package crypt encrypts and decrypts values using AES with the application's
// keys.
//
// [EncryptString] and [DecryptString] use the keys configured on the
// application in ctx, passing the request in a handler or the context of a job,
// listener, or command:
//
//	payload, err := crypt.EncryptString(r, token)
//	if err != nil {
//		return web.Fail(err)
//	}
//
//	token, err := crypt.DecryptString(r, payload)
//
// [Encrypter] encrypts values into base64-encoded JSON payloads using AES-CBC
// with an HMAC-SHA256 MAC or AES-GCM. Decryption tries the current key first
// and then each previous key, so you can rotate APP_KEY without invalidating
// existing ciphertexts. Call [New] to build an [Encrypter] with your own keys:
//
//	encrypter, err := crypt.New(key, crypt.AES256CBC)
//	if err != nil {
//		return err
//	}
//
//	payload := encrypter.EncryptString("secret")
//	secret, err := encrypter.DecryptString(payload)
//
// To encrypt database columns automatically on read and write, use the
// [Encrypted] generic field type on your models.
package crypt

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"strings"
	"sync"

	"go.laravel.com/internal/scope"
)

// Cipher identifies the AES encryption algorithm used by an [Encrypter]. The
// zero value is [AES256CBC].
type Cipher int

const (
	// AES256CBC selects AES-256 in CBC mode authenticated with HMAC-SHA256.
	AES256CBC Cipher = iota
	// AES128CBC selects AES-128 in CBC mode authenticated with HMAC-SHA256.
	AES128CBC
	// AES256GCM selects AES-256 in GCM authenticated encryption mode.
	AES256GCM
	// AES128GCM selects AES-128 in GCM authenticated encryption mode.
	AES128GCM
)

var cipherNames = map[Cipher]string{
	AES256CBC: "aes-256-cbc",
	AES128CBC: "aes-128-cbc",
	AES256GCM: "aes-256-gcm",
	AES128GCM: "aes-128-gcm",
}

// ParseCipher parses a cipher name such as "aes-256-gcm", ignoring case. It
// returns an error if name is not a supported cipher.
func ParseCipher(name string) (Cipher, error) {
	for c, n := range cipherNames {
		if strings.EqualFold(n, name) {
			return c, nil
		}
	}

	return 0, fmt.Errorf("crypt: the cipher %q isn't supported; supported ciphers are aes-128-cbc, aes-256-cbc, aes-128-gcm, and aes-256-gcm", name)
}

// String returns the cipher's uppercase name, such as "AES-256-CBC".
func (c Cipher) String() string {
	return strings.ToUpper(cipherNames[c])
}

// KeySize returns the required key length in bytes for c (16 for AES-128, 32
// for AES-256).
func (c Cipher) KeySize() int {
	if c == AES128CBC || c == AES128GCM {
		return 16
	}

	return 32
}

// UnmarshalText parses text as a cipher name using [ParseCipher] and stores the
// result in c.
func (c *Cipher) UnmarshalText(text []byte) error {
	parsed, err := ParseCipher(string(text))
	if err != nil {
		return err
	}
	*c = parsed

	return nil
}

func (c Cipher) aead() bool {
	return c == AES256GCM || c == AES128GCM
}

func (c Cipher) ivSize() int {
	if c.aead() {
		return 12
	}

	return aes.BlockSize
}

const gcmTagSize = 16

// Sentinel errors returned by encryption and decryption operations. Match them
// with [errors.Is].
var (
	// ErrInvalidPayload is returned when a payload is not valid base64-encoded
	// encrypted JSON or has an IV of the wrong length.
	ErrInvalidPayload = errors.New("crypt: the payload is invalid")
	// ErrInvalidMAC is returned when a CBC payload's HMAC does not match any
	// configured key, indicating tampering or a wrong key.
	ErrInvalidMAC = errors.New("crypt: the MAC is invalid")
	// ErrDecrypt is returned when ciphertext decryption, padding verification,
	// GCM tag authentication, or JSON decoding fails.
	ErrDecrypt = errors.New("crypt: could not decrypt the data")
	// ErrMissingKey is returned when no application encryption key (APP_KEY) is
	// configured.
	ErrMissingKey = errors.New("crypt: no application encryption key has been specified; run `go run . key:generate` to create one")
)

// Encrypter encrypts values with its current key and decrypts payloads using
// the current key or any configured previous key. It is safe for concurrent
// use.
type Encrypter struct {
	keys   [][]byte // the current key, then the previous keys
	cipher Cipher
	// blocks are the AES ciphers of keys, which are safe for concurrent
	// use, so each key's schedule is expanded once.
	blocks []cipher.Block
	// aeads are the GCM ciphers of keys when cipher is an AEAD mode.
	aeads []cipher.AEAD
	// macPools pool HMAC-SHA256 hashers per key for CBC mode.
	macPools []sync.Pool
}

// New returns an [Encrypter] configured with cipher, current key, and optional
// previous keys for decrypting rotated payloads. Each key may be raw bytes or a
// "base64:"-prefixed string as returned by [GenerateKey] and stored in APP_KEY.
// New returns [ErrMissingKey] if key is empty, or an error if any key is not
// valid base64 or does not match [Cipher.KeySize].
func New(key string, cipher Cipher, previous ...string) (*Encrypter, error) {
	if key == "" {
		return nil, ErrMissingKey
	}

	current, err := parseKey(key, cipher)
	if err != nil {
		return nil, err
	}

	keys := [][]byte{current}
	for i, p := range previous {
		k, err := parseKey(p, cipher)
		if err != nil {
			return nil, fmt.Errorf("crypt: key %d of APP_PREVIOUS_KEYS isn't a valid %s key; list previous keys as they were set in APP_KEY, with their base64: prefix", i+1, cipher)
		}
		keys = append(keys, k)
	}

	return newEncrypter(keys, cipher), nil
}

func newEncrypter(keys [][]byte, c Cipher) *Encrypter {
	e := &Encrypter{keys: keys, cipher: c}
	if c.aead() {
		e.aeads = make([]cipher.AEAD, len(keys))
	} else {
		e.blocks = make([]cipher.Block, len(keys))
		e.macPools = make([]sync.Pool, len(keys))
	}
	for i, k := range keys {
		// parseKey already verified that k is a valid AES key size.
		block, _ := aes.NewCipher(k)
		if c.aead() {
			e.aeads[i], _ = cipher.NewGCM(block)
		} else {
			e.blocks[i] = block
			e.macPools[i].New = func() any { return hmac.New(sha256.New, k) }
		}
	}

	return e
}

func parseKey(key string, cipher Cipher) ([]byte, error) {
	raw := []byte(key)
	if encoded, ok := strings.CutPrefix(key, "base64:"); ok {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, errors.New("crypt: the application encryption key isn't valid base64")
		}
		raw = decoded
	}

	if len(raw) != cipher.KeySize() {
		return nil, fmt.Errorf("crypt: the application encryption key is %d bytes, but %s needs %d; run `go run . key:generate --force` to replace it", len(raw), cipher, cipher.KeySize())
	}

	return raw, nil
}

// GenerateKey generates a random key sized for cipher and returns it in the
// "base64:..." format expected by APP_KEY.
func GenerateKey(cipher Cipher) string {
	key := make([]byte, cipher.KeySize())
	rand.Read(key)

	return "base64:" + base64.StdEncoding.EncodeToString(key)
}

// Cipher returns the [Cipher] configured on e.
func (e *Encrypter) Cipher() Cipher {
	return e.cipher
}

// Keys returns the raw encryption keys held by e. The first element is the
// current key used for encryption, followed by any previous keys accepted
// during decryption.
func (e *Encrypter) Keys() [][]byte {
	return e.keys
}

// EncryptString encrypts value with the current key and returns the
// base64-encoded payload.
func (e *Encrypter) EncryptString(value string) string {
	return e.encrypt([]byte(value))
}

// DecryptString decrypts a payload produced by [Encrypter.EncryptString],
// trying the current key first and then each previous key. It returns
// [ErrInvalidPayload], [ErrInvalidMAC], or [ErrDecrypt] if decryption fails.
func (e *Encrypter) DecryptString(payload string) (string, error) {
	plaintext, _, err := e.decrypt(payload)

	return string(plaintext), err
}

// Encrypt encodes value as JSON and encrypts it with the current key. Use
// [Encrypter.EncryptString] when encrypting a plain string without JSON
// encoding.
func (e *Encrypter) Encrypt(value any) (string, error) {
	plaintext, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("crypt: couldn't serialize the data for encryption: %w", err)
	}

	return e.encrypt(plaintext), nil
}

// Decrypt decrypts a payload produced by [Encrypter.Encrypt] and decodes its
// JSON as T:
//
//	token, err := encrypter.Decrypt[OAuthToken](payload)
//
// It returns [ErrInvalidPayload], [ErrInvalidMAC], or [ErrDecrypt] if
// decryption or JSON decoding fails.
func (e *Encrypter) Decrypt[T any](payload string) (T, error) {
	var value T
	plaintext, _, err := e.decrypt(payload)
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal(plaintext, &value); err != nil {
		return value, ErrDecrypt
	}

	return value, nil
}

// EncryptString encrypts value using the keys of the application in ctx, as
// [Encrypter.EncryptString] does. It returns [ErrMissingKey] if the application
// has no APP_KEY, and panics if ctx does not carry an application scope.
func EncryptString(ctx context.Context, value string) (string, error) {
	e, err := encrypter(ctx, "crypt.EncryptString")
	if err != nil {
		return "", err
	}

	return e.EncryptString(value), nil
}

// DecryptString decrypts a payload produced by [EncryptString] using the keys
// of the application in ctx, as [Encrypter.DecryptString] does. It returns
// [ErrMissingKey] if the application has no APP_KEY, or [ErrInvalidPayload],
// [ErrInvalidMAC], or [ErrDecrypt] if decryption fails. It panics if ctx does
// not carry an application scope.
func DecryptString(ctx context.Context, payload string) (string, error) {
	e, err := encrypter(ctx, "crypt.DecryptString")
	if err != nil {
		return "", err
	}

	return e.DecryptString(payload)
}

// Encrypt encodes value as JSON and encrypts it using the keys of the
// application in ctx, as [Encrypter.Encrypt] does. It returns [ErrMissingKey]
// if the application has no APP_KEY, and panics if ctx does not carry an
// application scope.
func Encrypt(ctx context.Context, value any) (string, error) {
	e, err := encrypter(ctx, "crypt.Encrypt")
	if err != nil {
		return "", err
	}

	return e.Encrypt(value)
}

// Decrypt decrypts a payload produced by [Encrypt] and decodes its JSON as T
// using the keys of the application in ctx:
//
//	token, err := crypt.Decrypt[OAuthToken](r, payload)
//
// It returns [ErrMissingKey] if the application has no APP_KEY, or
// [ErrInvalidPayload], [ErrInvalidMAC], or [ErrDecrypt] if decryption or JSON
// decoding fails. It panics if ctx does not carry an application scope.
func Decrypt[T any](ctx context.Context, payload string) (T, error) {
	var zero T
	e, err := encrypter(ctx, "crypt.Decrypt")
	if err != nil {
		return zero, err
	}

	return e.Decrypt[T](payload)
}

// From returns the [Encrypter] configured for the application in ctx. It
// returns [ErrMissingKey] if the application has no APP_KEY, and panics if ctx
// does not carry an application scope.
func From(ctx context.Context) (*Encrypter, error) {
	return encrypter(ctx, "crypt.From")
}

func encrypter(ctx context.Context, function string) (*Encrypter, error) {
	return scope.Get[interface{ Encrypter() (*Encrypter, error) }](ctx, function).Encrypter()
}

// payload is the wire format shared with Laravel's other implementations, so
// the field order and the empty mac and tag strings must stay as they are.
type payload struct {
	IV    string `json:"iv"`
	Value string `json:"value"`
	MAC   string `json:"mac"`
	Tag   string `json:"tag"`
}

// mac writes the HMAC-SHA256 of iv and value under key i into dst.
func (e *Encrypter) mac(i int, iv, value []byte, dst *[sha256.Size]byte) []byte {
	h := e.macPools[i].Get().(hash.Hash)
	h.Reset()
	h.Write(iv)
	h.Write(value)
	sum := h.Sum(dst[:0])
	e.macPools[i].Put(h)

	return sum
}

func (e *Encrypter) encrypt(plaintext []byte) string {
	var ivBuf [aes.BlockSize]byte
	iv := ivBuf[:e.cipher.ivSize()]
	rand.Read(iv)

	var ivB64Buf [24]byte
	ivB64Len := base64.StdEncoding.EncodedLen(len(iv))
	base64.StdEncoding.Encode(ivB64Buf[:ivB64Len], iv)
	ivB64 := ivB64Buf[:ivB64Len]

	var padStack [256]byte
	var valB64Stack [384]byte
	var valB64 []byte
	var macHexBuf [sha256.Size * 2]byte
	var macHex []byte
	var tagB64Buf [24]byte
	var tagB64 []byte

	if e.cipher.aead() {
		sealed := e.aeads[0].Seal(buffer(padStack[:], len(plaintext)+gcmTagSize)[:0], iv, plaintext, nil)
		tagAt := len(sealed) - gcmTagSize
		valB64 = buffer(valB64Stack[:], base64.StdEncoding.EncodedLen(tagAt))
		base64.StdEncoding.Encode(valB64, sealed[:tagAt])
		tagLen := base64.StdEncoding.EncodedLen(gcmTagSize)
		base64.StdEncoding.Encode(tagB64Buf[:tagLen], sealed[tagAt:])
		tagB64 = tagB64Buf[:tagLen]
	} else {
		n := aes.BlockSize - len(plaintext)%aes.BlockSize
		padded := buffer(padStack[:], len(plaintext)+n)
		copy(padded, plaintext)
		for i := len(plaintext); i < len(padded); i++ {
			padded[i] = byte(n)
		}
		cipher.NewCBCEncrypter(e.blocks[0], iv).CryptBlocks(padded, padded)
		valB64 = buffer(valB64Stack[:], base64.StdEncoding.EncodedLen(len(padded)))
		base64.StdEncoding.Encode(valB64, padded)
		var sum [sha256.Size]byte
		hex.Encode(macHexBuf[:], e.mac(0, ivB64, valB64, &sum))
		macHex = macHexBuf[:]
	}

	// Exact wire format of payload{IV, Value, MAC, Tag}:
	// {"iv":"...","value":"...","mac":"...","tag":"..."}
	jsonLen := 35 + len(ivB64) + len(valB64) + len(macHex) + len(tagB64)
	var jsonStack [512]byte
	buf := buffer(jsonStack[:], jsonLen)[:0]
	buf = append(buf, `{"iv":"`...)
	buf = append(buf, ivB64...)
	buf = append(buf, `","value":"`...)
	buf = append(buf, valB64...)
	buf = append(buf, `","mac":"`...)
	buf = append(buf, macHex...)
	buf = append(buf, `","tag":"`...)
	buf = append(buf, tagB64...)
	buf = append(buf, `"}`...)

	return base64.StdEncoding.EncodeToString(buf)
}

// buffer returns the first n bytes of stack, or a new slice when stack is too
// small.
func buffer(stack []byte, n int) []byte {
	if n <= len(stack) {
		return stack[:n]
	}

	return make([]byte, n)
}

// decrypt returns the plaintext, and whether a previous key decrypted it.
func (e *Encrypter) decrypt(encoded string) ([]byte, bool, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, false, ErrInvalidPayload
	}

	var p payload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, false, ErrInvalidPayload
	}

	iv, errIV := base64.StdEncoding.DecodeString(p.IV)
	ciphertext, errValue := base64.StdEncoding.DecodeString(p.Value)
	tag, errTag := base64.StdEncoding.DecodeString(p.Tag)
	if errIV != nil || errValue != nil || errTag != nil || len(iv) != e.cipher.ivSize() {
		return nil, false, ErrInvalidPayload
	}

	if e.cipher.aead() {
		return e.decryptGCM(iv, ciphertext, tag)
	}

	return e.decryptCBC(p, iv, ciphertext, tag)
}

func (e *Encrypter) decryptCBC(p payload, iv, ciphertext, tag []byte) ([]byte, bool, error) {
	if len(tag) != 0 {
		return nil, false, ErrDecrypt
	}

	var want [sha256.Size]byte
	if len(p.MAC) != hex.EncodedLen(len(want)) {
		return nil, false, ErrInvalidMAC
	}
	if _, err := hex.Decode(want[:], []byte(p.MAC)); err != nil {
		return nil, false, ErrInvalidMAC
	}

	iv64, value64 := []byte(p.IV), []byte(p.Value)
	var sum [sha256.Size]byte
	for i := range e.keys {
		if !hmac.Equal(e.mac(i, iv64, value64, &sum), want[:]) {
			continue
		}
		if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
			return nil, false, ErrDecrypt
		}

		plaintext := make([]byte, len(ciphertext))
		cipher.NewCBCDecrypter(e.blocks[i], iv).CryptBlocks(plaintext, ciphertext)
		plaintext, err := unpad(plaintext)

		return plaintext, i > 0, err
	}

	return nil, false, ErrInvalidMAC
}

func (e *Encrypter) decryptGCM(iv, ciphertext, tag []byte) ([]byte, bool, error) {
	if len(tag) != gcmTagSize {
		return nil, false, ErrDecrypt
	}

	sealed := append(ciphertext, tag...)
	for i, aead := range e.aeads {
		if plaintext, err := aead.Open(nil, iv, sealed, nil); err == nil {
			return plaintext, i > 0, nil
		}
	}

	return nil, false, ErrDecrypt
}

func unpad(plaintext []byte) ([]byte, error) {
	n := int(plaintext[len(plaintext)-1])
	if n == 0 || n > aes.BlockSize || n > len(plaintext) {
		return nil, ErrDecrypt
	}
	for _, b := range plaintext[len(plaintext)-n:] {
		if int(b) != n {
			return nil, ErrDecrypt
		}
	}

	return plaintext[:len(plaintext)-n], nil
}
