package laravel_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/storage"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func storageApp(t *testing.T, change ...func(cfg *config.Config)) *laraveltest.Client {
	t.Helper()

	cfg := laraveltest.Config()
	for _, change := range change {
		change(cfg)
	}

	return laraveltest.New(t, laravel.Options{
		Config: cfg,
		Routes: laravel.Routes{
			API: func(route *routing.Router, _ *config.Config) {
				route.Post("/avatar", func(r *web.Request) *web.Response {
					var form struct {
						Avatar *web.Upload `json:"avatar"`
					}
					if err := r.BindInto(&form); err != nil {
						return web.Fail(err)
					}
					path, err := form.Avatar.Store(r, storage.Use("public"), "avatars")
					if err != nil {
						return web.Fail(err)
					}

					return web.Text(path)
				})
				route.Post("/avatar/{user}", func(r *web.Request) *web.Response {
					var form struct {
						Avatar *web.Upload `json:"avatar"`
					}
					if err := r.BindInto(&form); err != nil {
						return web.Fail(err)
					}
					avatar := form.Avatar
					path, err := avatar.StoreAs(r, storage.From(r).Disk("public"), "avatars/", r.PathValue("user")+"."+avatar.Extension())
					if err != nil {
						return web.Fail(err)
					}

					return web.Text(path)
				})
				route.Get("/invoice", func(r *web.Request) *web.Response {
					return web.DiskDownload(storage.From(r), "invoices/1.pdf", "Invoice.pdf")
				})
				route.Get("/invoice/temporary", func(r *web.Request) *web.Response {
					link, err := storage.TemporaryURL(r, "invoices/1.pdf", time.Minute)
					if err != nil {
						return web.Fail(err)
					}

					return web.Text(link)
				})
				route.Get("/upload-url", func(r *web.Request) *web.Response {
					upload, err := storage.TemporaryUploadURL(r, "incoming/video.mp4", time.Minute)
					if err != nil {
						return web.Fail(err)
					}

					return web.Text(upload.Method + " " + upload.URL)
				})
			},
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/storage/taken", text("the route"))
			},
		},
	}, laraveltest.FakeDisk("local", "public"))
}

var png = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")

func TestUploadsAreStoredOnDisks(t *testing.T) {
	client := storageApp(t)

	stored := client.Upload("/api/avatar", nil, webtest.File{Field: "avatar", Name: "me.gif", Content: png}).AssertOK().Body
	if !strings.HasPrefix(stored, "avatars/") || !strings.HasSuffix(stored, ".png") || len(stored) != len("avatars/")+40+len(".png") {
		t.Fatalf("Store returned %q, want avatars/ and 40 random characters with the extension of the file's bytes", stored)
	}
	client.Disk("public").AssertContents(stored, string(png))

	client.Upload("/api/avatar/7", nil, webtest.File{Field: "avatar", Name: "me.png", Content: png}).AssertOK().AssertSee("avatars/7.png")
	client.Disk("public").AssertExists("avatars/7.png")
	client.Disk("local").AssertMissing("avatars/7.png")

	link, err := client.Disk("public").URL(context.Background(), "avatars/7.png")
	if err != nil || link != "http://localhost/storage/avatars/7.png" {
		t.Errorf("URL = %q, %v", link, err)
	}
	client.Get("/storage/avatars/7.png").AssertOK().
		AssertHeader("Content-Type", "image/png").
		AssertHeader("X-Content-Type-Options", "nosniff").
		AssertHeaderMissing("Cache-Control")
}

func TestPrivateFilesNeedATemporaryURL(t *testing.T) {
	client := storageApp(t)
	client.Disk("local").Put(context.Background(), "invoices/1.pdf", []byte("%PDF-1.7"))

	client.Get("/storage/private/local/invoices/1.pdf").AssertNotFound()

	link := client.Get("/api/invoice/temporary").AssertOK().Body
	if !strings.HasPrefix(link, "http://example.com/storage/private/local/invoices/1.pdf?expires=") {
		t.Fatalf("TemporaryURL = %s", link)
	}
	client.Get(link).AssertOK().AssertSee("%PDF-1.7").AssertHeader("Cache-Control", "private, no-store")
	client.Head(link).AssertOK()

	client.Get(strings.Replace(link, "1.pdf", "2.pdf", 1)).AssertNotFound()
	client.Get(strings.Replace(link, "operation=download", "operation=upload", 1)).AssertNotFound()
	client.Do(httptest.NewRequest(http.MethodPut, link, strings.NewReader("replaced"))).AssertNotFound()
	client.Disk("local").AssertContents("invoices/1.pdf", "%PDF-1.7")

	client.Disk("local").Put(context.Background(), "invoices/March 2026, final.pdf", []byte("%PDF-1.7 March"))
	link, err := client.Disk("local").TemporaryURL(context.Background(), "invoices/March 2026, final.pdf", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	client.Get(link).AssertOK().AssertSee("%PDF-1.7 March")
}

func TestTemporaryURLsExpire(t *testing.T) {
	client := storageApp(t)
	link, err := client.Disk("local").TemporaryURL(context.Background(), "invoices/1.pdf", -time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client.Disk("local").Put(context.Background(), "invoices/1.pdf", []byte("%PDF"))

	client.Get(link).AssertNotFound()
}

func TestBrowsersUploadToTemporaryUploadURLs(t *testing.T) {
	client := storageApp(t)

	method, link, _ := strings.Cut(client.Get("/api/upload-url").AssertOK().Body, " ")
	if method != http.MethodPut {
		t.Fatalf("method = %s", method)
	}

	// The body is held to the uploads limit, not the smaller limit on
	// other bodies.
	video := strings.Repeat("v", 3<<20)
	client.Do(httptest.NewRequest(http.MethodPut, link, strings.NewReader(video))).AssertNoContent()
	client.Disk("local").AssertContents("incoming/video.mp4", video)

	// The body is stored as sent whatever its content type, even one
	// that other routes parse as input, such as curl's default form type.
	for _, kind := range []string{"application/x-www-form-urlencoded", "application/json", "multipart/form-data"} {
		upload := httptest.NewRequest(http.MethodPut, link, strings.NewReader(string(png)+"%zz"+video))
		upload.Header.Set("Content-Type", kind)
		client.Do(upload).AssertNoContent()
		client.Disk("local").AssertContents("incoming/video.mp4", string(png)+"%zz"+video)
	}

	client.Do(httptest.NewRequest(http.MethodPut, link, strings.NewReader(video))).AssertNoContent()
	client.Do(httptest.NewRequest(http.MethodPut, link, strings.NewReader(strings.Repeat("v", 17<<20)))).AssertStatus(http.StatusRequestEntityTooLarge)
	client.Do(httptest.NewRequest(http.MethodPut, "/storage/private/local/incoming/video.mp4", strings.NewReader("x"))).AssertNotFound()
	client.Disk("local").AssertContents("incoming/video.mp4", video)
}

func TestDownloadsFromDisks(t *testing.T) {
	client := storageApp(t)

	client.Get("/api/invoice").AssertNotFound()

	client.Disk("local").Put(context.Background(), "invoices/1.pdf", []byte("%PDF-1.7 invoice"))
	client.Get("/api/invoice").AssertOK().
		AssertHeader("Content-Disposition", `attachment; filename="Invoice.pdf"`).
		AssertHeader("Content-Type", "application/pdf").
		AssertHeader("Content-Security-Policy", "sandbox; default-src 'none'").
		AssertSee("%PDF-1.7 invoice")

	request := httptest.NewRequest(http.MethodGet, "/api/invoice", nil)
	request.Header.Set("Range", "bytes=9-15")
	res := client.Do(request).AssertStatus(http.StatusPartialContent)
	if res.Body != "invoice" {
		t.Errorf("range body = %q", res.Body)
	}
}

func TestRoutesWinOverMounts(t *testing.T) {
	client := storageApp(t)
	client.Disk("public").Put(context.Background(), "taken", []byte("the file"))

	client.Get("/storage/taken").AssertOK().AssertSee("the route")
	client.Post("/storage/taken", nil).AssertStatus(http.StatusMethodNotAllowed)
}

func TestPathsBeneathAFileOnAMountedDiskAreNotFound(t *testing.T) {
	client := storageApp(t)
	client.Disk("public").Put(context.Background(), "avatars/7.png", png)

	client.Get("/storage/avatars/7.png").AssertOK()
	client.Get("/storage/avatars/7.png/thumbnail").AssertNotFound()
}

func TestInvalidDisksStopTheApplication(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Filesystems.Default = "s3"

	_, err := laravel.New(laravel.Options{Config: cfg})

	if err == nil || !strings.Contains(err.Error(), `FILESYSTEM_DISK is set to "s3", which isn't a disk`) {
		t.Errorf("New = %v", err)
	}
}

// A faked S3 disk needs no credentials, and its URLs still work.
func TestFakeS3Disks(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Filesystems.Disks["s3"] = config.S3Disk{Bucket: "acme"}

	client := laraveltest.New(t, laravel.Options{Config: cfg}, laraveltest.FakeDisk("s3"))
	disk := client.Disk("s3")
	disk.Put(context.Background(), "exports/orders.csv", []byte("id\n1\n"))

	link, err := disk.URL(context.Background(), "exports/orders.csv")
	if err != nil || link != "http://localhost/s3/exports/orders.csv" {
		t.Errorf("URL = %q, %v", link, err)
	}
	client.Get("/s3/exports/orders.csv").AssertOK().AssertSee("id\n1\n")
	disk.AssertContents("exports/orders.csv", "id\n1\n")
}

// Without names, FakeDisk fakes the default disk.
func TestFakeDiskWithoutNamesFakesTheDefaultDisk(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Filesystems.Disks["s3"] = config.S3Disk{Bucket: "acme"}
	cfg.Filesystems.Default = "s3"

	client := laraveltest.New(t, laravel.Options{Config: cfg}, laraveltest.FakeDisk())
	if err := client.Disk("s3").Put(context.Background(), "exports/orders.csv", []byte("id\n1\n")); err != nil {
		t.Fatalf("putting a file on the faked default disk: %v", err)
	}
	client.Get("/s3/exports/orders.csv").AssertOK().AssertSee("id\n1\n")
}

type archiveReport struct{}

func (archiveReport) Handle(ctx context.Context) error {
	return storage.Put(ctx, "reports/job.csv", []byte("from the job"))
}

func TestDisksAreReachedFromAJobAndATestsContext(t *testing.T) {
	options := laravel.Options{Config: laraveltest.Config(), Jobs: []any{archiveReport{}}}
	client := laraveltest.New(t, options, laraveltest.FakeDisk("local", "public"))
	ctx := client.Context()

	client.Attempt(archiveReport{}).AssertSucceeded()
	if err := storage.Use("public").Put(ctx, "avatars/1.png", png); err != nil {
		t.Fatal(err)
	}
	if err := storage.CopyToDisk(ctx, "reports/job.csv", storage.Use("public"), "reports/copy.csv"); err != nil {
		t.Fatal(err)
	}

	client.Disk("local").AssertContents("reports/job.csv", "from the job")
	client.Disk("local").AssertMissing("avatars/1.png")
	client.Disk("public").AssertContents("avatars/1.png", string(png))
	client.Disk("public").AssertContents("reports/copy.csv", "from the job")
	link, err := storage.Use("public").URL(ctx, "avatars/1.png")
	if err != nil || link != "http://localhost/storage/avatars/1.png" {
		t.Errorf("URL outside a request = %q, %v, want the file at APP_URL", link, err)
	}
}

// A faked Laravel Cloud bucket keeps its bucket's visibility: a private
// bucket's files have only temporary URLs.
func TestFakeCloudBuckets(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Filesystems.Disks["private"] = config.CloudDisk{Bucket: "fls-private"}
	cfg.Filesystems.Disks["avatars"] = config.CloudDisk{Bucket: "fls-public", URL: "https://fls-public.laravel.cloud"}

	client := laraveltest.New(t, laravel.Options{Config: cfg}, laraveltest.FakeDisk("private", "avatars"))
	ctx := client.Context()
	private, avatars := client.Disk("private"), client.Disk("avatars")
	must(t, private.Put(ctx, "invoices/1.pdf", []byte("%PDF")))
	must(t, avatars.Put(ctx, "1.png", []byte("png")))

	if _, err := private.URL(ctx, "invoices/1.pdf"); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("URL on a faked private bucket = %v, want errors.ErrUnsupported", err)
	}
	client.Get("/private/invoices/1.pdf").AssertNotFound()
	link, err := private.TemporaryURL(ctx, "invoices/1.pdf", time.Minute)
	must(t, err)
	client.Get(link).AssertOK().AssertSee("%PDF")

	if link, err := avatars.URL(ctx, "1.png"); err != nil || link != "http://localhost/avatars/1.png" {
		t.Errorf("URL on a faked public bucket = %q, %v", link, err)
	}
	client.Get("/avatars/1.png").AssertOK().AssertSee("png")
}
