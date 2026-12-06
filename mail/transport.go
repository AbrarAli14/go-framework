package mail

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"go.laravel.com/internal/telemetry"
)

// LogTransport is a [Transport] that writes emails to Logger instead of
// delivering them over the network. It logs sender, recipients, subject,
// attachment count, and the plain-text body at the info level, and the HTML
// body at the debug level. LogTransport is the default mailer for local
// development.
type LogTransport struct {
	// Logger receives logged emails. Nil uses [slog.Default].
	Logger *slog.Logger
}

// Send writes email to Logger and returns nil.
func (t LogTransport) Send(ctx context.Context, email *Email) error {
	logger := cmp.Or(t.Logger, slog.Default())
	// The preview shows the email's addresses, subject, and bodies, so it
	// reaches the application's logs but isn't a span event.
	ctx = telemetry.LocalOnly(ctx)
	logger.InfoContext(ctx, "mail logged",
		"id", email.ID,
		"from", email.From.String(),
		"to", addressList(email.To),
		"cc", addressList(email.CC),
		"bcc", addressList(email.BCC),
		"subject", email.Subject,
		"attachments", len(email.Attachments),
		"text", email.Text,
	)
	if email.HTML != "" {
		logger.DebugContext(ctx, "mail logged html", "id", email.ID, "html", email.HTML)
	}

	return nil
}

type named struct {
	name      string
	transport Transport
}

// failover sends through the first of its mailers that works, logging a
// warning for each that fails.
type failover struct {
	mailers []named
	logger  *slog.Logger
}

func (f failover) Send(ctx context.Context, email *Email) error {
	var errs []error
	for _, mailer := range f.mailers {
		err := mailer.transport.Send(ctx, email)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		f.logger.WarnContext(ctx, "the "+mailer.name+" mailer failed, so the failover mailer is trying the next one", "id", email.ID, "error", err)
		errs = append(errs, fmt.Errorf("the %s mailer: %w", mailer.name, err))
	}

	return errors.Join(errs...)
}
