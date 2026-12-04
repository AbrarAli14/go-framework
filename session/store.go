package session

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.laravel.com/internal/scope"
)

// Store persists encoded session payloads between requests. Built-in stores
// include [MemoryStore], [FileStore], and [DatabaseStore]; package redis
// provides a Redis store, and cookie sessions store payloads directly in the
// browser cookie.
//
// Read returns nil, nil when no session exists for id or when the session has
// expired.
//
// Write stores payload under id. When write.Existing is true, Read found the
// session at the start of the request, and a concurrent request (such as a
// sign-out) may have destroyed it in the meantime. In that case, Write must
// update the payload only if the session still exists so a destroyed session
// is not resurrected. When write.Existing is false, Write creates the session
// or replaces an expired entry.
//
// Destroy deletes the session for id. Destroying a missing session returns
// nil.
type Store interface {
	Read(ctx context.Context, id string) ([]byte, error)
	Write(ctx context.Context, id string, payload []byte, write Write) error
	Destroy(ctx context.Context, id string) error
}

// Write carries request metadata passed to [Store.Write] when saving a
// session.
type Write struct {
	// Existing reports whether the store held the session at the start of the
	// request. It is false for new sessions and after [Session.Regenerate].
	Existing bool
	// IP is the client's IP address as resolved by trusted proxies.
	IP string
	// UserAgent is the request's User-Agent header, truncated to 500
	// characters.
	UserAgent string
	// UserID is the signed-in user's ID stored at [UserIDKey], or "" for a
	// guest.
	UserID string
}

// UserSessions is an optional interface for a [Store] that indexes sessions by
// user ID so it can terminate a user's other sessions, such as after a
// password change.
type UserSessions interface {
	DestroyOthers(ctx context.Context, userID, except string) error
}

// GarbageCollector is an optional interface for a [Store] that requires
// periodic cleanup of expired sessions. [go.laravel.com/middleware.StartSession]
// invokes CollectGarbage on roughly one in fifty requests.
type GarbageCollector interface {
	CollectGarbage(ctx context.Context) error
}

// MemoryStore keeps sessions in process memory. Sessions are lost when the
// process exits, making MemoryStore suitable for tests and local development.
type MemoryStore struct {
	lifetime time.Duration

	mu       sync.Mutex
	sessions map[string]memorySession
}

type memorySession struct {
	payload []byte
	written time.Time
}

// NewMemoryStore returns a [MemoryStore] whose sessions expire after being
// idle for lifetime.
func NewMemoryStore(lifetime time.Duration) *MemoryStore {
	return &MemoryStore{lifetime: lifetime, sessions: map[string]memorySession{}}
}

// Read returns the payload stored under id, or nil, nil if the session is
// missing or expired.
func (m *MemoryStore) Read(ctx context.Context, id string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	session, ok := m.sessions[id]
	if !ok || scope.Now(ctx).Sub(session.written) > m.lifetime {
		return nil, nil
	}

	return session.payload, nil
}

// Write stores payload under id. If write.Existing is true and the session was
// already destroyed, Write does nothing and returns nil.
func (m *MemoryStore) Write(ctx context.Context, id string, payload []byte, write Write) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, stored := m.sessions[id]; write.Existing && !stored {
		return nil
	}
	m.sessions[id] = memorySession{payload: payload, written: scope.Now(ctx)}

	return nil
}

// Destroy removes the session stored under id.
func (m *MemoryStore) Destroy(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.sessions, id)

	return nil
}

// CollectGarbage removes all sessions that have been idle longer than the
// store's lifetime.
func (m *MemoryStore) CollectGarbage(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for id, session := range m.sessions {
		if scope.Now(ctx).Sub(session.written) > m.lifetime {
			delete(m.sessions, id)
		}
	}

	return nil
}

// FileStore stores each session in a file named after its session ID. Locking
// is process-local, so each server process should use its own directory.
type FileStore struct {
	dir      string
	lifetime time.Duration

	// mu coordinates readers with writers and deleters: writes and removals hold
	// the write lock so Windows does not reject concurrent opens/renames/removals
	// with sharing violations, while Write keeps its existence check atomic with
	// the rename.
	mu sync.RWMutex
}

// NewFileStore returns a [FileStore] that writes session files in dir,
// creating dir on the first write. Sessions expire after being idle for
// lifetime.
func NewFileStore(dir string, lifetime time.Duration) *FileStore {
	return &FileStore{dir: dir, lifetime: lifetime}
}

// Read returns the payload stored in the file for id, or nil, nil if id is
// invalid, the file does not exist, or the session has expired.
func (f *FileStore) Read(ctx context.Context, id string) ([]byte, error) {
	path, err := f.path(id)
	if err != nil {
		return nil, nil
	}

	f.mu.RLock()
	defer f.mu.RUnlock()

	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if scope.Now(ctx).Sub(info.ModTime()) > f.lifetime {
		return nil, nil
	}

	return io.ReadAll(file)
}

// Write atomically writes payload to the session file for id. It returns an
// error if id is invalid or the filesystem write fails. If write.Existing is
// true and the file has been removed, Write leaves it deleted and returns nil.
func (f *FileStore) Write(ctx context.Context, id string, payload []byte, write Write) error {
	path, err := f.path(id)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return err
	}

	// Rename is atomic, so a concurrent read never sees half a session.
	temp, err := os.CreateTemp(f.dir, "."+id+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())

	if _, err := temp.Write(payload); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	now := scope.Now(ctx)
	if err := os.Chtimes(temp.Name(), now, now); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if _, err := os.Stat(path); write.Existing && errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return os.Rename(temp.Name(), path)
}

// Destroy deletes the session file for id. Missing files and invalid IDs
// return nil.
func (f *FileStore) Destroy(_ context.Context, id string) error {
	path, err := f.path(id)
	if err != nil {
		return nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}

// CollectGarbage deletes session files in the store's directory that have been
// idle longer than the configured lifetime.
func (f *FileStore) CollectGarbage(ctx context.Context) error {
	entries, err := os.ReadDir(f.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !ValidID(entry.Name()) || scope.Now(ctx).Sub(info.ModTime()) <= f.lifetime {
			continue
		}
		f.removeIfExpired(ctx, filepath.Join(f.dir, entry.Name()))
	}

	return nil
}

func (f *FileStore) removeIfExpired(ctx context.Context, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Re-check under the lock so a concurrently renewed session isn't removed
	// and Windows readers don't hit sharing violations during os.Remove.
	info, err := os.Stat(path)
	if err != nil || scope.Now(ctx).Sub(info.ModTime()) <= f.lifetime {
		return
	}
	_ = os.Remove(path)
}

// An ID becomes a file name, so only IDs this package makes are accepted.
func (f *FileStore) path(id string) (string, error) {
	if !ValidID(id) {
		return "", errors.New("session: invalid session ID")
	}

	return filepath.Join(f.dir, id), nil
}
