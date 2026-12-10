package storage

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"iter"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// local keeps files in a directory. Each operation opens the directory as
// an [os.Root], so no path, symbolic link included, reaches outside it.
type local struct {
	root   string
	mount  string
	public bool
}

// dir opens the disk's directory, creating it when create is set.
func (l *local) dir(create bool) (*os.Root, error) {
	if create {
		if err := os.MkdirAll(l.root, 0o755); err != nil {
			return nil, err
		}
	}

	return os.OpenRoot(l.root)
}

func (l *local) open(_ context.Context, name string) (*File, error) {
	root, err := l.dir(false)
	if err != nil {
		return nil, notExist("open", name, err)
	}
	defer root.Close()

	file, err := root.Open(name)
	if err != nil {
		return nil, beneathFile("open", name, err)
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	if err != nil {
		file.Close()
		return nil, err
	}

	return &File{Metadata: localMetadata(name, info), path: name, content: file}, nil
}

func (l *local) stat(_ context.Context, name string) (Metadata, error) {
	root, err := l.dir(false)
	if err != nil {
		return Metadata{}, notExist("stat", name, err)
	}
	defer root.Close()

	info, err := root.Stat(name)
	if err != nil {
		return Metadata{}, beneathFile("stat", name, err)
	}
	if !info.Mode().IsRegular() {
		return Metadata{}, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}

	return localMetadata(name, info), nil
}

func localMetadata(name string, info fs.FileInfo) Metadata {
	return Metadata{Size: info.Size(), ContentType: contentType(name), LastModified: info.ModTime()}
}

// contentType returns the type that name's extension implies, or "".
func contentType(name string) string {
	return mime.TypeByExtension(path.Ext(name))
}

// write writes to a temporary file beside the destination and renames it
// into place once r is read, so readers never see half a file. Files stay
// readable only by the application's user unless the disk is public.
func (l *local) write(ctx context.Context, name string, r io.Reader) error {
	root, err := l.dir(true)
	if err != nil {
		return err
	}
	defer root.Close()

	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	temporary := path.Join(path.Dir(name), temporaryPrefix+rand.Text())
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	_, err = io.Copy(file, r)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && l.public {
		err = file.Chmod(0o644)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(temporary, name)
	}
	if err != nil {
		_ = root.Remove(temporary)
	}

	return err
}

func (l *local) delete(_ context.Context, name string) error {
	root, err := l.dir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()

	info, err := root.Lstat(name)
	if errors.Is(beneathFile("delete", name, err), fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &fs.PathError{Op: "delete", Path: name, Err: errors.New("is a directory: use DeleteDirectory")}
	}

	return root.Remove(name)
}

func (l *local) rename(name, destination string) error {
	root, err := l.dir(false)
	if err != nil {
		return notExist("rename", name, err)
	}
	defer root.Close()

	info, err := root.Stat(name)
	if err != nil {
		return beneathFile("rename", name, err)
	}
	if !info.Mode().IsRegular() {
		return &fs.PathError{Op: "rename", Path: name, Err: fs.ErrNotExist}
	}
	if dir := path.Dir(destination); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	return root.Rename(name, destination)
}

func (l *local) list(_ context.Context, directory string, recursive, directories bool) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		root, err := l.dir(false)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			yield("", err)
			return
		}
		defer root.Close()

		files := root.FS()
		pending := []string{cmp.Or(directory, ".")}
		for len(pending) > 0 {
			dir := pending[0]
			pending = pending[1:]
			entries, err := fs.ReadDir(files, dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				yield("", err)
				return
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), temporaryPrefix) || entry.Type()&fs.ModeSymlink != 0 {
					continue
				}
				name := path.Join(dir, entry.Name())
				if entry.IsDir() && recursive {
					pending = append(pending, name)
				}
				if entry.IsDir() == directories && (entry.IsDir() || entry.Type().IsRegular()) && !yield(name, nil) {
					return
				}
			}
		}
	}
}

func (l *local) makeDirectory(_ context.Context, name string) error {
	root, err := l.dir(true)
	if err != nil {
		return err
	}
	defer root.Close()

	return root.MkdirAll(name, 0o755)
}

func (l *local) directoryExists(_ context.Context, name string) (bool, error) {
	root, err := l.dir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer root.Close()

	info, err := root.Stat(name)
	if errors.Is(beneathFile("stat", name, err), fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return info.IsDir(), nil
}

func (l *local) deleteDirectory(_ context.Context, name string) error {
	root, err := l.dir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()

	info, err := root.Stat(name)
	if errors.Is(beneathFile("delete", name, err), fs.ErrNotExist) || err == nil && !info.IsDir() {
		return nil
	}
	if err != nil {
		return err
	}

	return root.RemoveAll(name)
}

// sameFile reports whether name on l and destination on other are one
// file, so copying or moving it there would destroy it.
func (l *local) sameFile(name string, other *local, destination string) bool {
	a, err := os.Stat(filepath.Join(l.root, filepath.FromSlash(name)))
	if err != nil {
		return false
	}
	b, err := os.Stat(filepath.Join(other.root, filepath.FromSlash(destination)))

	return err == nil && os.SameFile(a, b)
}

// sameRoot reports whether l and other keep their files in one directory.
func (l *local) sameRoot(other *local) bool {
	a, errA := os.Stat(l.root)
	b, errB := os.Stat(other.root)
	if errA != nil || errB != nil {
		return filepath.Clean(l.root) == filepath.Clean(other.root)
	}

	return os.SameFile(a, b)
}

// beneathFile reports a path that runs through a file, such as
// report.pdf/draft, as a missing file, since nothing can be there.
func beneathFile(op, name string, err error) error {
	if errors.Is(err, syscall.ENOTDIR) {
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}

	return err
}

// notExist reports a disk whose directory doesn't exist yet as a missing
// file.
func notExist(op, name string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}

	return err
}
