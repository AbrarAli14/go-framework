package routing

import (
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.laravel.com/web"
)

// file returns the static file the request names, or nil when there is
// none. A directory is its index.html, at the directory's path with a
// trailing slash, so the page's relative links resolve inside it.
func (d *dispatcher) file(r *web.Request) *web.Response {
	if d.static == "" || r.Method != http.MethodGet && r.Method != http.MethodHead {
		return nil
	}

	// A path that isn't clean could climb out of the directory.
	requested := r.URL.Path
	if path.Clean(requested) != strings.TrimSuffix(requested, "/") && requested != "/" || strings.ContainsAny(requested, "\\\x00") {
		return nil
	}

	name := filepath.Join(d.static, filepath.FromSlash(requested))
	info, err := os.Stat(name)
	if err != nil {
		return nil
	}

	if info.IsDir() {
		index := filepath.Join(name, "index.html")
		if indexInfo, err := os.Stat(index); err != nil || !indexInfo.Mode().IsRegular() {
			return nil
		}
		if !strings.HasSuffix(requested, "/") {
			rawPath := ""
			if r.URL.RawPath != "" {
				rawPath = r.URL.RawPath + "/"
			}
			location := url.URL{Path: requested + "/", RawPath: rawPath, RawQuery: r.URL.RawQuery}

			return web.Redirect(location.String()).WithStatus(http.StatusMovedPermanently)
		}
		name = index
	} else if !info.Mode().IsRegular() || strings.HasSuffix(requested, "/") {
		return nil
	}

	return web.File(name)
}
