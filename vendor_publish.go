package laravel

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"go.laravel.com/console"
)

type vendorPublishCommand struct{ app *App }

func (*vendorPublishCommand) Name() string        { return "vendor:publish" }
func (*vendorPublishCommand) Description() string { return "Publish Laravel or package views" }

func (*vendorPublishCommand) Arguments() []Argument {
	return []Argument{
		{Name: "NAMESPACE", Description: "The views' namespace, such as mail, copied into resources/views/vendor", Required: true},
		{Name: "VIEW", Description: "The views to copy, such as button; omit them to copy every view", Many: true},
	}
}

// Run copies a namespace's views, or the ones named, into
// resources/views/vendor/<namespace>, leaving files that are already there.
func (v *vendorPublishCommand) Run(_ context.Context, c *console.Console) error {
	namespace, only := c.Args[0], c.Args[1:]
	files, ok := v.app.viewNamespaces[namespace]
	if !ok {
		names := slices.Sorted(maps.Keys(v.app.viewNamespaces))
		for i, name := range names {
			names[i] = "`" + name + "`"
		}

		return fmt.Errorf("there are no views in the `%s` namespace; use one of %s", namespace, strings.Join(names, ", "))
	}

	var names []string
	found := map[string]bool{}
	err := fs.WalkDir(files, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		ext := path.Ext(name)
		if ext != ".html" && ext != ".txt" {
			return nil
		}
		view := strings.ReplaceAll(strings.TrimSuffix(name, ext), "/", ".")
		if len(only) == 0 || slices.Contains(only, view) {
			names = append(names, name)
			found[view] = true
		}

		return nil
	})
	if err != nil {
		return err
	}
	for _, view := range only {
		if !found[view] {
			return fmt.Errorf("the `%s` namespace has no view named `%s`", namespace, view)
		}
	}

	dir := filepath.Join("resources", "views", "vendor", namespace)
	for _, name := range names {
		target := filepath.Join(dir, filepath.FromSlash(name))
		display := filepath.ToSlash(target)
		data, err := fs.ReadFile(files, name)
		if err != nil {
			return err
		}
		full := filepath.Join(v.app.Config().App.BasePath, target)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		err = createFile(full, data)
		if errors.Is(err, fs.ErrExist) {
			c.Warn("View `" + display + "` already exists, so it was left as it is.")
			continue
		}
		if err != nil {
			return err
		}
		c.Success("View copied to `" + display + "`.")
	}

	return nil
}
