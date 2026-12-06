package storage

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/internal/aws"
)

// partSize is how much of a stream an S3 write sends at a time. A stream
// that ends sooner is one plain upload.
const partSize = 8 << 20

// s3Client disables automatic gzip negotiation so S3 objects stored with
// Content-Encoding: gzip keep their stored bytes and Content-Length.
var s3Client = newS3Client()

func newS3Client() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true

	return &http.Client{Transport: transport}
}

// s3 keeps files in an S3-compatible bucket, through its REST API.
type s3 struct {
	bucket      string
	endpoint    string
	endpointURL *url.URL
	pathStyle   bool
	region      func() string
	public      string
	// private is set for a private Laravel Cloud bucket, which has no
	// public URLs.
	private     bool
	credentials aws.Provider
}

// newS3 returns the disk that cfg describes. A disk without a bucket, such
// as one whose variables aren't set on this machine, fails each operation
// with an error that says so. A disk without keys signs with the
// credentials the default AWS chain finds.
func newS3(cfg config.S3Disk) (driver, error) {
	var endpointURL *url.URL
	if cfg.Endpoint != "" {
		var err error
		endpointURL, err = parseHTTPURL(cfg.Endpoint)
		if err != nil {
			return nil, err
		}
		endpointURL.Path = strings.TrimRight(endpointURL.Path, "/")
	}
	if cfg.URL != "" {
		if _, err := parseHTTPURL(cfg.URL); err != nil {
			return nil, err
		}
	}
	if cfg.Bucket == "" {
		return unavailable{errors.New("storage: the S3 disk has no bucket: set AWS_BUCKET")}, nil
	}
	if cfg.Endpoint != "" && !cfg.PathStyle && strings.ContainsAny(cfg.Bucket, "./_") {
		return nil, fmt.Errorf("the bucket %s can't be part of a host name: set AWS_USE_PATH_STYLE_ENDPOINT", cfg.Bucket)
	}

	return &s3{
		bucket:      cfg.Bucket,
		endpoint:    strings.TrimRight(cfg.Endpoint, "/"),
		endpointURL: endpointURL,
		pathStyle:   cfg.PathStyle,
		region:      aws.Region(cfg.Region, cfg.Endpoint),
		public:      strings.TrimRight(cfg.URL, "/"),
		credentials: aws.CredentialsFor(cfg.Credentials),
	}, nil
}

func parseHTTPURL(link string) (*url.URL, error) {
	parsed, err := url.Parse(link)
	if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("%q isn't an HTTP or HTTPS URL", link)
	}

	return parsed, nil
}

// newCloud returns the Laravel Cloud bucket that cfg describes, through
// its S3-compatible API. A disk without its bucket, endpoint, or keys, such
// as one whose variables aren't set on this machine, fails each operation
// with an error that says so.
func newCloud(cfg config.CloudDisk) (driver, error) {
	keys := cfg.Credentials
	if cfg.Bucket == "" || cfg.Endpoint == "" || keys.AccessKeyID == "" || keys.SecretAccessKey == "" {
		return unavailable{errors.New("storage: the Laravel Cloud disk needs its bucket, endpoint, and access key: copy them from the Laravel Cloud dashboard")}, nil
	}
	opened, err := newS3(config.S3Disk{
		Bucket:      cfg.Bucket,
		Region:      cmp.Or(cfg.Region, "auto"),
		Endpoint:    cfg.Endpoint,
		PathStyle:   true,
		URL:         cfg.URL,
		Credentials: keys,
	})
	if err != nil {
		return nil, err
	}
	bucket := opened.(*s3)
	bucket.private = cfg.URL == ""

	return bucket, nil
}

func (s *s3) base(region string) url.URL {
	var base url.URL
	switch {
	case s.endpointURL != nil && s.pathStyle:
		base = url.URL{Scheme: s.endpointURL.Scheme, Host: s.endpointURL.Host, Path: s.endpointURL.Path + "/" + s.bucket}
	case s.endpointURL != nil:
		base = url.URL{Scheme: s.endpointURL.Scheme, Host: s.bucket + "." + s.endpointURL.Host, Path: s.endpointURL.Path}
	case s.pathStyle:
		base = url.URL{Scheme: "https", Host: "s3." + region + ".amazonaws.com", Path: "/" + s.bucket}
	default:
		base = url.URL{Scheme: "https", Host: s.bucket + ".s3." + region + ".amazonaws.com"}
	}
	base.RawPath = aws.Escape(base.Path, true)

	return base
}

func (s *s3) publicURL() string {
	if s.public != "" {
		return s.public
	}
	base := s.base(s.region())

	return base.String()
}

func (s *s3) signer(region string) aws.Signer {
	return aws.Signer{Credentials: s.credentials, Region: region, Service: "s3"}
}

func (s *s3) object(region, key string, query url.Values) *url.URL {
	link := s.base(region)
	link.Path += "/" + key
	link.RawPath += "/" + aws.Escape(key, true)
	link.RawQuery = aws.Query(query)

	return &link
}

// do sends a signed request about key, and fails with an *s3Error when S3
// answers with an error.
func (s *s3) do(ctx context.Context, method, key string, query url.Values, header http.Header, body io.Reader, length int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "", body)
	if err != nil {
		return nil, err
	}
	region := s.region()
	req.URL = s.object(region, key, query)
	req.Host = req.URL.Host
	req.ContentLength = length
	for name, values := range header {
		req.Header[name] = values
	}
	if err := s.signer(region).Sign(ctx, req, aws.UnsignedPayload); err != nil {
		return nil, fmt.Errorf("storage: S3: %w", err)
	}

	res, err := s3Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("storage: S3: %w", err)
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()

		return nil, readS3Error(res)
	}

	return res, nil
}

// send sends a request like do, for an answer whose body says nothing, and
// returns the answer's header.
func (s *s3) send(ctx context.Context, method, key string, query url.Values, header http.Header, body io.Reader, length int64) (http.Header, error) {
	res, err := s.do(ctx, method, key, query, header, body, length)
	if err != nil {
		return nil, err
	}

	return res.Header, res.Body.Close()
}

// An s3Error is an error S3 answered with.
type s3Error struct {
	status  int
	code    string
	message string
}

func (e *s3Error) Error() string {
	return fmt.Sprintf("storage: S3 answered %d %s: %s", e.status, e.code, e.message)
}

func readS3Error(res *http.Response) error {
	var body struct {
		Code    string
		Message string
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	_ = xml.Unmarshal(raw, &body)

	return &s3Error{status: res.StatusCode, code: body.Code, message: cmp.Or(body.Message, http.StatusText(res.StatusCode))}
}

// missing turns S3's answer for a key that isn't there into an error that
// matches fs.ErrNotExist.
func missing(op, key string, err error) error {
	if answered, ok := errors.AsType[*s3Error](err); ok && answered.status == http.StatusNotFound && answered.code != "NoSuchBucket" {
		return &fs.PathError{Op: op, Path: key, Err: fs.ErrNotExist}
	}

	return err
}

func s3Metadata(header http.Header, size int64) Metadata {
	modified, _ := http.ParseTime(header.Get("Last-Modified"))

	return Metadata{Size: size, ContentType: header.Get("Content-Type"), LastModified: modified}
}

func (s *s3) open(ctx context.Context, key string) (*File, error) {
	res, err := s.do(ctx, http.MethodGet, key, nil, nil, nil, 0)
	if err != nil {
		return nil, missing("open", key, err)
	}

	object := &s3Object{s3: s, ctx: ctx, key: key, etag: res.Header.Get("ETag"), size: res.ContentLength, body: res.Body}

	return &File{Metadata: s3Metadata(res.Header, res.ContentLength), path: key, content: object}, nil
}

// An s3Object reads an object as it's read. A Seek drops the response in
// progress, and the next Read asks for the rest of the object from there,
// as long as it hasn't changed since it was opened.
type s3Object struct {
	s3     *s3
	ctx    context.Context
	key    string
	etag   string
	size   int64
	offset int64
	body   io.ReadCloser
	bodyAt int64
}

func (o *s3Object) Read(p []byte) (int, error) {
	if o.size >= 0 && o.offset >= o.size {
		return 0, io.EOF
	}
	if o.body != nil && o.bodyAt != o.offset {
		o.body.Close()
		o.body = nil
	}
	if o.body == nil {
		header := http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", o.offset, o.size-1)}}
		if o.etag != "" {
			header.Set("If-Match", o.etag)
		}
		res, err := o.s3.do(o.ctx, http.MethodGet, o.key, nil, header, nil, 0)
		if err != nil {
			return 0, err
		}
		if res.StatusCode != http.StatusPartialContent {
			res.Body.Close()
			return 0, fmt.Errorf("storage: S3 answered a range request for %s with %d", o.key, res.StatusCode)
		}
		o.body, o.bodyAt = res.Body, o.offset
	}

	n, err := o.body.Read(p)
	o.offset += int64(n)
	o.bodyAt += int64(n)
	if errors.Is(err, io.EOF) && o.offset < o.size {
		err = io.ErrUnexpectedEOF
	}

	return n, err
}

func (o *s3Object) Seek(offset int64, whence int) (int64, error) {
	if o.size < 0 {
		return 0, fmt.Errorf("storage: can't seek %s without a Content-Length from S3: %w", o.key, errors.ErrUnsupported)
	}
	switch whence {
	case io.SeekCurrent:
		offset += o.offset
	case io.SeekEnd:
		offset += o.size
	}
	if offset < 0 {
		return 0, errors.New("storage: seek before the start of the file")
	}
	o.offset = offset

	return offset, nil
}

func (o *s3Object) Close() error {
	if o.body == nil {
		return nil
	}

	return o.body.Close()
}

func (s *s3) stat(ctx context.Context, key string) (Metadata, error) {
	res, err := s.do(ctx, http.MethodHead, key, nil, nil, nil, 0)
	if err != nil {
		return Metadata{}, missing("stat", key, err)
	}
	res.Body.Close()

	return s3Metadata(res.Header, res.ContentLength), nil
}

// write sends a stream that fits in one part as one upload, and a larger
// one as a multipart upload, a part at a time.
func (s *s3) write(ctx context.Context, key string, r io.Reader) error {
	header := http.Header{}
	if kind := contentType(key); kind != "" {
		header.Set("Content-Type", kind)
	}

	part := make([]byte, partSize)
	n, err := io.ReadFull(r, part)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		_, err := s.send(ctx, http.MethodPut, key, nil, header, bytes.NewReader(part[:n]), int64(n))
		return err
	}
	if err != nil {
		return err
	}

	res, err := s.do(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, header, nil, 0)
	if err != nil {
		return err
	}
	var created struct{ UploadId string }
	if err := decodeXML(res, &created); err != nil {
		return err
	}

	if err := s.upload(ctx, key, created.UploadId, part, r); err != nil {
		// The upload's parts cost money until it's aborted, even when the
		// caller has given up.
		_, abortErr := s.send(context.WithoutCancel(ctx), http.MethodDelete, key, url.Values{"uploadId": {created.UploadId}}, nil, nil, 0)

		return errors.Join(err, abortErr)
	}

	return nil
}

// upload sends the parts of a multipart upload, starting with first, and
// completes it.
func (s *s3) upload(ctx context.Context, key, id string, first []byte, r io.Reader) error {
	type completed struct {
		PartNumber int
		ETag       string
	}
	var parts []completed
	part := first
	for number := 1; ; number++ {
		if number > 10000 {
			return errors.New("storage: S3 takes at most 10,000 parts of 8 MiB in one upload")
		}
		answer, err := s.send(ctx, http.MethodPut, key, url.Values{"partNumber": {strconv.Itoa(number)}, "uploadId": {id}}, nil, bytes.NewReader(part), int64(len(part)))
		if err != nil {
			return err
		}
		parts = append(parts, completed{PartNumber: number, ETag: answer.Get("ETag")})

		n, err := io.ReadFull(r, first)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		part = first[:n]
	}

	body, err := xml.Marshal(struct {
		XMLName xml.Name    `xml:"CompleteMultipartUpload"`
		Parts   []completed `xml:"Part"`
	}{Parts: parts})
	if err != nil {
		return err
	}
	res, err := s.do(ctx, http.MethodPost, key, url.Values{"uploadId": {id}}, nil, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}

	return decodeResult(res, "CompleteMultipartUpload", "S3 couldn't complete the upload")
}

func decodeXML(res *http.Response, dst any) error {
	defer res.Body.Close()
	if err := xml.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(dst); err != nil {
		return fmt.Errorf("storage: reading S3's answer: %w", err)
	}

	return nil
}

// decodeResult reads the answer to a copy or a multipart completion, which
// S3 may answer with a 200 and an error in the body. Op and message
// describe that error.
func decodeResult(res *http.Response, op, message string) error {
	var result struct{ XMLName xml.Name }
	if err := decodeXML(res, &result); err != nil {
		return err
	}
	if result.XMLName.Local == "Error" {
		return &s3Error{status: http.StatusOK, code: op, message: message}
	}

	return nil
}

func (s *s3) delete(ctx context.Context, key string) error {
	_, err := s.send(ctx, http.MethodDelete, key, nil, nil, nil, 0)
	if errors.Is(missing("delete", key, err), fs.ErrNotExist) {
		return nil
	}

	return err
}

// copyFrom copies key from source to destination inside S3, without the
// bytes passing through the application. It reports false when S3 can't,
// such as across regions or for an object over 5 GiB, so the caller
// streams the file instead.
func (s *s3) copyFrom(ctx context.Context, source *s3, key, destination string) (bool, error) {
	if s.endpoint != source.endpoint || s.region() != source.region() {
		return false, nil
	}
	metadata, err := source.stat(ctx, key)
	if err != nil {
		return false, err
	}
	if metadata.Size > 5<<30 {
		return false, nil
	}

	header := http.Header{"X-Amz-Copy-Source": {"/" + source.bucket + "/" + aws.Escape(key, true)}}
	res, err := s.do(ctx, http.MethodPut, destination, nil, header, nil, 0)
	if answered, ok := errors.AsType[*s3Error](err); ok && (answered.code == "AccessDenied" || answered.code == "NotImplemented") {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := decodeResult(res, "CopyObject", "S3 couldn't copy "+key); err != nil {
		return false, err
	}

	return true, nil
}

func (s *s3) list(ctx context.Context, directory string, recursive, directories bool) iter.Seq2[string, error] {
	prefix := directory
	if prefix != "" {
		prefix += "/"
	}

	return s.listPrefix(ctx, prefix, recursive, directories)
}

func (s *s3) listPrefix(ctx context.Context, prefix string, recursive, directories bool) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		query := url.Values{"prefix": {prefix}}
		if !recursive || directories {
			query.Set("delimiter", "/")
		}
		for page, err := range s.pages(ctx, query) {
			if err != nil {
				yield("", err)
				return
			}

			if directories {
				for _, common := range page.CommonPrefixes {
					if !yield(strings.TrimSuffix(common.Prefix, "/"), nil) {
						return
					}
					if recursive {
						for nested, err := range s.listPrefix(ctx, common.Prefix, true, true) {
							if !yield(nested, err) || err != nil {
								return
							}
						}
					}
				}
			} else {
				for _, object := range page.Contents {
					if !strings.HasSuffix(object.Key, "/") && !yield(object.Key, nil) {
						return
					}
				}
			}
		}
	}
}

// pages lists the objects that query asks for, a page of up to 1,000 at a
// time.
func (s *s3) pages(ctx context.Context, query url.Values) iter.Seq2[listing, error] {
	return func(yield func(listing, error) bool) {
		query.Set("list-type", "2")
		query.Set("max-keys", "1000")
		for {
			page, err := s.listPage(ctx, query)
			if !yield(page, err) || err != nil || !page.IsTruncated || page.NextContinuationToken == "" {
				return
			}
			query.Set("continuation-token", page.NextContinuationToken)
		}
	}
}

type listing struct {
	Contents []struct {
		Key string
	}
	CommonPrefixes []struct {
		Prefix string
	}
	IsTruncated           bool
	NextContinuationToken string
}

func (s *s3) listPage(ctx context.Context, query url.Values) (listing, error) {
	var page listing
	res, err := s.do(ctx, http.MethodGet, "", query, nil, nil, 0)
	if err != nil {
		return page, err
	}

	return page, decodeXML(res, &page)
}

func (s *s3) makeDirectory(ctx context.Context, key string) error {
	_, err := s.send(ctx, http.MethodPut, key+"/", nil, nil, http.NoBody, 0)

	return err
}

func (s *s3) directoryExists(ctx context.Context, key string) (bool, error) {
	page, err := s.listPage(ctx, url.Values{"list-type": {"2"}, "prefix": {key + "/"}, "max-keys": {"1"}})

	return len(page.Contents) > 0, err
}

func (s *s3) deleteDirectory(ctx context.Context, key string) error {
	for page, err := range s.pages(ctx, url.Values{"prefix": {key + "/"}}) {
		if err != nil {
			return err
		}
		for _, object := range page.Contents {
			if err := s.delete(ctx, object.Key); err != nil {
				return err
			}
		}
	}

	return nil
}

// presign returns a URL that sends method to key until lifetime has passed.
// S3 accepts lifetimes of a second to a week.
func (s *s3) presign(ctx context.Context, method, key string, lifetime time.Duration) (SignedRequest, error) {
	if lifetime < time.Second || lifetime > 7*24*time.Hour {
		return SignedRequest{}, fmt.Errorf("storage: S3 signs URLs for a second to a week, not %s", lifetime)
	}
	region := s.region()
	link, err := s.signer(region).Presign(ctx, method, s.object(region, key, nil), lifetime)
	if err != nil {
		return SignedRequest{}, fmt.Errorf("storage: S3: %w", err)
	}

	return SignedRequest{URL: link, Method: method, Header: http.Header{}}, nil
}
