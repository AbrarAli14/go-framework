package laravel

import (
	"context"
	"html/template"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"go.laravel.com/config"
	"go.laravel.com/internal/views"
	"go.laravel.com/internal/viewset"
	"go.laravel.com/view"
)

func viewNamespaces(packages map[string]fs.FS) map[string]fs.FS {
	namespaces := views.Namespaces()
	maps.Copy(namespaces, packages)

	return namespaces
}

// newViews parses the application's views with those of Laravel and its
// packages, with Laravel's functions, then the packages', then the
// application's. In debug mode, the application's views are read from
// resources/views on disk when it's there, and read again when they change,
// so an edit shows without a restart.
func newViews(cfg *config.Config, namespaces map[string]fs.FS, packages []func(ctx context.Context) template.FuncMap, options Options) (*viewset.Set, error) {
	app, reload := options.Views, false
	if dir := filepath.Join(cfg.App.BasePath, "resources", "views"); cfg.App.Debug && app != nil {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			app, reload = os.DirFS(dir), true
		}
	}

	return viewset.New(viewset.Options{
		Namespaces: namespaces,
		App:        app,
		Reload:     reload,
		Helpers:    view.Funcs,
		Funcs:      otherViewFuncs(packages, options.ViewFuncs),
	})
}

func otherViewFuncs(packages []func(ctx context.Context) template.FuncMap, app func(ctx context.Context) template.FuncMap) func(ctx context.Context) template.FuncMap {
	if app != nil {
		packages = append(slices.Clip(packages), app)
	}
	if len(packages) == 0 {
		return nil
	}

	return func(ctx context.Context) template.FuncMap {
		funcs := template.FuncMap{}
		for _, own := range packages {
			maps.Copy(funcs, own(ctx))
		}

		return funcs
	}
}
