package search

import "context"

// SyncJobOf returns the queued sync of the row of the model named model
// with key, and the name of the row's lock.
func SyncJobOf(ctx context.Context, model string, key any) (any, string) {
	ix, err := from(ctx, "SyncJobOf").lookup(model)
	if err != nil {
		panic(err)
	}
	job, err := newSyncJob(ix, []any{key})
	if err != nil {
		panic(err)
	}

	return job, ix.lockName(key)
}

// UseEngine puts engine in place of the application's search engine.
func UseEngine(ctx context.Context, engine Engine) {
	from(ctx, "UseEngine").engine = engine
}

// DatabaseSQL returns the SQL and arguments of the database engine's query
// for b.
func DatabaseSQL[T any](ctx context.Context, b *Builder[T]) (string, []any, error) {
	_, ix, _, err := b.prepare(ctx)
	if err != nil {
		return "", nil, err
	}

	return b.database(ctx, ix).ToSQL(ctx)
}
