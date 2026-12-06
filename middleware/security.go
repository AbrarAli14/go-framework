package middleware

import "go.laravel.com/web"

// SecurityHeaders attaches two default security headers to every response:
//
//   - X-Frame-Options: SAMEORIGIN prevents other origins from embedding your
//     pages in an iframe to guard against clickjacking.
//   - X-Content-Type-Options: nosniff instructs browsers to honor the declared
//     Content-Type instead of MIME-sniffing uploaded content as scripts.
//
// SecurityHeaders runs as global middleware so error pages and static files
// receive these headers as well. If the response already sets either header,
// SecurityHeaders preserves the existing value.
//
// Because global middleware runs before routing, individual routes cannot
// exclude it. To allow another site to frame a specific page, such as an
// embeddable widget, move SecurityHeaders into the web middleware group and
// exclude it on that route:
//
//	m.Remove(middleware.SecurityHeaders{})
//	m.Web.Prepend(middleware.SecurityHeaders{})
//
//	route.Get("/widget", widget.Show).Without(middleware.SecurityHeaders{})
type SecurityHeaders struct{}

// Handle runs next and sets X-Frame-Options and X-Content-Type-Options on the
// response when those headers are not already present.
func (SecurityHeaders) Handle(r *web.Request, next web.Next) *web.Response {
	res := next(r)
	if res.Header.Get("X-Frame-Options") == "" {
		res.Header.Set("X-Frame-Options", "SAMEORIGIN")
	}
	if res.Header.Get("X-Content-Type-Options") == "" {
		res.Header.Set("X-Content-Type-Options", "nosniff")
	}

	return res
}
