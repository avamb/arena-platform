package hshop

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func TestParseShopFunnelRequest(t *testing.T) {
	for name, c := range map[string]struct {
		req        shopFunnelRequest
		step, slug string
		ok         bool
	}{
		"shop view":                  {shopFunnelRequest{Step: "shop_view"}, "shop_view", "", true},
		"a product means nothing":    {shopFunnelRequest{Step: "checkout_open", ProductSlug: "red"}, "checkout_open", "", true},
		"product view":               {shopFunnelRequest{Step: "product_view", ProductSlug: " Red-Hat "}, "product_view", "red-hat", true},
		"product view, no product":   {shopFunnelRequest{Step: "product_view"}, "", "", false},
		"add to cart, no product":    {shopFunnelRequest{Step: "add_to_cart", ProductSlug: "  "}, "add_to_cart", "", true},
		"add to cart":                {shopFunnelRequest{Step: "add_to_cart", ProductSlug: "red"}, "add_to_cart", "red", true},
		"not a slug":                 {shopFunnelRequest{Step: "add_to_cart", ProductSlug: "a/b"}, "", "", false},
		"zero byte":                  {shopFunnelRequest{Step: "add_to_cart", ProductSlug: "a\x00b"}, "", "", false},
		"slug too long":              {shopFunnelRequest{Step: "product_view", ProductSlug: strings.Repeat("a", 300)}, "", "", false},
		"server step":                {shopFunnelRequest{Step: "paid"}, "", "", false},
		"a step of the other funnel": {shopFunnelRequest{Step: "view"}, "", "", false},
	} {
		step, slug, ok := parseShopFunnelRequest(c.req)
		if ok != c.ok || (ok && (step != c.step || slug != c.slug)) {
			t.Errorf("%s: %q, %q, %v; want %q, %q, %v", name, step, slug, ok, c.step, c.slug, c.ok)
		}
	}
}

// countingDB fails every statement and counts them.
type countingDB struct{ n int }

func (d *countingDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	d.n++
	return pgconn.CommandTag{}, errors.New("down")
}
func (d *countingDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	d.n++
	return nil, errors.New("down")
}
func (d *countingDB) QueryRow(context.Context, string, ...any) pgx.Row { d.n++; return failRow{} }
func (d *countingDB) Begin(context.Context) (pgx.Tx, error)            { d.n++; return nil, errors.New("down") }
func (d *countingDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	d.n++
	return nil, errors.New("down")
}

type failRow struct{}

func (failRow) Scan(...any) error { return errors.New("down") }

func TestPublicFunnel_RefusalsBeforeTheDatabase(t *testing.T) {
	db := &countingDB{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	allow := true
	var key string
	h := New(Options{
		Service: shop.New(db, log), Logger: log, FunnelQueries: gen.New(db),
		TrackLimit: func(k, _ string) (bool, int) { key = k; return allow, 17 },
	})
	r := chi.NewRouter()
	r.Post("/s/{org_slug}/funnel", h.HandlePublicFunnel)
	send := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/s/Acme/funnel", strings.NewReader(body)))
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control = %q", body, rec.Header().Get("Cache-Control"))
		}
		return rec
	}
	for body, want := range map[string]int{
		`{nope`:                      400,
		`{"step":"shop_view"}{}`:     400,
		`{"step":"nope"}`:            204,
		`{"step":"product_view"}`:    204,
		`{"step":"paid","other":[]}`: 204,
		`{"step":"shop_view","x":"` + strings.Repeat("a", 3000) + `"}`: 400,
	} {
		if rec := send(body); rec.Code != want {
			t.Errorf("%.60s = %d %s; want %d", body, rec.Code, rec.Body, want)
		}
	}
	allow = false
	rec := send(`{"step":"shop_view"}`)
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "17" || !strings.Contains(rec.Body.String(), "shop_funnel.rate_limited") {
		t.Errorf("over the limit = %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	if key != "funnel/s/acme" {
		t.Errorf("limit key = %q", key)
	}
	if db.n != 0 {
		t.Fatalf("%d statements before the limits passed; want none", db.n)
	}
	allow = true
	if rec := send(`{"step":"shop_view"}`); rec.Code != 503 || !strings.Contains(rec.Body.String(), "shop_funnel.unavailable") {
		t.Errorf("broken database = %d %s; want 503", rec.Code, rec.Body)
	}
	h.o.FunnelQueries = nil
	if rec := send(`{"step":"shop_view"}`); rec.Code != 503 {
		t.Errorf("no database = %d; want 503", rec.Code)
	}
}
