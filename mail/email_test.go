package mail_test

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/mail"
	"go.laravel.com/mail/resend"
	"go.laravel.com/mailtest"
)

// part is a MIME part as a mail client reads it.
type part struct {
	contentType, disposition, contentID, body string
	parts                                     []part
}

func readPart(t *testing.T, header map[string][]string, body io.Reader) part {
	t.Helper()
	get := func(name string) string {
		if values := header[name]; len(values) > 0 {
			return values[0]
		}
		return ""
	}
	mediaType, params, err := mime.ParseMediaType(get("Content-Type"))
	if err != nil {
		t.Fatalf("%v: %v", err, header)
	}
	p := part{contentType: mediaType, disposition: get("Content-Disposition"), contentID: get("Content-Id")}
	if strings.HasPrefix(mediaType, "multipart/") {
		r := multipart.NewReader(body, params["boundary"])
		for {
			child, err := r.NextRawPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			p.parts = append(p.parts, readPart(t, child.Header, child))
		}
		return p
	}
	switch get("Content-Transfer-Encoding") {
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	p.body = string(raw)
	return p
}

func TestMIMEHoldsTheBodiesAttachmentsAndInlineImages(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "terms.pdf"), []byte("%PDF terms"), 0o644); err != nil {
		t.Fatal(err)
	}
	disk := fstest.MapFS{"invoices/1234.pdf": {Data: []byte("%PDF invoice")}, "logo.png": {Data: []byte("PNG")}}
	ctx := appContext(t, func(o *laravel.Options) { o.Config.App.BasePath = base })

	email, err := mail.To(mail.Address{Name: "Taylor Otwell", Email: "taylor@laravel.com"}).
		BCC(mail.Address{Email: "audit@acme.test"}).
		Render(ctx, mail.Message{
			Subject: "Invoice ✓",
			HTML:    `<p>Thanks</p><img src="cid:logo" alt="Acme">`,
			Headers: map[string]string{"List-Unsubscribe": "<https://acme.test/unsubscribe>"},
			Attachments: []mail.Attachment{
				mail.AttachData([]byte("a,b"), "report.csv"),
				mail.AttachFile("terms.pdf"),
				mail.AttachFS(disk, "invoices/1234.pdf").As("Invoice.pdf"),
			},
			Inline: map[string]mail.Attachment{"logo": mail.AttachFS(disk, "logo.png")},
		})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := email.MIME(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	message, err := netmail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	subject, _ := new(mime.WordDecoder).DecodeHeader(message.Header.Get("Subject"))
	if subject != "Invoice ✓" || message.Header.Get("To") != `"Taylor Otwell" <taylor@laravel.com>` {
		t.Errorf("subject %q, to %q", subject, message.Header.Get("To"))
	}
	if message.Header.Get("Bcc") != "" || strings.Contains(string(raw), "audit@acme.test") {
		t.Error("the message shows its blind carbon copy recipient")
	}
	if message.Header.Get("List-Unsubscribe") != "<https://acme.test/unsubscribe>" {
		t.Errorf("List-Unsubscribe is %q", message.Header.Get("List-Unsubscribe"))
	}
	if id := message.Header.Get("Message-Id"); id != "<"+email.ID+"@example.com>" {
		t.Errorf("Message-ID is %q", id)
	}

	mixed := readPart(t, message.Header, message.Body)
	if mixed.contentType != "multipart/mixed" || len(mixed.parts) != 4 {
		t.Fatalf("got %s with %d parts", mixed.contentType, len(mixed.parts))
	}
	related := mixed.parts[0]
	if related.contentType != "multipart/related" || len(related.parts) != 2 {
		t.Fatalf("got %s with %d parts", related.contentType, len(related.parts))
	}
	alternative, logo := related.parts[0], related.parts[1]
	if alternative.contentType != "multipart/alternative" || alternative.parts[0].body != "Thanks\r\n\r\nAcme" || alternative.parts[1].body != `<p>Thanks</p><img src="cid:logo" alt="Acme">` {
		t.Errorf("bodies %+v", alternative.parts)
	}
	if logo.contentID != "<logo>" || logo.body != "PNG" || !strings.HasPrefix(logo.disposition, "inline") {
		t.Errorf("inline image %+v", logo)
	}

	want := []struct{ name, contentType, body string }{
		{"report.csv", "text/csv", "a,b"},
		{"terms.pdf", "application/pdf", "%PDF terms"},
		{"Invoice.pdf", "application/pdf", "%PDF invoice"},
	}
	for i, file := range mixed.parts[1:] {
		_, params, _ := mime.ParseMediaType(file.disposition)
		if params["filename"] != want[i].name || file.contentType != want[i].contentType || file.body != want[i].body {
			t.Errorf("attachment %d is %s %s %q, want %+v", i, params["filename"], file.contentType, file.body, want[i])
		}
	}
}

func TestAMissingAttachmentFailsTheSend(t *testing.T) {
	email, err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Render(appContext(t, nil), mail.Message{Text: "Hi", Attachments: []mail.Attachment{mail.AttachFS(fstest.MapFS{}, "gone.pdf")}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := email.MIME(context.Background()); err == nil || !strings.Contains(err.Error(), "couldn't read the attachment gone.pdf") {
		t.Errorf("got %v", err)
	}
}

func TestAnEmailRoundTripsThroughJSON(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "terms.pdf"), []byte("%PDF terms"), 0o644); err != nil {
		t.Fatal(err)
	}
	s3 := fstest.MapFS{"contracts/8f3a.pdf": {Data: []byte("%PDF contract")}, "logo.png": {Data: []byte("PNG")}}
	fake := &outbox{}
	mailer := func(name string) *mail.Mailer {
		cfg := config.Default()
		cfg.App.BasePath = base
		m, err := mail.New(mail.Options{
			Config:     cfg,
			Transports: map[string]mail.Transport{"log": fake},
			Disks: func(disk string) (fs.FS, error) {
				if disk != "s3" {
					return nil, fmt.Errorf("no disk %s", disk)
				}
				return s3, nil
			},
		})
		if err != nil {
			t.Fatal(name, err)
		}
		return m
	}

	rendered, err := mailer("queuing").To(mail.Address{Name: "Taylor", Email: "taylor@laravel.com"}).BCC(mail.Address{Email: "audit@acme.test"}).
		Render(context.Background(), mail.Message{
			Subject: "Your contract",
			HTML:    `<p>Signed</p><img src="cid:logo" alt="">`,
			Headers: map[string]string{"List-Unsubscribe": "<https://acme.test/unsubscribe>"},
			Tags:    map[string]string{"category": "contracts"},
			Attachments: []mail.Attachment{
				mail.AttachData([]byte("a,b"), "report.csv"),
				mail.AttachFile("terms.pdf"),
				mail.AttachDisk("s3", "contracts/8f3a.pdf").As("Contract.pdf"),
				mail.AttachURL("https://acme.test/guide.pdf"),
			},
			Inline:  map[string]mail.Attachment{"logo": mail.AttachDisk("s3", "logo.png")},
			Options: []mail.TransportOption{resend.Topic{ID: "contracts"}},
		})
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := json.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), base64.StdEncoding.EncodeToString([]byte("%PDF contract"))) || strings.Contains(string(encoded), "%PDF terms") {
		t.Errorf("the encoded email holds a file's contents in place of its path:\n%s", encoded)
	}
	var decoded mail.Email
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := mailer("worker").SendEmail(context.Background(), &decoded); err != nil {
		t.Fatal(err)
	}

	sent := fake.sent()[0]
	opts := cmp.Comparer(func(a, b mail.Attachment) bool {
		return a.Name() == b.Name() && a.ContentType() == b.ContentType() && a.ContentID() == b.ContentID() && a.URL() == b.URL()
	})
	if diff := cmp.Diff(rendered, sent, opts, cmpopts.IgnoreFields(mail.Email{}, "Mailable", "Options")); diff != "" {
		t.Errorf("the decoded email differs (-rendered +sent):\n%s", diff)
	}
	if topic, ok, err := sent.Option[resend.Topic](); !ok || err != nil || topic.ID != "contracts" {
		t.Errorf("the decoded topic is %+v, %v, %v", topic, ok, err)
	}
	for i, want := range []string{"a,b", "%PDF terms", "%PDF contract"} {
		data, err := sent.Attachments[i].Read(context.Background())
		if err != nil || string(data) != want {
			t.Errorf("attachment %d read %q, %v", i, data, err)
		}
	}
	if _, err := sent.MIME(context.Background()); err == nil || !strings.Contains(err.Error(), "guide.pdf") {
		t.Errorf("MIME should try to download the URL attachment, got %v", err)
	}
}

func TestAnFSAttachmentDoesntEncode(t *testing.T) {
	email, err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Render(appContext(t, nil), mail.Message{
		Text:        "Hi",
		Attachments: []mail.Attachment{mail.AttachFS(fstest.MapFS{"a.pdf": {Data: []byte("PDF")}}, "a.pdf")},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := json.Marshal(email); err == nil || !strings.Contains(err.Error(), "attach it with AttachDisk, AttachFile, or AttachData") {
		t.Errorf("got %v", err)
	}
}

func TestADiskAttachmentFailsWithoutItsDisk(t *testing.T) {
	_, err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Render(appContext(t, nil), mail.Message{
		Text:        "Hi",
		Attachments: []mail.Attachment{mail.AttachDisk("s3", "a.pdf")},
	})
	if err == nil || !strings.Contains(err.Error(), "the attachment a.pdf is on the disk s3") {
		t.Errorf("got %v", err)
	}
}

func TestADiskAttachmentReadsFromTheApplicationsDisk(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "contracts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "contracts", "8f3a.pdf"), []byte("%PDF contract"), 0o644); err != nil {
		t.Fatal(err)
	}
	client := app(t, func(o *laravel.Options) {
		o.Config.Filesystems.Disks["contracts"] = config.LocalDisk{Root: dir}
	})
	fake := mailtest.New(client)
	ctx := client.Context()

	err := mail.To(mail.Address{Email: "taylor@laravel.com"}).Send(ctx, mail.Message{
		Text:        "Your contract",
		Attachments: []mail.Attachment{mail.AttachDisk("contracts", "contracts/8f3a.pdf").As("Contract.pdf")},
	})
	if err != nil {
		t.Fatal(err)
	}

	data, err := fake.Emails()[0].Attachments[0].Read(context.Background())
	if err != nil || string(data) != "%PDF contract" {
		t.Errorf("read %q, %v", data, err)
	}
}
