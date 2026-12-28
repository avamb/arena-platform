//go:build integration

package metaconnect

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestQueryOrderGroups_Shop_LiveDB: storefront goods count as orders, goods
// bought with tickets add money to the ticket order's group, and shopify,
// subscription and another organization's orders do not show. Its rows belong
// to throwaway organizations of a scratch database.
func TestQueryOrderGroups_Shop_LiveDB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	id := func(sql string, args ...any) uuid.UUID {
		t.Helper()
		var out uuid.UUID
		if err := pool.QueryRow(ctx, sql+" RETURNING id", args...).Scan(&out); err != nil {
			t.Fatalf("fixture %q: %v", sql, err)
		}
		return out
	}

	type org struct{ id, event, session, channel uuid.UUID }
	mk := func() org {
		var o org
		n := uuid.NewString()[:8]
		o.id = id(`INSERT INTO organizations (name, slug) VALUES ($1, $2)`, "Shop rec "+n, "shoprec-"+n)
		venue := id(`INSERT INTO venues (org_id, name, timezone) VALUES ($1, 'Hall', 'Europe/Prague')`, o.id)
		o.event = id(`INSERT INTO events (org_id, name) VALUES ($1, 'Event')`, o.id)
		o.session = id(`INSERT INTO sessions (event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source)
			VALUES ($1, $2, now() + interval '30 days', now() + interval '31 days', 100, 'EUR', 'override')`, o.event, venue)
		o.channel = id(`INSERT INTO sales_channels (org_id, name, payment_mode, provider)
			VALUES ($1, 'Channel', 'direct_merchant', 'stripe')`, o.id)
		return o
	}
	a, b := mk(), mk()

	type placed struct{ order, cs uuid.UUID }
	ticket := func(o org, attr string, total int64, paidAgo, source string, isTest bool) placed {
		t.Helper()
		resv := id(`INSERT INTO reservations (org_id, channel_id, session_id, quantity, state, expires_at, converted_at)
			VALUES ($1, $2, $3, 1, 'converted', now() + interval '1 hour', now())`, o.id, o.channel, o.session)
		cs := id(`INSERT INTO checkout_sessions (org_id, channel_id, reservation_id, state) VALUES ($1, $2, $3, 'completed')`,
			o.id, o.channel, resv)
		return placed{cs: cs, order: id(`INSERT INTO orders (org_id, channel_id, event_id, session_id, checkout_session_id,
				reservation_id, source, status, currency, subtotal, discount, charge, total, attribution, paid_at, is_test)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'paid', 'EUR', $8, 0, 0, $8, $9::jsonb, now() - $10::interval, $11)`,
			o.id, o.channel, o.event, o.session, cs, resv, source, total, attr, paidAgo, isTest)}
	}
	// goods inserts a shop order; link is the ticket order's row for the
	// ticket_cart and ticket_topup origins, cycle the subscription cycle.
	goods := func(o org, origin, source, status, attr string, total, refunded int64, link *placed, cycle *uuid.UUID) {
		t.Helper()
		var cs, ticketOrder, pickup *uuid.UUID
		delivery := "shipping"
		switch origin {
		case "ticket_cart":
			cs, ticketOrder, pickup, delivery = &link.cs, &link.order, &o.session, "pickup"
		case "ticket_topup":
			ticketOrder, pickup, delivery = &link.order, &o.session, "pickup"
		}
		id(`INSERT INTO shop_orders (org_id, order_token, status, currency, subtotal, total, refunded_minor, source, origin,
				delivery_kind, checkout_session_id, ticket_order_id, pickup_session_id, subscription_cycle_id, attribution, paid_at)
			VALUES ($1, $2, $3, 'EUR', $4, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::jsonb, now() - interval '1 hour')`,
			o.id, strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", ""), status, total, refunded, source, origin,
			delivery, cs, ticketOrder, pickup, cycle, attr)
	}

	plan := id(`INSERT INTO shop_subscription_plans (org_id, slug, title, currency, timezone, max_cycle_minor)
		VALUES ($1, 'box', 'Box', 'EUR', 'Europe/Prague', 100000)`, a.id)
	sub := id(`INSERT INTO shop_subscriptions (org_id, plan_id, status, payment_mode, currency, buyer_name, buyer_email,
			buyer_email_norm, locale, anchor_day, age_confirmed_at, age_confirmed_min, consent_at, consent_terms_version, consent_text_sha256)
		VALUES ($1, $2, 'active', 'link', 'EUR', 'B', 'b@example.test', 'b@example.test', 'en', 1, now(), 18, now(), 1, 'x')`, a.id, plan)
	cycle := id(`INSERT INTO shop_subscription_cycles (subscription_id, cycle_no, period_month, charge_at, state)
		VALUES ($1, 1, date_trunc('month', now())::date, now(), 'paid')`, sub)

	const camp = `{"utm_source":"facebook","utm_campaign":"111"}`
	// Storefront: tagged with a partial refund; bare fbclid with a first touch.
	goods(a, "shop", "web", "partially_refunded", camp, 5000, 1000, nil, nil)
	goods(a, "shop", "web", "shipped", `{"utm_source":"facebook","utm_medium":"fbclid","landed_at":"2026-12-20T12:00:00Z",`+
		`"first":{"utm_source":"ig","utm_campaign":"first","landed_at":"2026-12-01T12:00:00Z"}}`, 700, 0, nil, nil)
	// Not counted.
	goods(a, "shop", "shopify", "paid", camp, 111111, 0, nil, nil)
	goods(a, "shop", "web", "pending_payment", camp, 222222, 0, nil, nil)
	goods(a, "subscription", "web", "paid", camp, 333333, 0, nil, &cycle)
	goods(b, "shop", "web", "paid", camp, 44, 0, nil, nil)
	// With tickets: the money joins the ticket order's labels, no extra order.
	inPeriod := ticket(a, `{"utm_source":"ig","utm_campaign":"cart"}`, 10000, "1 hour", "public_feed", false)
	goods(a, "ticket_cart", "web", "paid", camp, 2000, 500, &inPeriod, nil)
	goods(a, "ticket_topup", "web", "paid", `{}`, 300, 0, &inPeriod, nil)
	// A ticket order paid before the period: the goods money, orders 0.
	old := ticket(a, `{"utm_source":"ig","utm_campaign":"old"}`, 9000, "100 days", "public_feed", false)
	goods(a, "ticket_topup", "web", "paid", `{}`, 800, 0, &old, nil)
	// Goods of a test or complimentary ticket order are not counted.
	test := ticket(a, `{"utm_source":"ig","utm_campaign":"hidden"}`, 1, "1 hour", "public_feed", true)
	free := ticket(a, `{"utm_source":"ig","utm_campaign":"hidden"}`, 0, "1 hour", "complimentary", false)
	goods(a, "ticket_topup", "web", "paid", `{}`, 55, 0, &test, nil)
	goods(a, "ticket_topup", "web", "paid", `{}`, 66, 0, &free, nil)

	now := time.Now().UTC()
	since := now.AddDate(0, 0, -29).Format("2006-01-02") // allow:timeformat: test
	until := now.Format("2006-01-02")                    // allow:timeformat: test
	groups, err := QueryOrderGroups(ctx, pool, a.id, since, until, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][2]int64{}
	for _, g := range groups {
		got[g.Source+"|"+g.Campaign+"|"+g.Currency] = [2]int64{g.Orders, g.RevenueMinor}
	}
	want := map[string][2]int64{
		"facebook|111|EUR": {1, 4000},
		"ig|first|EUR":     {1, 700},
		"ig|cart|EUR":      {1, 10000 + 1500 + 300},
		"ig|old|EUR":       {0, 800},
	}
	if len(got) != len(want) {
		t.Fatalf("groups %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	// A group of money without an order raises no flag of its own.
	rep := Reconcile(AdsReport{AdAccount: AdAccountInfo{Currency: "EUR"},
		Campaigns: []AdCampaignItem{{ID: "old", Name: "Old"}}}, groups)
	if len(rep.Campaigns[0].Flags) != 0 {
		t.Errorf("flags %v", rep.Campaigns[0].Flags)
	}
	gb, err := QueryOrderGroups(ctx, pool, b.id, since, until, "")
	if err != nil || len(gb) != 1 || gb[0].Orders != 1 || gb[0].RevenueMinor != 44 {
		t.Fatalf("org B: %+v %v", gb, err)
	}
}
