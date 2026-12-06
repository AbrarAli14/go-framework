package laravel

import (
	"context"
	"flag"
	"strings"

	"go.laravel.com/console"
)

type searchImportCommand struct {
	app   *App
	fresh bool
}

func (*searchImportCommand) Name() string { return "search:import" }
func (*searchImportCommand) Description() string {
	return "Import a searchable model's rows into its index"
}

func (*searchImportCommand) Arguments() []Argument {
	return []Argument{{Name: "MODEL", Description: "The searchable model to import, such as Post or models.Post", Required: true}}
}

func (cmd *searchImportCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&cmd.fresh, "fresh", false, "Remove every document from the index before importing")
}

func (cmd *searchImportCommand) Run(ctx context.Context, c *console.Console) error {
	imported, err := cmd.app.searcher.Import(ctx, c.Args[0], cmd.fresh)
	if err != nil {
		return searchCommandError(err)
	}

	// The database engine's table is the index, so an import there only
	// embeds the rows.
	switch {
	case imported.Skipped:
		c.Infof(nothingToDo, imported.Engine)
	case imported.Engine == "database" && imported.Queued:
		c.Successf("%d `%s` %s queued for embedding.", imported.Rows, imported.Model, rows(imported.Rows))
	case imported.Engine == "database":
		c.Successf("%d `%s` %s embedded.", imported.Rows, imported.Model, rows(imported.Rows))
	case imported.Queued:
		c.Successf("%d `%s` %s queued for import into index `%s`.", imported.Rows, imported.Model, rows(imported.Rows), imported.Index)
	default:
		c.Successf("%d `%s` %s imported into index `%s`.", imported.Rows, imported.Model, rows(imported.Rows), imported.Index)
	}

	return nil
}

type searchFlushCommand struct{ app *App }

func (*searchFlushCommand) Name() string { return "search:flush" }
func (*searchFlushCommand) Description() string {
	return "Remove all documents from a model's search index"
}

func (*searchFlushCommand) Arguments() []Argument {
	return []Argument{{Name: "MODEL", Description: "The searchable model whose index to flush, such as Post or models.Post", Required: true}}
}

func (cmd *searchFlushCommand) Run(ctx context.Context, c *console.Console) error {
	flushed, err := cmd.app.searcher.Flush(ctx, c.Args[0])
	if err != nil {
		return searchCommandError(err)
	}
	if flushed.Skipped {
		c.Infof(nothingToDo, flushed.Engine)
		return nil
	}
	c.Successf("Index `%s` flushed.", flushed.Index)

	return nil
}

type searchIndexCommand struct{ app *App }

func (*searchIndexCommand) Name() string { return "search:index" }
func (*searchIndexCommand) Description() string {
	return "Create each searchable model's index and update its settings"
}

func (*searchIndexCommand) Arguments() []Argument {
	return []Argument{{Name: "MODEL", Description: "The searchable models whose indexes to sync, such as Post, or every searchable model's", Many: true}}
}

func (cmd *searchIndexCommand) Run(ctx context.Context, c *console.Console) error {
	synced, err := cmd.app.searcher.SyncIndexes(ctx, c.Args...)
	for _, result := range synced {
		if result.Skipped {
			c.Infof(nothingToDo, result.Engine)
			return searchCommandError(err)
		}
		c.Successf("Index `%s` synced.", result.Index)
	}
	if err == nil && len(synced) == 0 {
		c.Info("No model is listed in `laravel.Options.Searchable`, so there's no index to create.")
	}

	return searchCommandError(err)
}

type searchDeleteIndexCommand struct{ app *App }

func (*searchDeleteIndexCommand) Name() string        { return "search:delete-index" }
func (*searchDeleteIndexCommand) Description() string { return "Delete a search index" }

func (*searchDeleteIndexCommand) Arguments() []Argument {
	return []Argument{{Name: "NAME", Description: "The searchable model whose index to delete, such as Post, or the index's name, such as posts, which SEARCH_PREFIX goes in front of", Required: true}}
}

func (cmd *searchDeleteIndexCommand) Run(ctx context.Context, c *console.Console) error {
	deleted, err := cmd.app.searcher.DeleteIndex(ctx, c.Args[0])
	switch {
	case err != nil:
		return searchCommandError(err)
	case deleted.Skipped:
		c.Infof(nothingToDo, deleted.Engine)
	case deleted.Missing:
		c.Infof("Index `%s` doesn't exist, so there's nothing to delete.", deleted.Index)
	default:
		c.Successf("Index `%s` deleted.", deleted.Index)
	}

	return nil
}

// nothingToDo is what search:import, search:flush, search:index, and
// search:delete-index print on an engine that keeps no indexes.
const nothingToDo = "The `%s` engine keeps no indexes, so there's nothing to do."

func rows(n int) string {
	if n == 1 {
		return "row"
	}

	return "rows"
}

// searchCommandError drops the "search: " prefix, which repeats the command's
// name, from the message the console prints, and keeps err for errors.Is and
// errors.As.
func searchCommandError(err error) error {
	if err == nil {
		return nil
	}
	if trimmed, ok := strings.CutPrefix(err.Error(), "search: "); ok {
		return &commandError{message: trimmed, err: err}
	}

	return err
}

type commandError struct {
	message string
	err     error
}

func (e *commandError) Error() string { return e.message }

func (e *commandError) Unwrap() error { return e.err }
