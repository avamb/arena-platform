//go:build integration

// A refund of a shop order paid in the same payment as tickets (shared cart,
// spec 71 §8.1) succeeding through the legacy refund webhook leaves the
// tickets alone: no cancellation, no review hold.
//
// Requires DATABASE_URL against a migrated database.
package hcheckout_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
)

func TestRefundWebhook_ShopRefundLeavesTicketsAlone(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	q := gen.New(pool)

	suffix := uuid.NewString()[:8]
	org, err := q.InsertOrganization(ctx, "SHOPWH "+suffix, "shopwh-"+uuid.NewString(), "ES", "en", 1200)
	if err != nil {
		t.Fatal(err)
	}
	venue, event, session, tier := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	channel, res, cs, order := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	tickets := []uuid.UUID{uuid.New(), uuid.New()}
	shopOrder, refundID := uuid.New(), uuid.New()
	start := time.Now().UTC().Add(30 * 24 * time.Hour).Truncate(time.Minute)

	t.Cleanup(func() {
		for _, s := range []struct {
			sql string
			arg any
		}{
			{`DELETE FROM refund_events WHERE refund_id = $1`, refundID},
			{`DELETE FROM refunds WHERE org_id = $1`, org.ID},
			{`DELETE FROM shop_orders WHERE org_id = $1`, org.ID},
			{`DELETE FROM order_items WHERE order_id = $1`, order},
			{`DELETE FROM tickets WHERE order_id = $1`, order},
			{`DELETE FROM orders WHERE id = $1`, order},
			{`DELETE FROM payment_intents WHERE org_id = $1`, org.ID},
			{`DELETE FROM checkout_sessions WHERE org_id = $1`, org.ID},
			{`DELETE FROM reservations WHERE org_id = $1`, org.ID},
			{`DELETE FROM ticket_tiers WHERE session_id = $1`, session},
			{`DELETE FROM sessions WHERE id = $1`, session},
			{`DELETE FROM events WHERE org_id = $1`, org.ID},
			{`DELETE FROM venues WHERE org_id = $1`, org.ID},
			{`DELETE FROM sales_channels WHERE org_id = $1`, org.ID},
			{`DELETE FROM organizations WHERE id = $1`, org.ID},
		} {
			if _, err := pool.Exec(context.Background(), s.sql, s.arg); err != nil {
				t.Logf("cleanup %q: %v", s.sql, err)
			}
		}
	})

	steps := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, $3, 'Europe/Madrid')`, []any{venue, org.ID, "V " + suffix}},
		{`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, $3, 'published', 'public')`, []any{event, org.ID, "E " + suffix}},
		{`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
		  VALUES ($1, $2, $3, $4, $4::timestamptz + interval '2 hours', 100, 'scheduled', 'EUR', 'override')`, []any{session, event, venue, start}},
		{`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, unit_seq, is_open)
		  VALUES ($1, $2, 'Stalls', 'fixed', 2500, 'EUR', 1, true)`, []any{tier, session}},
		{`INSERT INTO sales_channels (id, org_id, name, settings) VALUES ($1, $2, $3, '{}'::jsonb)`, []any{channel, org.ID, "C " + suffix}},
		{`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at, converted_at)
		  VALUES ($1, $2, $3, $4, 2, 'converted', now() + interval '1 hour', now())`, []any{res, org.ID, channel, session}},
		{`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state) VALUES ($1, $2, $3, $4, 'completed')`, []any{cs, org.ID, channel, res}},
		{`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id,
		                      source, status, currency, subtotal, discount, charge, total, paid_at)
		  VALUES ($1, $2, $3, $4, $5, $6, $7, 'public_feed', 'paid', 'EUR', 5000, 0, 0, 5000, now())`,
			[]any{order, org.ID, channel, event, session, cs, res}},
	}
	for i, tk := range tickets {
		steps = append(steps, struct {
			sql  string
			args []any
		}{`INSERT INTO tickets (id, checkout_session_id, session_id, tier_id, holder_email, order_id, ordinal)
		   VALUES ($1, $2, $3, $4, 'buyer@example.com', $5, $6)`, []any{tk, cs, session, tier, order, i}})
	}
	for _, s := range steps {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("fixture %q: %v", strings.Fields(s.sql)[2], err)
		}
	}
	ref := "cs_shopwh_" + uuid.NewString()
	pi, err := q.InsertPaymentIntent(ctx, &cs, org.ID, "stripe", &ref, 5500, "EUR", "succeeded", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE payment_intents SET shop_amount = 500 WHERE id = $1`, []any{pi.ID}},
		{`INSERT INTO shop_orders (id, org_id, order_token, status, currency, subtotal, total, payment_intent_id, paid_at)
		  VALUES ($1, $2, $3, 'paid', 'EUR', 500, 500, $4, now())`, []any{shopOrder, org.ID, token, pi.ID}},
		// A legacy row (no provider): the route moves it.
		{`INSERT INTO refunds (id, payment_intent_id, org_id, shop_order_id, amount, currency, reason, requested_by,
		                       state, approved_at, settlement)
		  VALUES ($1, $2, $3, $4, 500, 'EUR', 'shop refund', 'integration', 'provider_pending', now(), 'provider')`,
			[]any{refundID, pi.ID, org.ID, shopOrder}},
	} {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("fixture %q: %v", s.sql, err)
		}
	}

	h := hcheckout.New(q, q, q, q, q, q, q, q, q, q, pool, slog.New(slog.NewTextHandler(io.Discard, nil)),
		hcheckout.PricingRules{}, "", "", nil, nil, nil)
	body, _ := json.Marshal(map[string]string{
		"provider_refund_id": "re_shopwh_" + suffix,
		"refund_id":          refundID.String(),
		"event_type":         "refund.succeeded",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/refunds/webhook", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleRefundWebhook(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"processed":true`) {
		t.Fatalf("webhook = %d %s; want 200 processed", w.Code, w.Body.String())
	}
	for _, tk := range tickets {
		var status string
		var held bool
		if err := pool.QueryRow(ctx, `SELECT status, review_hold FROM tickets WHERE id = $1`, tk).Scan(&status, &held); err != nil {
			t.Fatal(err)
		}
		if status != "active" || held {
			t.Fatalf("ticket %s = %s, review_hold=%v; want active and not held after a shop refund", tk, status, held)
		}
	}
}
