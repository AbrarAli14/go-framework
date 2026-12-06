package log_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"go.laravel.com/log"
	"go.laravel.com/web"
)

func TestValuesReachEveryLineLoggedWithTheContext(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(web.LogHandler(slog.NewTextHandler(&out, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})))

	ctx := log.With(context.Background(), "tenant", "acme", slog.Int("plan", 2))
	ctx = log.With(ctx, "tenant", "globex")
	ctx = log.WithHidden(ctx, "token", "secret")

	logger.InfoContext(ctx, "Order placed.", "order", 42)
	logger.WithGroup("billing").InfoContext(log.Without(ctx, "plan"), "Charged.", "cents", 500)
	logger.Info("No context.")

	want := `level=INFO msg="Order placed." order=42 tenant=globex plan=2
level=INFO msg=Charged. tenant=globex billing.cents=500
level=INFO msg="No context."
`
	if out.String() != want {
		t.Errorf("logged\n%s\nwant\n%s", out.String(), want)
	}
}

func TestValuesReadBack(t *testing.T) {
	ctx := log.With(context.Background(), "tenant", "acme")
	// An int reads as an int64, as a queued job reads it.
	ctx = log.WithHidden(ctx, "impersonator", 7)

	if tenant, ok := log.Value(ctx, "tenant"); !ok || tenant.String() != "acme" {
		t.Errorf("Value returned %v, %t", tenant, ok)
	}
	if _, ok := log.Value(ctx, "impersonator"); ok {
		t.Error("Value returned a hidden value")
	}
	if id, ok := log.Hidden[int64](ctx, "impersonator"); !ok || id != 7 {
		t.Errorf("Hidden returned %d, %t", id, ok)
	}
	if _, ok := log.Hidden[string](ctx, "impersonator"); ok {
		t.Error("Hidden returned a value of another type")
	}
	if _, ok := log.Hidden[int64](log.WithoutHidden(ctx, "impersonator"), "impersonator"); ok {
		t.Error("WithoutHidden kept the value")
	}
	if attrs := log.Attrs(ctx); len(attrs) != 1 || !strings.HasPrefix(attrs[0].String(), "tenant=acme") {
		t.Errorf("Attrs returned %v", attrs)
	}
}
