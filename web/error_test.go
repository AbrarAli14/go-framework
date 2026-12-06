package web_test

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"go.laravel.com/config"
	"go.laravel.com/vite"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

func TestErrorPagesCarryTheRequestsCSPNonce(t *testing.T) {
	const nonce = "r4nd0m-n0nce"
	withNonce := func(value string) web.Middleware {
		return web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
			return next(r.WithContext(vite.WithCSPNonce(r.Context(), value)))
		})
	}
	assertNonced := func(t *testing.T, body, want string) {
		t.Helper()
		tags := strings.Count(body, "<style") + strings.Count(body, "<script")
		nonced := strings.Count(body, `<style nonce="`+want+`">`) + strings.Count(body, `<script nonce="`+want+`">`)
		if tags == 0 || nonced != tags {
			t.Errorf("%d of %d inline tags carry the nonce:\n%s", nonced, tags, body)
		}
	}
	newKernel := func(handler web.Handler, debug bool) *web.Kernel {
		cfg := config.Default()
		cfg.App.Debug = debug

		return &web.Kernel{
			Handler: handler,
			Config:  cfg,
			Logger:  slog.New(slog.DiscardHandler),
		}
	}

	failing := web.Handler(func(*web.Request) *web.Response {
		return web.Fail(errors.New("boom"))
	})
	panicking := web.Handler(func(*web.Request) *web.Response {
		panic("boom")
	})
	missing := web.Handler(func(*web.Request) *web.Response {
		return web.Abort(http.StatusNotFound)
	})

	for _, debug := range []bool{true, false} {
		for _, handler := range []web.Handler{failing, panicking} {
			res := webtest.New(t, newKernel(handler.Through(withNonce(nonce)), debug)).
				Get("/").
				AssertStatus(http.StatusInternalServerError)
			assertNonced(t, res.Body, nonce)
		}
	}

	res := webtest.New(t, newKernel(missing.Through(withNonce(nonce)), false)).
		Get("/").
		AssertStatus(http.StatusNotFound)
	assertNonced(t, res.Body, nonce)

	escaped := webtest.New(t, newKernel(missing.Through(withNonce(`a"b`)), false)).
		Get("/").
		AssertStatus(http.StatusNotFound)
	assertNonced(t, escaped.Body, "a&#34;b")

	webtest.New(t, newKernel(missing, false)).
		Get("/").
		AssertStatus(http.StatusNotFound).
		AssertSee("<style>").
		AssertDontSee("nonce=")
}
