package laravel

import (
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"slices"

	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
	"go.laravel.com/routing"
	"go.laravel.com/storage"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

// mountDisks serves each local disk that has a mount at its mount, after
// the routes, so a route at the same path wins. Each is a fallback named
// storage.<disk>, such as storage.public.
func mountDisks(router *routing.Router, cfg config.Filesystems) {
	for _, name := range slices.Sorted(maps.Keys(cfg.Disks)) {
		if local, ok := cfg.Disks[name].(config.LocalDisk); ok && local.Mount != "" {
			router.Prefix(local.Mount).Match([]string{http.MethodGet, http.MethodPut}, "/{path...}", mountedDisk{name: name, public: local.Public}.serve).
				Middleware(web.MiddlewareFunc(unparsedBody)).
				Name("storage." + name)
		}
	}
}

// unparsedBody leaves the request body unread for the handler, as on a route
// that [routing.Router.Handle] registers, so an upload stores the bytes it
// sent even when its content type is one the router would parse as a form.
func unparsedBody(r *web.Request, next web.Next) *web.Response {
	route := r.Route()
	route.Standard = true
	r.SetRoute(route)

	return next(r)
}

// A mountedDisk is a local disk that the application serves.
type mountedDisk struct {
	name   string
	public bool
}

// serve answers requests for the disk's files. A public disk's files
// download without a signature. Every other request needs a temporary URL
// for its operation: a download, or an upload that PUTs the file.
func (m mountedDisk) serve(r *web.Request) *web.Response {
	upload := r.Method == http.MethodPut

	query := r.URL.Query()
	if !m.public || upload || query.Has("operation") {
		operation := "download"
		if upload {
			operation = "upload"
		}
		// No ignored parameter may change what a signature allows.
		signed := *scope.Get[interface{ URLs() *urls.Generator }](r, "laravel.mountDisks").URLs()
		signed.Ignore = nil
		if !slices.Equal(query["operation"], []string{operation}) || len(query["expires"]) != 1 || signed.Verify(r.URL) != nil {
			return web.Abort(http.StatusNotFound)
		}
	}

	disk := storage.From(r).Disk(m.name)
	path := r.PathValue("path")
	if !upload {
		res := web.DiskFile(disk, path)
		if !m.public {
			res.Header.Set("Cache-Control", "private, no-store")
		}

		return res
	}

	// The body streams to the disk whatever its type, so it's held to
	// the limit on uploads rather than on bodies.
	limits := r.Limits()
	limits.Body = limits.Uploads
	r.SetLimits(limits)
	err := disk.WriteStream(r.Context(), path, r.Body)
	if errors.Is(err, fs.ErrInvalid) {
		return web.Abort(http.StatusNotFound)
	}
	if err != nil {
		return web.Fail(err)
	}

	return web.NoContent()
}
