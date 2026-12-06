package laravel_test

import (
	"context"
	"testing"

	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	laravel "go.laravel.com"
)

var sink *config.Config

func BenchmarkConfigFromARequest(b *testing.B) {
	var ctx context.Context
	options := laravel.Options{Config: laraveltest.Config(), Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Get("/ctx", func(r *web.Request) *web.Response {
			ctx = r.Context()

			return web.NoContent()
		})
	}}}
	laraveltest.New(b, options).Get("/api/ctx").AssertNoContent()

	for b.Loop() {
		sink = config.From(ctx)
	}
}
