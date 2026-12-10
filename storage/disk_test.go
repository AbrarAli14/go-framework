package storage_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/config"
	"go.laravel.com/storage"
)

// s3Config returns the S3 disk that LARAVEL_TEST_S3_URL names, such as
// http://minio:password@127.0.0.1:9000/laravel for MinIO's laravel bucket, or
// skips the test without it.
func s3Config(t *testing.T) config.S3Disk {
	t.Helper()

	raw := os.Getenv("LARAVEL_TEST_S3_URL")
	if raw == "" {
		t.Skip("set LARAVEL_TEST_S3_URL to test S3, such as http://minio:password@127.0.0.1:9000/laravel")
	}
	link, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	secret, _ := link.User.Password()
	cfg := config.S3Disk{
		Bucket:      strings.Trim(link.Path, "/"),
		Region:      "us-east-1",
		Endpoint:    link.Scheme + "://" + link.Host,
		PathStyle:   true,
		Credentials: config.AWSCredentials{AccessKeyID: link.User.Username(), SecretAccessKey: secret},
	}
	if err := storage.CreateBucket(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}

	return cfg
}

// cloudConfig returns the Laravel Cloud bucket that LARAVEL_TEST_CLOUD_BUCKET,
// LARAVEL_TEST_CLOUD_ENDPOINT, LARAVEL_TEST_CLOUD_KEY, and
// LARAVEL_TEST_CLOUD_SECRET describe, or skips the test without them.
func cloudConfig(t *testing.T) config.CloudDisk {
	t.Helper()

	cfg := config.CloudDisk{
		Bucket:      os.Getenv("LARAVEL_TEST_CLOUD_BUCKET"),
		Endpoint:    os.Getenv("LARAVEL_TEST_CLOUD_ENDPOINT"),
		Credentials: config.AWSCredentials{AccessKeyID: os.Getenv("LARAVEL_TEST_CLOUD_KEY"), SecretAccessKey: os.Getenv("LARAVEL_TEST_CLOUD_SECRET")},
	}
	if cfg.Bucket == "" || cfg.Endpoint == "" || cfg.Credentials.AccessKeyID == "" || cfg.Credentials.SecretAccessKey == "" {
		t.Skip("set LARAVEL_TEST_CLOUD_BUCKET, LARAVEL_TEST_CLOUD_ENDPOINT, LARAVEL_TEST_CLOUD_KEY, and LARAVEL_TEST_CLOUD_SECRET to test a disposable Laravel Cloud bucket")
	}

	return cfg
}

func open(t *testing.T, disks map[string]config.Disk) *storage.Disk {
	t.Helper()

	disk, err := storage.New(config.Filesystems{Default: "main", Disks: disks}, t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	return disk
}

// eachDisk runs test on a local disk, and on S3 when LARAVEL_TEST_S3_URL is
// set, with a directory of its own to work in.
func eachDisk(t *testing.T, test func(t *testing.T, disk *storage.Disk, dir string)) {
	t.Run("local", func(t *testing.T) {
		test(t, open(t, map[string]config.Disk{"main": config.LocalDisk{Root: t.TempDir()}}), "run")
	})
	t.Run("s3", func(t *testing.T) {
		test(t, open(t, map[string]config.Disk{"main": s3Config(t)}), "run-"+rand.Text())
	})
	t.Run("cloud", func(t *testing.T) {
		disk, dir := open(t, map[string]config.Disk{"main": cloudConfig(t)}), "laravel-"+strings.ToLower(rand.Text())
		t.Cleanup(func() {
			if err := disk.DeleteDirectory(context.Background(), dir); err != nil {
				t.Errorf("deleting the test's files from the bucket: %v", err)
			}
		})
		test(t, disk, dir)
	})
}

func collect(t *testing.T, paths func(func(string, error) bool)) []string {
	t.Helper()

	var got []string
	for path, err := range paths {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, path)
	}
	slices.Sort(got)

	return got
}

func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func TestReadingAndWriting(t *testing.T) {
	eachDisk(t, func(t *testing.T, disk *storage.Disk, dir string) {
		ctx := t.Context()
		path := dir + "/reports/monthly.csv"

		must(t, disk.Put(ctx, path, []byte("name,total\nTaylor,42\n")))
		must(t, disk.Put(ctx, path, []byte("name,total\nTaylor,43\n")))

		got, err := disk.Get(ctx, path)
		must(t, err)
		if string(got) != "name,total\nTaylor,43\n" {
			t.Errorf("Get = %q, want the second Put's contents", got)
		}

		metadata, err := disk.Stat(ctx, path)
		must(t, err)
		if metadata.Size != 21 || !strings.HasPrefix(metadata.ContentType, "text/csv") || time.Since(metadata.LastModified) > time.Minute {
			t.Errorf("Stat = %+v, want 21 bytes of text/csv modified just now", metadata)
		}

		if exists, err := disk.Exists(ctx, path); err != nil || !exists {
			t.Errorf("Exists = %v, %v, want true", exists, err)
		}
		if missing, err := disk.Missing(ctx, dir+"/reports/annual.csv"); err != nil || !missing {
			t.Errorf("Missing = %v, %v, want true", missing, err)
		}

		must(t, disk.Delete(ctx, path))
		must(t, disk.Delete(ctx, path))
		if _, err := disk.Get(ctx, path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Get after Delete = %v, want fs.ErrNotExist", err)
		}
	})
}

func TestInvalidPaths(t *testing.T) {
	disk := open(t, map[string]config.Disk{"main": config.LocalDisk{Root: t.TempDir()}})

	for _, path := range []string{"/etc/passwd", "../secrets.txt", "reports/../../secrets.txt", "", "a\\b", "a\x00b", ".laravel-storage-123"} {
		if err := disk.Put(t.Context(), path, []byte("x")); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Put(%q) = %v, want fs.ErrInvalid", path, err)
		}
	}

	must(t, disk.Put(t.Context(), "./reports//monthly.csv", []byte("x")))
	if exists, _ := disk.Exists(t.Context(), "reports/monthly.csv"); !exists {
		t.Error("Put(./reports//monthly.csv) didn't store reports/monthly.csv")
	}
}

func TestReadLimits(t *testing.T) {
	eachDisk(t, func(t *testing.T, disk *storage.Disk, dir string) {
		ctx := t.Context()
		must(t, disk.Put(ctx, dir+"/settings.json", []byte(`{"theme":"dark"}`)))

		if _, err := disk.GetWithLimit(ctx, dir+"/settings.json", 10); !errors.Is(err, storage.ErrTooLarge) {
			t.Errorf("GetWithLimit(10) = %v, want ErrTooLarge", err)
		}

		type configJSON struct {
			Theme string `json:"theme"`
		}
		settings, err := disk.JSON[configJSON](ctx, dir+"/settings.json")
		must(t, err)
		if settings.Theme != "dark" {
			t.Errorf("JSON decoded %+v", settings)
		}
	})
}

// A stream larger than S3's part size goes up in parts, and a read that
// seeks asks S3 for the rest of the file from there.
func TestStreamingLargeFiles(t *testing.T) {
	eachDisk(t, func(t *testing.T, disk *storage.Disk, dir string) {
		ctx := t.Context()
		contents := make([]byte, 17<<20+5)
		rand.Read(contents)

		must(t, disk.WriteStream(ctx, dir+"/export.bin", bytes.NewReader(contents)))

		file, err := disk.ReadStream(ctx, dir+"/export.bin")
		must(t, err)
		defer file.Close()
		if file.Size != int64(len(contents)) {
			t.Fatalf("Size = %d, want %d", file.Size, len(contents))
		}
		if _, err := file.Seek(9<<20, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		rest, err := io.ReadAll(file)
		must(t, err)
		if !bytes.Equal(rest, contents[9<<20:]) {
			t.Errorf("read %d bytes after seeking, which don't match the file's last %d", len(rest), len(contents)-9<<20)
		}
	})
}

func TestDirectories(t *testing.T) {
	eachDisk(t, func(t *testing.T, disk *storage.Disk, dir string) {
		ctx := t.Context()
		for _, path := range []string{"a.txt", "b/c.txt", "b/d/e.txt"} {
			must(t, disk.Put(ctx, dir+"/"+path, []byte(path)))
		}
		must(t, disk.MakeDirectory(ctx, dir+"/empty"))

		in := func(paths ...string) []string {
			for i, path := range paths {
				paths[i] = dir + "/" + path
			}

			return paths
		}
		for name, check := range map[string]struct {
			got, want []string
		}{
			"Files":          {collect(t, disk.Files(ctx, dir)), in("a.txt")},
			"AllFiles":       {collect(t, disk.AllFiles(ctx, dir)), in("a.txt", "b/c.txt", "b/d/e.txt")},
			"Directories":    {collect(t, disk.Directories(ctx, dir)), in("b", "empty")},
			"AllDirectories": {collect(t, disk.AllDirectories(ctx, dir)), in("b", "b/d", "empty")},
		} {
			if diff := cmp.Diff(check.want, check.got); diff != "" {
				t.Errorf("%s (-want +got):\n%s", name, diff)
			}
		}

		if exists, err := disk.DirectoryExists(ctx, dir+"/b"); err != nil || !exists {
			t.Errorf("DirectoryExists(b) = %v, %v", exists, err)
		}
		must(t, disk.DeleteDirectory(ctx, dir+"/b"))
		if diff := cmp.Diff(in("a.txt"), collect(t, disk.AllFiles(ctx, dir))); diff != "" {
			t.Errorf("AllFiles after DeleteDirectory (-want +got):\n%s", diff)
		}
		if exists, err := disk.DirectoryExists(ctx, dir+"/b"); err != nil || exists {
			t.Errorf("DirectoryExists(b) after DeleteDirectory = %v, %v", exists, err)
		}
	})
}

func TestDeleteDirectoryLeavesFiles(t *testing.T) {
	eachDisk(t, func(t *testing.T, disk *storage.Disk, dir string) {
		ctx := t.Context()
		report := dir + "/report.txt"
		must(t, disk.Put(ctx, report, []byte("important")))
		must(t, disk.Put(ctx, dir+"/nested/item.txt", []byte("nested")))

		must(t, disk.DeleteDirectory(ctx, report))
		if exists, err := disk.Exists(ctx, report); err != nil || !exists {
			t.Errorf("Exists(report.txt) after DeleteDirectory(report.txt) = %v, %v; want true, nil", exists, err)
		}
		must(t, disk.DeleteDirectory(ctx, dir+"/missing"))

		must(t, disk.DeleteDirectory(ctx, dir+"/nested"))
		if exists, err := disk.DirectoryExists(ctx, dir+"/nested"); err != nil || exists {
			t.Errorf("DirectoryExists(nested) after DeleteDirectory = %v, %v; want false, nil", exists, err)
		}
		if exists, err := disk.Exists(ctx, report); err != nil || !exists {
			t.Errorf("Exists(report.txt) after deleting sibling directory = %v, %v; want true, nil", exists, err)
		}
	})
}

func TestPathsBeneathAFileAreMissing(t *testing.T) {
	eachDisk(t, func(t *testing.T, disk *storage.Disk, dir string) {
		ctx := t.Context()
		report := dir + "/report.pdf"
		draft := report + "/draft"
		must(t, disk.Put(ctx, report, []byte("report")))

		if _, err := disk.Get(ctx, draft); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Get(report.pdf/draft) = %v, want fs.ErrNotExist", err)
		}
		if exists, err := disk.Exists(ctx, draft); err != nil || exists {
			t.Errorf("Exists(report.pdf/draft) = %v, %v; want false, nil", exists, err)
		}
		if err := disk.Move(ctx, draft, dir+"/draft.pdf"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Move(report.pdf/draft) = %v, want fs.ErrNotExist", err)
		}
		must(t, disk.Delete(ctx, draft))
		if exists, err := disk.DirectoryExists(ctx, draft); err != nil || exists {
			t.Errorf("DirectoryExists(report.pdf/draft) = %v, %v; want false, nil", exists, err)
		}
		must(t, disk.DeleteDirectory(ctx, draft))

		if got, err := disk.Get(ctx, report); err != nil || string(got) != "report" {
			t.Errorf("Get(report.pdf) = %q, %v; want the file untouched", got, err)
		}
	})
}

func TestCopyingAndMoving(t *testing.T) {
	eachDisk(t, func(t *testing.T, disk *storage.Disk, dir string) {
		ctx := t.Context()
		must(t, disk.Put(ctx, dir+"/annual.pdf", []byte("report")))

		must(t, disk.Copy(ctx, dir+"/annual.pdf", dir+"/archive/annual.pdf"))
		if err := disk.Move(ctx, dir+"/archive", dir+"/relocated"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Move of directory = %v, want fs.ErrNotExist", err)
		}
		must(t, disk.Move(ctx, dir+"/annual.pdf", dir+"/moved/annual.pdf"))

		for path, want := range map[string]bool{"annual.pdf": false, "archive/annual.pdf": true, "moved/annual.pdf": true} {
			if exists, err := disk.Exists(ctx, dir+"/"+path); err != nil || exists != want {
				t.Errorf("Exists(%s) = %v, %v, want %v", path, exists, err, want)
			}
		}
		if err := disk.Move(ctx, dir+"/moved/annual.pdf", dir+"/moved/annual.pdf"); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Move onto itself = %v, want fs.ErrInvalid", err)
		}
		if got, _ := disk.Get(ctx, dir+"/moved/annual.pdf"); string(got) != "report" {
			t.Errorf("after a Move onto itself, the file holds %q", got)
		}
	})
}

func TestTransfersBetweenDisks(t *testing.T) {
	ctx := t.Context()
	disk := open(t, map[string]config.Disk{
		"main":  config.LocalDisk{Root: t.TempDir()},
		"other": config.LocalDisk{Root: t.TempDir()},
	})
	other := disk.Disk("other")
	must(t, disk.Put(ctx, "reports/annual.pdf", []byte("report")))

	must(t, disk.CopyToDisk(ctx, "reports/annual.pdf", other, ""))
	must(t, disk.MoveToDisk(ctx, "reports/annual.pdf", other, "archive/annual.pdf"))

	if exists, _ := disk.Exists(ctx, "reports/annual.pdf"); exists {
		t.Error("MoveToDisk left the original")
	}
	for _, path := range []string{"reports/annual.pdf", "archive/annual.pdf"} {
		if got, err := other.Get(ctx, path); err != nil || string(got) != "report" {
			t.Errorf("other disk's %s = %q, %v", path, got, err)
		}
	}
}

func TestDisksAreFileSystems(t *testing.T) {
	disk := open(t, map[string]config.Disk{"main": config.LocalDisk{Root: t.TempDir()}})
	must(t, disk.Put(t.Context(), "invoices/1.pdf", []byte("%PDF")))

	var files fs.FS = disk
	got, err := fs.ReadFile(files, "invoices/1.pdf")
	if err != nil || string(got) != "%PDF" {
		t.Errorf("fs.ReadFile = %q, %v", got, err)
	}
	info, err := fs.Stat(files, "invoices/1.pdf")
	if err != nil || info.Name() != "1.pdf" || info.Size() != 4 {
		t.Errorf("fs.Stat = %v, %v", info, err)
	}
	if _, err := files.Open("invoices/2.pdf"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open of a missing file = %v, want fs.ErrNotExist", err)
	}
	if _, err := files.Open("../secrets"); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("Open(../secrets) = %v, want fs.ErrInvalid", err)
	}
}

func TestS3URLs(t *testing.T) {
	cfg := s3Config(t)
	disk := open(t, map[string]config.Disk{"main": cfg})
	ctx := t.Context()
	path := "run-" + rand.Text() + "/invoices/1 2.pdf"
	must(t, disk.Put(ctx, path, []byte("%PDF")))

	link, err := disk.URL(ctx, path)
	must(t, err)
	if want := cfg.Endpoint + "/" + cfg.Bucket + "/" + strings.ReplaceAll(path, " ", "%20"); link != want {
		t.Errorf("URL = %s, want %s", link, want)
	}

	temporary, err := disk.TemporaryURL(ctx, path, 5*time.Minute)
	must(t, err)
	res, err := http.Get(temporary)
	must(t, err)
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || string(body) != "%PDF" {
		t.Errorf("GET of the temporary URL = %d %q", res.StatusCode, body)
	}

	upload, err := disk.TemporaryUploadURL(ctx, path+".new", 5*time.Minute)
	must(t, err)
	req, _ := http.NewRequestWithContext(ctx, upload.Method, upload.URL, strings.NewReader("uploaded"))
	res, err = http.DefaultClient.Do(req)
	must(t, err)
	res.Body.Close()
	if got, err := disk.Get(ctx, path+".new"); res.StatusCode != http.StatusOK || err != nil || string(got) != "uploaded" {
		t.Errorf("PUT to the temporary upload URL = %d, then Get = %q, %v", res.StatusCode, got, err)
	}

	if _, err := disk.TemporaryURL(ctx, path, 8*24*time.Hour); err == nil {
		t.Error("TemporaryURL for 8 days succeeded, but S3 signs for a week at most")
	}
}

func TestS3CopiesInsideS3(t *testing.T) {
	cfg := s3Config(t)
	disk := open(t, map[string]config.Disk{"main": cfg, "local": config.LocalDisk{Root: t.TempDir()}})
	ctx := t.Context()
	dir := "run-" + rand.Text()
	must(t, disk.Put(ctx, dir+"/a.txt", []byte("a")))

	must(t, disk.Copy(ctx, dir+"/a.txt", dir+"/b.txt"))
	must(t, disk.MoveToDisk(ctx, dir+"/b.txt", disk.Disk("local"), "b.txt"))

	if got, err := disk.Disk("local").Get(ctx, "b.txt"); err != nil || string(got) != "a" {
		t.Errorf("local b.txt = %q, %v", got, err)
	}
	if missing, _ := disk.Missing(ctx, dir+"/b.txt"); !missing {
		t.Error("MoveToDisk left the S3 original")
	}
}

func TestReadThroughDisks(t *testing.T) {
	ctx := t.Context()
	through := func(t *testing.T, promotion config.Promotion, primary config.Disk) (*storage.Disk, *storage.Disk, *storage.Disk) {
		disk := open(t, map[string]config.Disk{
			"main":     config.ReadThroughDisk{Primary: "primary", Fallback: "fallback", Promotion: promotion},
			"primary":  primary,
			"fallback": config.LocalDisk{Root: t.TempDir()},
		})
		must(t, disk.Disk("fallback").Put(ctx, "old.txt", []byte("old")))

		return disk, disk.Disk("primary"), disk.Disk("fallback")
	}

	t.Run("a read from the fallback copies the file to the primary", func(t *testing.T) {
		disk, primary, _ := through(t, config.PromoteBestEffort, config.LocalDisk{Root: t.TempDir()})

		if got, err := disk.Get(ctx, "old.txt"); err != nil || string(got) != "old" {
			t.Fatalf("Get = %q, %v", got, err)
		}
		if got, err := primary.Get(ctx, "old.txt"); err != nil || string(got) != "old" {
			t.Errorf("primary's copy = %q, %v", got, err)
		}
	})

	t.Run("PromoteNever leaves the file on the fallback", func(t *testing.T) {
		disk, primary, _ := through(t, config.PromoteNever, config.LocalDisk{Root: t.TempDir()})

		if got, err := disk.Get(ctx, "old.txt"); err != nil || string(got) != "old" {
			t.Fatalf("Get = %q, %v", got, err)
		}
		if exists, _ := primary.Exists(ctx, "old.txt"); exists {
			t.Error("the file was copied to the primary")
		}
	})

	// A directory where the file would go makes the copy fail.
	broken := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(broken, "old.txt", "x"), 0o755))

	t.Run("a copy that fails still returns the file", func(t *testing.T) {
		disk, _, _ := through(t, config.PromoteBestEffort, config.LocalDisk{Root: broken})

		if got, err := disk.Get(ctx, "old.txt"); err != nil || string(got) != "old" {
			t.Errorf("Get = %q, %v", got, err)
		}
	})

	t.Run("PromoteRequired fails the read when the copy fails", func(t *testing.T) {
		disk, _, _ := through(t, config.PromoteRequired, config.LocalDisk{Root: broken})

		if _, err := disk.Get(ctx, "old.txt"); err == nil {
			t.Error("Get succeeded")
		}
	})

	t.Run("writes go to the primary and deletes remove both copies", func(t *testing.T) {
		disk, primary, fallback := through(t, config.PromoteNever, config.LocalDisk{Root: t.TempDir()})

		must(t, disk.Put(ctx, "new.txt", []byte("new")))
		if exists, _ := primary.Exists(ctx, "new.txt"); !exists {
			t.Error("Put didn't write to the primary")
		}

		must(t, primary.Put(ctx, "old.txt", []byte("newer")))
		must(t, disk.Delete(ctx, "old.txt"))
		for name, d := range map[string]*storage.Disk{"primary": primary, "fallback": fallback} {
			if exists, _ := d.Exists(ctx, "old.txt"); exists {
				t.Errorf("Delete left the %s's copy", name)
			}
		}
	})
}

func TestInvalidConfiguration(t *testing.T) {
	_, err := storage.New(config.Filesystems{Default: "missing", Disks: map[string]config.Disk{
		"a":     config.LocalDisk{Root: "a", Mount: "/files"},
		"b":     config.LocalDisk{Root: "b", Mount: "/files"},
		"c":     config.LocalDisk{Root: "c", Mount: "files/"},
		"loop":  config.ReadThroughDisk{Primary: "loop", Fallback: "a"},
		"s3":    config.S3Disk{Bucket: "acme", Endpoint: "objects.example.com"},
		"empty": config.LocalDisk{},
	}}, t.TempDir(), nil)

	for _, problem := range []string{
		"the a and b disks both mount /files",
		`the mount "files/" isn't a URL path`,
		"the loop disk: a read-through cycle reaches the loop disk again",
		`"objects.example.com" isn't an HTTP or HTTPS URL`,
		"a local disk needs a root",
		`FILESYSTEM_DISK is set to "missing"`,
	} {
		if err == nil || !strings.Contains(err.Error(), problem) {
			t.Errorf("New's error doesn't say %q:\n%v", problem, err)
		}
	}
}

// A built disk isn't served, so it can't have a mount or URLs, but it can
// read through to a configured disk.
func TestBuiltDisks(t *testing.T) {
	disk := open(t, map[string]config.Disk{"main": config.LocalDisk{Root: t.TempDir()}})
	ctx := t.Context()
	must(t, disk.Put(ctx, "notes/configured.txt", []byte("configured")))

	if _, err := disk.Build(config.LocalDisk{Root: t.TempDir(), Mount: "/notes"}); err == nil {
		t.Error("Build of a local disk with a mount succeeded")
	}
	built, err := disk.Build(config.LocalDisk{Root: t.TempDir(), Public: true})
	must(t, err)
	must(t, built.Put(ctx, "notes/built.txt", []byte("built")))
	if _, err := built.URL(ctx, "notes/built.txt"); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("URL on a built disk = %v, want errors.ErrUnsupported", err)
	}

	through, err := disk.Build(config.ReadThroughDisk{Primary: "main", Fallback: "main", Promotion: config.PromoteNever})
	must(t, err)
	if got, err := through.Get(ctx, "notes/configured.txt"); err != nil || string(got) != "configured" {
		t.Errorf("Get through a built read-through disk = %q, %v", got, err)
	}
}

// A disk without keys signs with the credentials the default AWS chain
// finds. When it finds none, the disk's operations fail with an error that
// says where it looked.
func TestS3DisksWithoutKeysUseTheDefaultChain(t *testing.T) {
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_PROFILE", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(name, "")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	disk := open(t, map[string]config.Disk{"main": config.S3Disk{Bucket: "acme"}})

	err := disk.Put(t.Context(), "a.txt", []byte("a"))
	if err == nil || !strings.Contains(err.Error(), "no credentials found") || !strings.Contains(err.Error(), "AWS_ACCESS_KEY_ID isn't set") {
		t.Errorf("Put = %v", err)
	}
	if _, err := disk.TemporaryURL(t.Context(), "a.txt", time.Minute); err == nil || !strings.Contains(err.Error(), "no credentials found") {
		t.Errorf("TemporaryURL = %v", err)
	}
}

// A disk without a region uses the one the AWS SDKs find, such as AWS_REGION.
func TestS3DisksWithoutARegionUseTheOneAWSFinds(t *testing.T) {
	t.Setenv("AWS_REGION", "ap-south-1")
	disk := open(t, map[string]config.Disk{"main": config.S3Disk{Bucket: "acme", Credentials: config.AWSCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret"}}})

	if link, err := disk.URL(t.Context(), "invoices/1.pdf"); err != nil || link != "https://acme.s3.ap-south-1.amazonaws.com/invoices/1.pdf" {
		t.Errorf("URL = %s, %v", link, err)
	}
	temporary, err := disk.TemporaryURL(t.Context(), "invoices/1.pdf", time.Minute)
	if err != nil || !strings.Contains(temporary, "%2Fap-south-1%2Fs3%2Faws4_request") {
		t.Errorf("TemporaryURL = %s, %v", temporary, err)
	}
}

// S3 reads a + in an object's path as a space, so a public URL escapes it,
// as the requests the disk signs do.
func TestS3URLsEscapePlusSigns(t *testing.T) {
	keys := config.AWSCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret"}
	disk := open(t, map[string]config.Disk{
		"main": config.S3Disk{Bucket: "acme", Region: "us-east-1", Credentials: keys},
		"cdn":  config.S3Disk{Bucket: "acme", Region: "us-east-1", URL: "https://cdn.example.com", Credentials: keys},
	})

	if link, err := disk.URL(t.Context(), "photos/a+b 1.jpg"); err != nil || link != "https://acme.s3.us-east-1.amazonaws.com/photos/a%2Bb%201.jpg" {
		t.Errorf("URL = %s, %v", link, err)
	}
	if link, err := disk.Disk("cdn").URL(t.Context(), "photos/a+b 1.jpg"); err != nil || link != "https://cdn.example.com/photos/a%2Bb%201.jpg" {
		t.Errorf("URL with a custom URL = %s, %v", link, err)
	}
	temporary, err := disk.TemporaryURL(t.Context(), "photos/a+b 1.jpg", time.Minute)
	if err != nil || !strings.HasPrefix(temporary, "https://acme.s3.us-east-1.amazonaws.com/photos/a%2Bb%201.jpg?") {
		t.Errorf("TemporaryURL = %s, %v", temporary, err)
	}
}

// A Laravel Cloud bucket's visibility applies to all of its files, so only
// a public bucket has public URLs, and a disk missing its keys fails each
// operation rather than stopping the application.
func TestCloudBucketsWithoutTheNetwork(t *testing.T) {
	keys := config.AWSCredentials{AccessKeyID: "key", SecretAccessKey: "secret"}
	endpoint := "https://account.r2.cloudflarestorage.com"
	disk := open(t, map[string]config.Disk{
		"main":    config.CloudDisk{Bucket: "fls-private", Endpoint: endpoint, Credentials: keys},
		"avatars": config.CloudDisk{Bucket: "fls-public", Endpoint: endpoint, Credentials: keys, URL: "https://fls-public.laravel.cloud/"},
		"unset":   config.CloudDisk{Bucket: "fls-unset", Endpoint: endpoint},
	})
	ctx := t.Context()

	if link, err := disk.URL(ctx, "invoices/1.pdf"); !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), "private bucket") {
		t.Errorf("URL on a private bucket = %q, %v, want errors.ErrUnsupported", link, err)
	}
	if link, err := disk.Disk("avatars").URL(ctx, "avatars/1 2.png"); err != nil || link != "https://fls-public.laravel.cloud/avatars/1%202.png" {
		t.Errorf("URL on a public bucket = %q, %v", link, err)
	}

	temporary, err := disk.TemporaryURL(ctx, "invoices/1.pdf", 5*time.Minute)
	must(t, err)
	if !strings.HasPrefix(temporary, endpoint+"/fls-private/invoices/1.pdf?") || !strings.Contains(temporary, "%2Fauto%2Fs3%2Faws4_request") {
		t.Errorf("TemporaryURL = %s, want a path-style URL signed for the auto region", temporary)
	}
	if _, err := disk.TemporaryURL(ctx, "invoices/1.pdf", 8*24*time.Hour); err == nil {
		t.Error("TemporaryURL for 8 days succeeded, but buckets sign for a week at most")
	}

	if err := disk.Disk("unset").Put(ctx, "a.txt", []byte("a")); err == nil || !strings.Contains(err.Error(), "Laravel Cloud dashboard") {
		t.Errorf("Put on a bucket without keys = %v", err)
	}
}

func TestCloudTemporaryURLs(t *testing.T) {
	disk := open(t, map[string]config.Disk{"main": cloudConfig(t)})
	ctx := t.Context()
	dir := "laravel-" + strings.ToLower(rand.Text())
	t.Cleanup(func() { must(t, disk.DeleteDirectory(context.Background(), dir)) })
	path := dir + "/invoices/1 2.pdf"
	must(t, disk.Put(ctx, path, []byte("%PDF")))

	if _, err := disk.URL(ctx, path); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("URL on a private bucket = %v, want errors.ErrUnsupported", err)
	}

	temporary, err := disk.TemporaryURL(ctx, path, 5*time.Minute)
	must(t, err)
	res, err := http.Get(temporary)
	must(t, err)
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || string(body) != "%PDF" {
		t.Errorf("GET of the temporary URL = %d %q", res.StatusCode, body)
	}
	unsigned, _, _ := strings.Cut(temporary, "?")
	if res, err := http.Get(unsigned); err != nil || res.StatusCode < 400 {
		t.Errorf("GET without the signature = %v, %v, want a refusal", res.StatusCode, err)
	} else {
		res.Body.Close()
	}

	upload, err := disk.TemporaryUploadURL(ctx, dir+"/direct upload.txt", 5*time.Minute)
	must(t, err)
	req, _ := http.NewRequestWithContext(ctx, upload.Method, upload.URL, strings.NewReader("uploaded"))
	req.Header = upload.Header
	res, err = http.DefaultClient.Do(req)
	must(t, err)
	res.Body.Close()
	if got, err := disk.Get(ctx, dir+"/direct upload.txt"); res.StatusCode != http.StatusOK || err != nil || string(got) != "uploaded" {
		t.Errorf("PUT to the temporary upload URL = %d, then Get = %q, %v", res.StatusCode, got, err)
	}
}

// fakeS3 starts an in-memory path-style S3 server for one bucket and returns a
// config.S3Disk pointed at it.
func fakeS3(t *testing.T, bucket string) config.S3Disk {
	t.Helper()

	var mu sync.Mutex
	objects := map[string][]byte{}
	prefix := "/" + bucket + "/"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.Error(w, "<Error><Code>NoSuchBucket</Code></Error>", http.StatusNotFound)
			return
		}

		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			listPrefix := r.URL.Query().Get("prefix")
			delimiter := r.URL.Query().Get("delimiter")
			maxKeys, _ := strconv.Atoi(r.URL.Query().Get("max-keys"))
			if maxKeys <= 0 {
				maxKeys = 1000
			}

			var keys []string
			prefixes := map[string]bool{}
			for k := range objects {
				if !strings.HasPrefix(k, listPrefix) {
					continue
				}
				if delimiter != "" {
					if i := strings.Index(k[len(listPrefix):], delimiter); i >= 0 {
						prefixes[k[:len(listPrefix)+i+len(delimiter)]] = true
						continue
					}
				}
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if len(keys) > maxKeys {
				keys = keys[:maxKeys]
			}

			var body strings.Builder
			body.WriteString("<ListBucketResult>")
			for _, k := range keys {
				body.WriteString("<Contents><Key>" + k + "</Key></Contents>")
			}
			for _, p := range slices.Sorted(maps.Keys(prefixes)) {
				body.WriteString("<CommonPrefixes><Prefix>" + p + "</Prefix></CommonPrefixes>")
			}
			body.WriteString("</ListBucketResult>")
			_, _ = io.WriteString(w, body.String())

		case r.Method == http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			objects[key] = data
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodHead:
			data, exists := objects[key]
			if !exists {
				http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet:
			data, exists := objects[key]
			if !exists {
				http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)

		case r.Method == http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	return s3At(server.URL, bucket)
}

// s3At returns a path-style S3 disk for bucket on the server at endpoint.
func s3At(endpoint, bucket string) config.S3Disk {
	return config.S3Disk{
		Bucket:      bucket,
		Region:      "us-east-1",
		Endpoint:    endpoint,
		PathStyle:   true,
		Credentials: config.AWSCredentials{AccessKeyID: "AKID", SecretAccessKey: "secret"},
	}
}

func TestS3DeleteDirectoryRemovesNestedEmptyDirectories(t *testing.T) {
	disk := open(t, map[string]config.Disk{"main": fakeS3(t, "acme")})
	ctx := t.Context()

	must(t, disk.MakeDirectory(ctx, "reports/2025/empty"))
	must(t, disk.Put(ctx, "reports/2025/a.txt", []byte("a")))
	must(t, disk.DeleteDirectory(ctx, "reports/2025"))

	if exists, err := disk.DirectoryExists(ctx, "reports/2025"); err != nil || exists {
		t.Errorf("DirectoryExists(reports/2025) after DeleteDirectory = %v, %v; want false", exists, err)
	}
	if exists, err := disk.DirectoryExists(ctx, "reports/2025/empty"); err != nil || exists {
		t.Errorf("DirectoryExists(reports/2025/empty) after DeleteDirectory = %v, %v; want false", exists, err)
	}
	if dirs := collect(t, disk.AllDirectories(ctx, "reports")); len(dirs) != 0 {
		t.Errorf("AllDirectories(reports) after DeleteDirectory = %v, want empty", dirs)
	}
}

func TestS3TransferBetweenEndpointsWithSameBucketName(t *testing.T) {
	sourceCfg := fakeS3(t, "uploads")
	targetCfg := fakeS3(t, "uploads")
	aliasCfg := sourceCfg
	aliasCfg.Endpoint += "/"

	disk := open(t, map[string]config.Disk{
		"main":   sourceCfg,
		"target": targetCfg,
		"alias":  aliasCfg,
	})
	ctx := t.Context()
	target := disk.Disk("target")

	must(t, disk.Put(ctx, "avatars/1.png", []byte("png-1")))
	must(t, disk.Put(ctx, "avatars/2.png", []byte("png-2")))

	if err := disk.CopyToDisk(ctx, "avatars/1.png", target, ""); err != nil {
		t.Fatalf("CopyToDisk across endpoints with the same bucket name failed: %v", err)
	}
	if got, err := target.Get(ctx, "avatars/1.png"); err != nil || string(got) != "png-1" {
		t.Errorf("target avatars/1.png = %q, %v; want png-1", got, err)
	}

	if err := disk.MoveToDisk(ctx, "avatars/2.png", target, ""); err != nil {
		t.Fatalf("MoveToDisk across endpoints with the same bucket name failed: %v", err)
	}
	if got, err := target.Get(ctx, "avatars/2.png"); err != nil || string(got) != "png-2" {
		t.Errorf("target avatars/2.png = %q, %v; want png-2", got, err)
	}
	if exists, err := disk.Exists(ctx, "avatars/2.png"); err != nil || exists {
		t.Errorf("source avatars/2.png still exists after MoveToDisk: %v, %v", exists, err)
	}

	if err := disk.CopyToDisk(ctx, "avatars/1.png", disk.Disk("alias"), ""); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("CopyToDisk to the same endpoint and bucket = %v, want fs.ErrInvalid", err)
	}
}

func TestS3ReadsGzipEncodedObject(t *testing.T) {
	plain := []byte(strings.Repeat("hello from a gzip-encoded S3 object\n", 16))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(plain); err != nil {
		t.Fatal(err)
	}
	must(t, gz.Close())
	compressed := buf.Bytes()

	const key = "assets/app.js"
	const etag = `"gzip-object-etag"`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/acme/"+key {
			http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("ETag", etag)

		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
			w.WriteHeader(http.StatusOK)

		case http.MethodGet:
			if rng := r.Header.Get("Range"); rng != "" {
				if match := r.Header.Get("If-Match"); match != "" && match != etag {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				spec, ok := strings.CutPrefix(rng, "bytes=")
				startStr, endStr, hasDash := strings.Cut(spec, "-")
				start, err1 := strconv.Atoi(startStr)
				end, err2 := strconv.Atoi(endStr)
				if !ok || !hasDash || err1 != nil || err2 != nil || start < 0 || end >= len(compressed) || start > end {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				part := compressed[start : end+1]
				w.Header().Set("Content-Range", "bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(end)+"/"+strconv.Itoa(len(compressed)))
				w.Header().Set("Content-Length", strconv.Itoa(len(part)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(part)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(compressed)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	disk := open(t, map[string]config.Disk{"main": s3At(server.URL, "acme")})
	ctx := t.Context()

	size, err := disk.Size(ctx, key)
	must(t, err)
	if size != int64(len(compressed)) {
		t.Fatalf("Size = %d, want %d", size, len(compressed))
	}

	got, err := disk.Get(ctx, key)
	must(t, err)
	if !bytes.Equal(got, compressed) {
		t.Errorf("Get returned %d bytes, want %d stored bytes", len(got), len(compressed))
	}

	file, err := disk.ReadStream(ctx, key)
	must(t, err)
	defer file.Close()
	if file.Size != size {
		t.Errorf("ReadStream file.Size = %d, want %d", file.Size, size)
	}
	streamed, err := io.ReadAll(file)
	must(t, err)
	if !bytes.Equal(streamed, compressed) {
		t.Errorf("ReadStream returned %d bytes, want %d stored bytes", len(streamed), len(compressed))
	}

	if pos, err := file.Seek(10, io.SeekStart); err != nil || pos != 10 {
		t.Fatalf("Seek(10, SeekStart) = %d, %v", pos, err)
	}
	rest, err := io.ReadAll(file)
	must(t, err)
	if !bytes.Equal(rest, compressed[10:]) {
		t.Errorf("ReadStream after Seek(10) returned %d bytes, want %d stored bytes", len(rest), len(compressed)-10)
	}
}

func TestS3ReadsChunkedObject(t *testing.T) {
	body := []byte("chunked response without a Content-Length header")
	const key = "exports/report.txt"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/acme/"+key || r.Method != http.MethodGet {
			http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	disk := open(t, map[string]config.Disk{"main": s3At(server.URL, "acme")})
	ctx := t.Context()

	got, err := disk.Get(ctx, key)
	must(t, err)
	if !bytes.Equal(got, body) {
		t.Errorf("Get = %q, want %q", got, body)
	}

	file, err := disk.ReadStream(ctx, key)
	must(t, err)
	defer file.Close()
	if _, err := file.Seek(5, io.SeekStart); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Seek on chunked object = %v, want errors.ErrUnsupported", err)
	}
	streamed, err := io.ReadAll(file)
	must(t, err)
	if !bytes.Equal(streamed, body) {
		t.Errorf("ReadStream = %q, want %q", streamed, body)
	}
}
