package web

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/cookie"
	"go.laravel.com/internal/reason"
	"go.laravel.com/urls"
)

// Response is the HTTP response returned by a [Handler]. It remains a mutable
// value until the [Kernel] writes it to the network, so middleware can inspect
// or modify its status, headers, and cookies after the handler returns.
type Response struct {
	// Status is the HTTP status code. Zero defaults to 200 OK.
	Status int
	// Header holds the response headers.
	Header http.Header
	// Body holds the buffered response bytes. It is nil for files, downloads,
	// and streams written directly to the connection.
	Body []byte

	stream  func(w http.ResponseWriter, r *Request)
	request *Request
	cookies []*http.Cookie
	pending []func(r *Request, res *Response) error
	err     error
	// caller is the PC that called Fail with a server error, for its log
	// line's location.
	caller uintptr
	// origin is the stack that added the first Then hook, such as a View
	// call's, for the location of a hook that fails.
	origin [4]uintptr
	view   *renderedView
	errors []*InputError
	cause  error
}

func newResponse(contentType string, body []byte) *Response {
	header := http.Header{}
	if contentType != "" {
		header["Content-Type"] = []string{contentType}
	}

	return &Response{Status: http.StatusOK, Header: header, Body: body}
}

// Text returns a 200 OK plain-text [*Response] with Content-Type
// "text/plain; charset=utf-8".
func Text(text string) *Response {
	return newResponse("text/plain; charset=utf-8", []byte(text))
}

// HTML returns a 200 OK HTML [*Response] with Content-Type
// "text/html; charset=utf-8".
func HTML(html string) *Response {
	return newResponse("text/html; charset=utf-8", []byte(html))
}

// JSON marshals value to JSON and returns a 200 OK [*Response] with
// Content-Type "application/json". If marshaling fails, the response renders
// as a 500 Internal Server Error.
func JSON(value any) *Response {
	body, err := json.Marshal(value)
	res := newResponse("application/json", body)
	if err != nil {
		res.err = fmt.Errorf("web: encoding a JSON response: %w", err)
	}

	return res
}

// Created marshals value to JSON and returns a 201 Created [*Response].
func Created(value any) *Response {
	return JSON(value).WithStatus(http.StatusCreated)
}

// NoContent returns an empty 204 No Content [*Response].
func NoContent() *Response {
	res := newResponse("", nil)
	res.Status = http.StatusNoContent

	return res
}

// Redirect returns a 302 Found redirect [*Response] to location.
func Redirect(location string) *Response {
	res := newResponse("", nil)
	res.Status = http.StatusFound
	res.Header.Set("Location", location)

	return res
}

// RedirectRoute returns a 302 Found redirect [*Response] to the named route,
// accepting route parameters the same way as [urls.Route]:
//
//	return web.RedirectRoute("posts.show", "post", &post)
//
// If the route name or parameters are invalid, the response renders as a 500
// Internal Server Error.
func RedirectRoute(name string, params ...any) *Response {
	return Redirect("").Then(func(r *Request, res *Response) error {
		location, err := urls.Route(r, name, params...)
		res.Header.Set("Location", location)

		return err
	})
}

// Back returns a 302 Found redirect [*Response] to the visitor's previous
// page: the request's Referer header when it's a path or a URL on the
// application's origin, falling back to the session's previous URL, and
// finally to the application root ("/").
func Back() *Response {
	return Redirect("").Then(func(r *Request, res *Response) error {
		res.Header.Set("Location", r.previousURL())

		return nil
	})
}

func (r *Request) previousURL() string {
	root := r.Root() + "/"
	if referer := r.Header.Get("Referer"); strings.HasPrefix(referer, root) || isLocalPath(referer) {
		return referer
	}
	if r.HasSession() {
		if previous := r.Session().PreviousURL(); previous != "" {
			return previous
		}
	}

	return root
}

// isLocalPath reports whether browsers read path as a path on this host. They
// read "//evil.example" and "/\evil.example" as another host, and drop tabs
// and newlines first, so "/\t/evil.example" is one too.
func isLocalPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && !strings.HasPrefix(path, `/\`) &&
		!strings.ContainsAny(path, "\t\r\n")
}

// Then registers a finalization hook that runs when the response meets its
// [*Request], before outer route middleware inspects it. Custom response
// builders use Then to read the request's session or headers:
//
//	func Page(component string) *web.Response {
//		return web.HTML("").Then(func(r *web.Request, res *web.Response) error {
//			// ...
//		})
//	}
//
// Returning an error from finish replaces res with the rendered error
// response.
func (res *Response) Then(finish func(r *Request, res *Response) error) *Response {
	res.pending = append(res.pending, finish)
	if res.origin[0] == 0 {
		// Skip runtime.Callers and Then.
		runtime.Callers(2, res.origin[:])
	}

	return res
}

// Cause returns the error that produced Laravel's built-in error page or JSON
// error response, or nil for normal responses and custom responses built by
// [Responder] or [Errors.Render]. On an unrendered [Fail] response returned
// directly by a handler in a unit test, Cause returns the underlying error.
func (res *Response) Cause() error {
	return cmp.Or(res.cause, res.err)
}

// WithStatus sets the HTTP status code on res and returns res.
func (res *Response) WithStatus(status int) *Response {
	res.Status = status

	return res
}

// WithHeader sets header key to value on res, replacing any existing values,
// and returns res.
func (res *Response) WithHeader(key, value string) *Response {
	res.Header.Set(key, value)

	return res
}

// WithCookie attaches cookie to res, replacing any previously attached cookie
// with the same name, path, and domain. Construct cookies with package cookie:
//
//	return web.Text("Saved").WithCookie(cookie.Forever("theme", "dark"))
//
// When the response is written, unset Path, Domain, SameSite, and Secure
// attributes inherit the session cookie defaults. Cookies larger than 4096
// bytes fail the request in debug and testing environments and are reported in
// production.
func (res *Response) WithCookie(cookie *http.Cookie) *Response {
	res.cookies = slices.DeleteFunc(res.cookies, func(existing *http.Cookie) bool {
		return existing.Name == cookie.Name && existing.Path == cookie.Path && existing.Domain == cookie.Domain
	})
	res.cookies = append(res.cookies, cookie)

	return res
}

// WithoutCookie attaches an expired cookie instructing the browser to remove
// the cookie named name using the session cookie's default path and domain.
// For cookies set with a custom path or domain, pass [cookie.Forget] to
// [Response.WithCookie] with those attributes set.
func (res *Response) WithoutCookie(name string) *Response {
	return res.WithCookie(cookie.Forget(name))
}

// Cookies returns the slice of cookies attached to res. Middleware may replace
// elements of the returned slice in place.
func (res *Response) Cookies() []*http.Cookie {
	return res.cookies
}

// With flashes value under key to the session for the next request, typically
// paired with a redirect:
//
//	return web.Back().With("status", "Profile saved.")
//
// With requires a session on the route; if no session is present, it logs a
// warning and drops the value.
func (res *Response) With(key string, value any) *Response {
	return res.Then(func(r *Request, _ *Response) error {
		if !r.HasSession() {
			r.state.kernel.logger().WarnContext(r.Context(), "data flashed with a response was dropped, since the route has no session; flash data needs the StartSession middleware", "key", key)
			return nil
		}
		r.Session().Flash(key, value)

		return nil
	})
}

// WithInput flashes the request's body input to the session as old form input
// for the next request. Password fields and keys listed in [Errors.DontFlash]
// are excluded automatically.
func (res *Response) WithInput() *Response {
	return res.Then(func(r *Request, _ *Response) error {
		if r.HasSession() {
			r.flashInput(r.data())
		}

		return nil
	})
}

// WithQuery appends URL-encoded query parameters to a redirect response's
// Location header, placing them before any "#" fragment. Empty query values
// leave the Location header unchanged.
func (res *Response) WithQuery(query url.Values) *Response {
	encoded := query.Encode()
	if encoded == "" {
		return res
	}

	return res.Then(func(_ *Request, res *Response) error {
		base, fragment, hasFragment := strings.Cut(res.Header.Get("Location"), "#")
		separator := "?"
		if strings.Contains(base, "?") {
			separator = "&"
		}
		location := base + separator + encoded
		if hasFragment {
			location += "#" + fragment
		}
		res.Header.Set("Location", location)

		return nil
	})
}

// WithFragment appends or replaces the URL fragment (after "#") on a redirect
// response's Location header.
func (res *Response) WithFragment(fragment string) *Response {
	return res.Then(func(_ *Request, res *Response) error {
		location, _, _ := strings.Cut(res.Header.Get("Location"), "#")
		res.Header.Set("Location", location+"#"+strings.TrimPrefix(fragment, "#"))

		return nil
	})
}

// finish settles what the response couldn't know until it met its request,
// such as a redirect's URL and the session's flash data. It is safe to call
// again.
func (res *Response) finish(r *Request) error {
	if res.Header == nil {
		res.Header = http.Header{}
	}
	if res.request == nil {
		res.request = r
	}
	if res.err != nil {
		return res.err
	}

	pending := res.pending
	res.pending = nil
	for _, settle := range pending {
		if err := settle(r, res); err != nil {
			return err
		}
	}

	if location := res.Header.Get("Location"); strings.ContainsAny(location, "\r\n\x00") {
		return fmt.Errorf("web: can't redirect to %q: it isn't a valid header value", location)
	}

	return nil
}

// write sends the response to the client.
func (res *Response) write(w http.ResponseWriter, r *Request) {
	header := w.Header()
	maps.Copy(header, res.Header)
	for _, cookie := range res.cookies {
		http.SetCookie(w, r.finishCookie(cookie))
	}

	if res.stream != nil {
		res.stream(w, cmp.Or(res.request, r))
		return
	}

	status := res.status()
	if bodyAllowed(status) {
		header.Set("Content-Length", strconv.Itoa(len(res.Body)))
	}
	w.WriteHeader(status)
	if bodyAllowed(status) && r.Method != http.MethodHead {
		w.Write(res.Body)
	}
}

func (res *Response) status() int {
	return cmp.Or(res.Status, http.StatusOK)
}

func bodyAllowed(status int) bool {
	return status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}

// File serves the local file at path inline in the browser, supporting HTTP
// Range and conditional requests. Content-Type is inferred from the filename
// unless set explicitly. Relative paths resolve against the application base
// path, and missing files return 404 Not Found.
func File(path string) *Response {
	return fileResponse(path, "inline", "")
}

// Download serves the local file at path as a browser download saved under
// name, or under the file's own base name when name is empty. Relative path
// resolution, Range requests, and 404 behavior match [File].
//
// To delete a temporary file after the response finishes, register cleanup
// with [Request.OnFinish]:
//
//	r.OnFinish(func() { os.Remove(path) })
func Download(path, name string) *Response {
	return fileResponse(path, "attachment", cmp.Or(name, filepath.Base(path)))
}

func fileResponse(path, kind, name string) *Response {
	res := newResponse("", nil)
	if name != "" {
		res.Header.Set("Content-Disposition", contentDisposition(kind, name))
	}

	return res.Then(func(r *Request, res *Response) error {
		if !filepath.IsAbs(path) {
			path = filepath.Join(config.From(r).App.BasePath, path)
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return &Error{Status: http.StatusNotFound, Err: err}
		}

		res.stream = func(w http.ResponseWriter, r *Request) { serveFile(w, r, path, name) }

		return nil
	})
}

func serveFile(w http.ResponseWriter, r *Request, path, name string) {
	file, err := os.Open(path)
	if err != nil {
		http.Error(w, reason.Phrase(http.StatusNotFound), http.StatusNotFound)
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		http.Error(w, reason.Phrase(http.StatusNotFound), http.StatusNotFound)
		return
	}

	contentName := filepath.Base(path)
	if mime.TypeByExtension(filepath.Ext(name)) != "" {
		contentName = name
	}

	serveContent(w, r, contentName, info.ModTime(), file)
}

// serveContent sends content, answering range and conditional requests.
func serveContent(w http.ResponseWriter, r *Request, name string, modified time.Time, content io.ReadSeeker) {
	request := r.Request
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// Range and conditional headers describe a GET. On a POST that
		// answers with a file, they would turn the file into a 412.
		request = r.Request.Clone(r.Context())
		for _, name := range []string{"Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
			request.Header.Del(name)
		}
	}

	http.ServeContent(w, request, name, modified, content)
}

// Attachment streams content as a browser download named name without
// buffering the full payload in memory. If content implements [io.Closer],
// Attachment closes it when streaming finishes. Content-Type is inferred from
// name's extension unless set explicitly.
//
// For a file on disk, prefer [Download], which also supports Range requests.
func Attachment(name string, content io.Reader) *Response {
	return StreamDownload(name, func(w io.Writer) error {
		if closer, ok := content.(io.Closer); ok {
			defer closer.Close()
		}
		_, err := io.Copy(w, content)

		return err
	})
}

// StreamDownload streams generated content as a browser download named name,
// such as a CSV export of database rows:
//
//	return web.StreamDownload("users.csv", func(w io.Writer) error {
//		rows := csv.NewWriter(w)
//		// Write each user...
//		rows.Flush()
//
//		return rows.Error()
//	})
//
// Streaming lifecycle and error handling match [Stream]. Content-Type is
// inferred from name's extension unless set explicitly.
func StreamDownload(name string, produce func(w io.Writer) error) *Response {
	contentType := cmp.Or(mime.TypeByExtension(filepath.Ext(name)), "application/octet-stream")

	return Stream(produce).
		WithHeader("Content-Type", contentType).
		WithHeader("Content-Disposition", contentDisposition("attachment", name))
}

// contentDisposition returns a Content-Disposition value with an ASCII
// filename for every browser and, when the name has more than ASCII, the
// exact name in filename*, as RFC 6266 defines.
func contentDisposition(kind, name string) string {
	var fallback strings.Builder
	for _, char := range name {
		switch {
		case char == '%':
		case char < ' ' || char >= 0x7f || char == '"' || char == '\\' || char == '/':
			fallback.WriteByte('_')
		default:
			fallback.WriteRune(char)
		}
	}

	ascii := fallback.String()
	value := fmt.Sprintf(`%s; filename="%s"`, kind, ascii)
	if ascii == name {
		return value
	}

	var exact strings.Builder
	for _, b := range []byte(name) {
		if b < 0x80 && (isAlphanumeric(b) || strings.IndexByte("!#$&+-.^_`|~", b) >= 0) {
			exact.WriteByte(b)
		} else {
			fmt.Fprintf(&exact, "%%%02X", b)
		}
	}

	return value + "; filename*=UTF-8''" + exact.String()
}

func isAlphanumeric(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
