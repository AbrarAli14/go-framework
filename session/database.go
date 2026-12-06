package session

import (
	"context"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/internal/scope"
)

// DatabaseStore persists sessions in a SQL database table with the columns
// id, user_id, ip_address, user_agent, payload, and last_activity (a
// timestamp). Each write records the signed-in user's ID, IP address, and
// user agent from the latest request so you can inspect or revoke active
// devices per user. DatabaseStore implements [Store], [UserSessions], and
// [GarbageCollector].
type DatabaseStore struct {
	conn     *db.DB
	table    string
	lifetime time.Duration
}

// NewDatabaseStore returns a [DatabaseStore] backed by table (such as
// "sessions") on conn. It uses the primary so the next request sees changes
// made to the session. Sessions expire after being idle for lifetime.
func NewDatabaseStore(conn *db.DB, table string, lifetime time.Duration) *DatabaseStore {
	return &DatabaseStore{conn: conn.Writer(), table: table, lifetime: lifetime}
}

// Read returns the payload for id, or nil, nil if no row exists or the session
// has expired.
func (d *DatabaseStore) Read(ctx context.Context, id string) ([]byte, error) {
	type sessionRow struct {
		Payload      string
		LastActivity time.Time
	}
	rows, err := d.query().Select("payload", "last_activity").Where("id", "=", id).Get[sessionRow](ctx)
	if err != nil || len(rows) == 0 || rows[0].LastActivity.Before(d.idleSince(ctx)) {
		return nil, err
	}

	return []byte(rows[0].Payload), nil
}

// Write saves payload and request metadata for id. When write.Existing is
// true, Write updates the row only if it still exists so a request overlapping
// a sign-out does not resurrect the session.
func (d *DatabaseStore) Write(ctx context.Context, id string, payload []byte, write Write) error {
	row := db.Values{
		"payload":       string(payload),
		"last_activity": scope.Now(ctx),
		"ip_address":    nullable(write.IP),
		"user_agent":    nullable(write.UserAgent),
		"user_id":       nullable(write.UserID),
	}
	if write.Existing {
		_, err := d.query().Where("id", "=", id).Update(ctx, row)
		return err
	}

	row["id"] = id
	_, err := d.query().Upsert(ctx, []db.Values{row}, []string{"id"}, nil)

	return err
}

// nullable returns nil for an empty value, which the column stores as null.
func nullable(value string) any {
	if value == "" {
		return nil
	}

	return value
}

// Destroy deletes the session row for id.
func (d *DatabaseStore) Destroy(ctx context.Context, id string) error {
	_, err := d.query().Where("id", "=", id).Delete(ctx)

	return err
}

// DestroyOthers deletes every session row belonging to userID except the
// session with ID except.
func (d *DatabaseStore) DestroyOthers(ctx context.Context, userID, except string) error {
	_, err := d.query().Where("user_id", "=", userID).Where("id", "<>", except).Delete(ctx)

	return err
}

// CollectGarbage deletes all session rows whose last_activity is older than
// the store's lifetime.
func (d *DatabaseStore) CollectGarbage(ctx context.Context) error {
	// Run garbage collection with its own write tracker so sweeping expired
	// sessions doesn't pin the current request's reads to the primary.
	_, err := d.query().Where("last_activity", "<", d.idleSince(ctx)).Delete(db.TrackWrites(ctx))

	return err
}

func (d *DatabaseStore) query() *db.Query {
	return db.Table(d.table).On(d.conn)
}

// idleSince returns the time before which a session's last activity means
// it has expired.
func (d *DatabaseStore) idleSince(ctx context.Context) time.Time {
	return scope.Now(ctx).Add(-d.lifetime)
}
