package aws

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// UnsignedPayload stands in for the hash of a body that isn't signed, so
// the body streams without being read twice. Only S3 accepts it.
const UnsignedPayload = "UNSIGNED-PAYLOAD"

// PayloadHash returns the hash of a body that a signature covers.
func PayloadHash(body []byte) string {
	sum := sha256.Sum256(body)

	return hex.EncodeToString(sum[:])
}

// A Signer signs requests to one AWS service in one region with Signature
// Version 4.
type Signer struct {
	Credentials Provider
	// Region is the region the requests go to, such as us-east-1.
	Region string
	// Service is the service's signing name, such as s3, ses, or sqs.
	Service string
}

// Sign adds the Authorization header to req, signing its host, its
// Content-Type, its x-amz-* headers, its query, and a body whose hash is
// payloadHash: [PayloadHash] of the body, or [UnsignedPayload] on S3.
func (s Signer) Sign(ctx context.Context, req *http.Request, payloadHash string) error {
	credentials, err := s.Credentials.Retrieve(ctx)
	if err != nil {
		return err
	}
	s.signAt(credentials, req, payloadHash, time.Now())

	return nil
}

func (s Signer) signAt(credentials Credentials, req *http.Request, payloadHash string, now time.Time) {
	stamp := now.UTC().Format("20060102T150405Z")
	req.Header.Set("X-Amz-Date", stamp)
	if s.Service == "s3" {
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	}
	if credentials.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", credentials.SessionToken)
	}

	headers := map[string]string{"host": cmp.Or(req.Host, req.URL.Host)}
	for name, values := range req.Header {
		if name := strings.ToLower(name); strings.HasPrefix(name, "x-amz-") || name == "content-type" {
			headers[name] = strings.Join(values, ",")
		}
	}
	names := slices.Sorted(maps.Keys(headers))
	var canonical strings.Builder
	for _, name := range names {
		canonical.WriteString(name + ":" + strings.Join(strings.Fields(headers[name]), " ") + "\n")
	}
	signed := strings.Join(names, ";")

	request := strings.Join([]string{req.Method, canonicalPath(req.URL), Query(req.URL.Query()), canonical.String(), signed, payloadHash}, "\n")
	scope := s.scope(stamp)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+credentials.AccessKeyID+"/"+scope+", SignedHeaders="+signed+", Signature="+s.signature(credentials, stamp, scope, request))
}

// Presign returns link with a signature in its query that lets anyone send
// method to it until lifetime has passed, without a body hash, as S3's
// presigned URLs work.
func (s Signer) Presign(ctx context.Context, method string, link *url.URL, lifetime time.Duration) (string, error) {
	credentials, err := s.Credentials.Retrieve(ctx)
	if err != nil {
		return "", err
	}

	return s.presignAt(credentials, method, link, lifetime, time.Now()), nil
}

func (s Signer) presignAt(credentials Credentials, method string, link *url.URL, lifetime time.Duration, now time.Time) string {
	stamp := now.UTC().Format("20060102T150405Z")
	scope := s.scope(stamp)

	query := link.Query()
	query.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	query.Set("X-Amz-Credential", credentials.AccessKeyID+"/"+scope)
	query.Set("X-Amz-Date", stamp)
	query.Set("X-Amz-Expires", strconv.Itoa(int(lifetime/time.Second)))
	query.Set("X-Amz-SignedHeaders", "host")
	if credentials.SessionToken != "" {
		query.Set("X-Amz-Security-Token", credentials.SessionToken)
	}

	canonical := Query(query)
	request := strings.Join([]string{method, canonicalPath(link), canonical, "host:" + link.Host + "\n", "host", UnsignedPayload}, "\n")

	signed := *link
	signed.RawQuery = canonical + "&X-Amz-Signature=" + s.signature(credentials, stamp, scope, request)

	return signed.String()
}

func (s Signer) scope(stamp string) string {
	return stamp[:8] + "/" + s.Region + "/" + s.Service + "/aws4_request"
}

func (s Signer) signature(credentials Credentials, stamp, scope, request string) string {
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + PayloadHash([]byte(request))

	key := hmacSHA256([]byte("AWS4"+credentials.SecretAccessKey), stamp[:8])
	for _, part := range []string{s.Region, s.Service, "aws4_request"} {
		key = hmacSHA256(key, part)
	}

	return hex.EncodeToString(hmacSHA256(key, toSign))
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))

	return mac.Sum(nil)
}

// canonicalPath returns the path as it's sent, or / for none.
func canonicalPath(link *url.URL) string {
	return cmp.Or(link.EscapedPath(), "/")
}

// Query sorts query by name and escapes it as SigV4 does, for a request's
// RawQuery, so the request sends what [Signer.Sign] signs.
func Query(query url.Values) string {
	var pairs []string
	for _, name := range slices.Sorted(maps.Keys(query)) {
		for _, value := range slices.Sorted(slices.Values(query[name])) {
			pairs = append(pairs, Escape(name, false)+"="+Escape(value, false))
		}
	}

	return strings.Join(pairs, "&")
}

// Escape escapes every byte but the unreserved characters, as SigV4
// requires, keeping slashes when path is set. Build a request's path and
// query with it, so the request sends what was signed.
func Escape(value string, path bool) string {
	const hexDigits = "0123456789ABCDEF"

	var escaped strings.Builder
	for i := range len(value) {
		b := value[i]
		switch {
		case 'A' <= b && b <= 'Z', 'a' <= b && b <= 'z', '0' <= b && b <= '9', b == '-', b == '.', b == '_', b == '~', path && b == '/':
			escaped.WriteByte(b)
		default:
			escaped.Write([]byte{'%', hexDigits[b>>4], hexDigits[b&0xf]})
		}
	}

	return escaped.String()
}
