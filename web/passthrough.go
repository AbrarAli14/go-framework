package web

import (
	"io"
	"net/http"
	"slices"
	"strings"
)

var strippedProxyHeaders = [...]string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
	"Set-Cookie",
}

// Proxy streams an upstream [*http.Response] directly to the client with its
// status code, headers, and body:
//
//	res, err := httpclient.EnsureSuccessful().Stream(r, http.MethodGet, "https://files.example.com/reports/42.pdf")
//	if err != nil {
//		return web.Fail(err)
//	}
//
//	return web.Proxy(res)
//
// The upstream body is streamed without buffering the full payload in memory
// and is closed when streaming finishes or the client disconnects. Proxy
// strips hop-by-hop headers (such as Connection and Transfer-Encoding) and
// Set-Cookie so upstream cookies cannot be set on your domain. You can chain
// status or header changes on the returned [*Response] before returning it.
func Proxy(res *http.Response) *Response {
	out := Stream(func(w io.Writer) error {
		defer res.Body.Close()
		_, err := io.Copy(w, res.Body)

		return err
	})
	out.Status = res.StatusCode
	out.Header.Del("Content-Type")
	for key, values := range res.Header {
		out.Header[key] = slices.Clone(values)
	}
	for _, names := range res.Header.Values("Connection") {
		for name := range strings.SplitSeq(names, ",") {
			out.Header.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range strippedProxyHeaders {
		out.Header.Del(name)
	}

	return out
}
