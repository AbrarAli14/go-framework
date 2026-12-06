package mail

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// AttachmentLimit is the maximum combined byte size of all attachments on one
// email (25 MiB).
const AttachmentLimit = 25 << 20

// Attachment represents a file attached to an email or an inline image shown
// in its HTML body. Construct one with [AttachData], [AttachUpload],
// [AttachFile], [AttachDisk], [AttachFS], or [AttachURL]. [AttachData] holds
// bytes in memory, [AttachUpload] reads its file during render before the
// request cleans up the temporary upload, and the other constructors read
// their contents when the email is sent.
//
// Attachments serialize to JSON by their source (such as a file path, disk
// name, or URL) rather than raw file bytes so queued emails stay small.
// Attachments created with [AttachFS] cannot be encoded as JSON because an
// [fs.FS] has no serializable name.
type Attachment struct {
	data []byte
	file string
	// upload reports that file is an upload's temporary file, which the
	// email reads when it renders, before the request deletes it.
	upload bool
	disk   string
	fsys   fs.FS
	url    string
	// base is the application's base path, which a relative file is
	// relative to, set when a mailer renders or sends the email.
	base string

	name        string
	contentType string
	contentID   string
}

// AttachData attaches in-memory bytes, such as a generated PDF, under the
// given file name.
func AttachData(data []byte, name string) Attachment {
	return Attachment{data: data, name: name}
}

// Upload represents an uploaded file from an HTTP request, such as the
// *web.Upload returned by r.File.
type Upload interface {
	// Path returns the path to the temporary uploaded file on disk.
	Path() string
	// ContentType returns the detected MIME content type of the file.
	ContentType() string
}

// AttachUpload attaches an uploaded file under the given file name using its
// detected content type:
//
//	mail.AttachUpload(form.Contract, "Contract.pdf")
//
// Because request uploads are deleted after the response finishes, Laravel
// reads the file during [Mailer.Render] so queued emails retain its bytes.
func AttachUpload(upload Upload, name string) Attachment {
	return Attachment{file: upload.Path(), upload: true, name: name, contentType: upload.ContentType()}
}

// AttachFile attaches a file from the local filesystem. Relative paths are
// resolved against the application's base path.
func AttachFile(name string) Attachment {
	return Attachment{file: name}
}

// AttachDisk attaches the file at name from the configured storage disk named
// disk. Unlike [AttachFS], emails with disk attachments can be queued.
func AttachDisk(disk, name string) Attachment {
	return Attachment{disk: disk, file: name}
}

// AttachFS attaches the file at name from fsys, such as an embedded
// filesystem. Emails containing an AttachFS attachment cannot be queued
// because [fs.FS] values cannot be serialized to JSON.
func AttachFS(fsys fs.FS, name string) Attachment {
	return Attachment{fsys: fsys, file: name}
}

// AttachURL attaches the file at an HTTPS URL. Transports that fetch remote
// attachments directly (such as Resend) forward the URL; other transports
// download the file when building the MIME message.
func AttachURL(link string) Attachment {
	return Attachment{url: link}
}

// As returns a copy of a with the file name shown to recipients, overriding
// the base name inferred from its path or URL.
func (a Attachment) As(name string) Attachment {
	a.name = name

	return a
}

// WithMime returns a copy of a with an explicit MIME content type, such as
// "application/pdf", overriding the type inferred from its file name.
func (a Attachment) WithMime(contentType string) Attachment {
	a.contentType = contentType

	return a
}

// Name returns the file name shown to recipients, falling back to "attachment"
// if no name can be inferred.
func (a Attachment) Name() string {
	if a.name != "" {
		return a.name
	}

	var name string
	switch {
	case a.url != "":
		link, _, _ := strings.Cut(a.url, "?")
		link, _, _ = strings.Cut(link, "#")
		name = path.Base(link)
	case a.fsys != nil || a.disk != "":
		name = path.Base(a.file)
	case a.file != "":
		name = filepath.Base(a.file)
	}
	if name == "" || name == "." || name == "/" {
		return "attachment"
	}

	return name
}

// ContentType returns the attachment's MIME type: the value set by
// [Attachment.WithMime], the type inferred from its file extension, or
// "application/octet-stream".
func (a Attachment) ContentType() string {
	if a.contentType != "" {
		return a.contentType
	}

	return cmp.Or(mime.TypeByExtension(path.Ext(a.Name())), "application/octet-stream")
}

// ContentID returns the content ID for an inline image referenced in HTML as
// "cid:<id>", or an empty string for a regular attachment.
func (a Attachment) ContentID() string {
	return a.contentID
}

// URL returns the HTTPS URL for an attachment created with [AttachURL], or an
// empty string for other attachment sources.
func (a Attachment) URL() string {
	return a.url
}

// Read reads or downloads the attachment's bytes, returning an error if the
// source cannot be read or exceeds [AttachmentLimit].
func (a Attachment) Read(ctx context.Context) ([]byte, error) {
	return a.readWithin(ctx, AttachmentLimit)
}

func (a Attachment) readWithin(ctx context.Context, limit int64) ([]byte, error) {
	var data []byte
	var err error
	switch {
	case a.url != "":
		data, err = download(ctx, a.url, limit)
	case a.fsys != nil:
		data, err = readFile(a.fsys.Open, a.file, limit)
	case a.disk != "":
		err = fmt.Errorf("the disk %s isn't open: send the email with a mailer that has disks", a.disk)
	case a.file != "":
		name := a.file
		if !filepath.IsAbs(name) {
			name = filepath.Join(a.base, name)
		}
		data, err = readFile(func(name string) (fs.File, error) { return os.Open(name) }, name, limit)
	default:
		data = a.data
	}
	if err != nil {
		return nil, fmt.Errorf("mail: couldn't read the attachment %s: %w", a.Name(), err)
	}
	if int64(len(data)) > limit {
		return nil, tooLarge(a.Name())
	}

	return data, nil
}

func readFile(open func(string) (fs.File, error), name string, limit int64) ([]byte, error) {
	f, err := open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return io.ReadAll(io.LimitReader(f, limit+1))
}

func download(ctx context.Context, link string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("%s answered %s", link, res.Status)
	}

	return io.ReadAll(io.LimitReader(res.Body, limit+1))
}

// bind returns the attachment ready to read: an upload read, a relative
// file made relative to base, and a disk opened with disks.
func (a Attachment) bind(base string, disks func(name string) (fs.FS, error)) (Attachment, error) {
	a.base = base
	if a.upload {
		data, err := a.Read(context.Background())
		if err != nil {
			return a, err
		}
		a.data, a.file, a.upload = data, "", false

		return a, nil
	}
	if a.disk == "" || a.fsys != nil {
		return a, nil
	}
	if disks == nil {
		return a, fmt.Errorf("mail: the attachment %s is on the disk %s, but the mailer has no disks", a.Name(), a.disk)
	}
	fsys, err := disks(a.disk)
	if err != nil {
		return a, fmt.Errorf("mail: the attachment %s is on the disk %s: %w", a.Name(), a.disk, err)
	}
	a.fsys = fsys

	return a, nil
}

type attachmentJSON struct {
	Data        []byte `json:"data,omitzero"`
	File        string `json:"file,omitzero"`
	Disk        string `json:"disk,omitzero"`
	URL         string `json:"url,omitzero"`
	Name        string `json:"name,omitzero"`
	ContentType string `json:"content_type,omitzero"`
	ContentID   string `json:"content_id,omitzero"`
}

// MarshalJSON encodes the attachment's source and metadata. It returns an
// error for attachments created with [AttachFS].
func (a Attachment) MarshalJSON() ([]byte, error) {
	if a.fsys != nil && a.disk == "" {
		return nil, fmt.Errorf("mail: the attachment %s reads from an fs.FS, which can't be encoded: attach it with AttachDisk, AttachFile, or AttachData", a.Name())
	}

	return json.Marshal(attachmentJSON{
		Data: a.data, File: a.file, Disk: a.disk, URL: a.url,
		Name: a.name, ContentType: a.contentType, ContentID: a.contentID,
	})
}

// UnmarshalJSON decodes an attachment produced by [Attachment.MarshalJSON].
func (a *Attachment) UnmarshalJSON(data []byte) error {
	var w attachmentJSON
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*a = Attachment{
		data: w.Data, file: w.File, disk: w.Disk, url: w.URL,
		name: w.Name, contentType: w.ContentType, contentID: w.ContentID,
	}

	return nil
}

func (a Attachment) check() error {
	if err := checkLine(a.Name(), "an attachment's file name"); err != nil {
		return err
	}
	if _, _, err := mime.ParseMediaType(a.ContentType()); err != nil {
		return fmt.Errorf("mail: the attachment %s has the content type %q, which isn't valid: %w", a.Name(), a.ContentType(), err)
	}
	if a.contentID != "" {
		if err := checkToken(a.contentID, "an inline image's content ID"); err != nil {
			return err
		}
	}
	if a.url != "" {
		parsed, err := url.Parse(a.url)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
			return fmt.Errorf("mail: the attachment %s must use HTTPS and can't include credentials in its URL", a.Name())
		}
	}

	return nil
}

func tooLarge(name string) error {
	return fmt.Errorf("mail: the attachment %s takes the email's attachments over %d MiB", name, AttachmentLimit>>20)
}
