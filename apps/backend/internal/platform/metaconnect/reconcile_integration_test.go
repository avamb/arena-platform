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

// TestReconcile_LiveDB: real orders of one organization, a refund tied to its
// order three ways, an order of another organization, and orders outside the
// period or not paid, through QueryOrderGroups and Reconcile.
func TestReconcile_LiveDB(t *testing.T) {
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("fixture %q: %v", sql, err)
		}
	}

	type org struct{ id, venue, event, session, channel uuid.UUID }
	mk := func(label string) org {
		o := org{uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()}
		n := o.id.String()[:8]
		exec(`INSERT INTO organizations (id, name, slug) VALUES ($1, $2, $3)`, o.id, label+n, "rec-"+n)
		exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, 'Hall', 'Europe/Prague')`, o.venue, o.id)
		exec(`INSERT INTO events (id, org_id, name) VALUES ($1, $2, 'Event')`, o.event, o.id)
		exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source)
		      VALUES ($1, $2, $3, now() + interval '30 days', now() + interval '30 days 2 hours', 100, 'EUR', 'override')`, o.session, o.event, o.venue)
		exec(`INSERT INTO sales_channels (id, org_id, name, payment_mode, provider)
		      VALUES ($1, $2, 'Channel', 'direct_merchant', 'stripe')`, o.channel, o.id)
		return o
	}
	a, b := mk("Rec A "), mk("Rec B ")
	t.Cleanup(func() {
		c := context.Background()
		for _, o := range []org{a, b} {
			for _, q := range []string{
				`UPDATE tickets SET refund_id = NULL WHERE session_id = $1 AND $2::uuid IS NOT NULL`,
				`DELETE FROM refunds WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM payment_intents WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM tickets WHERE session_id = $1 AND $2::uuid IS NOT NULL`,
				`DELETE FROM orders WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM checkout_sessions WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM reservations WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM sales_links WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM sales_channels WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM sessions WHERE id = $1 AND $2::uuid IS NOT NULL`,
				`DELETE FROM events WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM venues WHERE org_id = $2 AND $1::uuid IS NOT NULL`,
				`DELETE FROM organizations WHERE id = $2 AND $1::uuid IS NOT NULL`,
			} {
				if _, err := pool.Exec(c, q, o.session, o.id); err != nil {
					t.Logf("cleanup %q: %v", q, err)
				}
			}
		}
	})

	testMode := false
	type placed struct{ order, cs uuid.UUID }
	order := func(o org, status, attribution string, total int64, paidAgo string, linkID *uuid.UUID) placed {
		t.Helper()
		p := placed{uuid.New(), uuid.New()}
		resv := uuid.New()
		exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at, converted_at)
		      VALUES ($1, $2, $3, $4, 1, 'converted', now() + interval '1 hour', now())`, resv, o.id, o.channel, o.session)
		exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state)
		      VALUES ($1, $2, $3, $4, 'completed')`, p.cs, o.id, o.channel, resv)
		exec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id,
		                          source, status, currency, subtotal, discount, charge, total, attribution, sales_link_id, paid_at, is_test)
		      VALUES ($1, $2, $3, $4, $5, $6, $7, 'public_feed', $8, 'EUR', $9, 0, 0, $9, $10::jsonb, $11, now() - $12::interval, $13)`,
			p.order, o.id, o.channel, o.event, o.session, p.cs, resv, status, total, attribution, linkID, paidAgo, testMode)
		return p
	}
	intent := func(o org, p placed) uuid.UUID {
		id := uuid.New()
		exec(`INSERT INTO payment_intents (id, org_id, checkout_session_id, provider, amount, currency, state)
		      VALUES ($1, $2, $3, 'stripe', 1000, 'EUR', 'succeeded')`, id, o.id, p.cs)
		return id
	}

	linkID := uuid.New()
	exec(`INSERT INTO sales_links (id, org_id, code, target_kind, event_id, label, utm)
	      VALUES ($1, $2, $3, 'event', $4, 'Poster', '{"utm_source":"FB","utm_campaign":"999"}'::jsonb)`,
		linkID, a.id, "kk"+strings.NewReplacer("0", "2", "1", "3").Replace(uuid.NewString()[:5]), a.event)

	// o1: Meta campaign 111, refund through order_id: 10000 - 2500.
	o1 := order(a, "paid", `{"utm_source":"facebook","utm_campaign":"111"}`, 10000, "1 hour", nil)
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, order_id, payment_intent_id, succeeded_at)
	      VALUES ($1, $2, 2500, 'EUR', 'succeeded', 'provider', $3, $4, now())`, uuid.New(), a.id, o1.order, intent(a, o1))
	// o2: by campaign name, refund through its ticket: 5000 - 1000.
	o2 := order(a, "partially_refunded", `{"utm_source":"instagram","utm_campaign":"  SPRING show"}`, 5000, "2 days", nil)
	tkt, tier := uuid.New(), uuid.New()
	exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency)
	      VALUES ($1, $2, 'T', 'fixed', 5000, 'EUR')`, tier, a.session)
	exec(`INSERT INTO tickets (id, checkout_session_id, session_id, tier_id, holder_email, order_id)
	      VALUES ($1, $2, $3, $4, 'x@example.test', $5)`, tkt, o2.cs, a.session, tier, o2.order)
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, order_id, ticket_id, succeeded_at)
	      VALUES ($1, $2, 1000, 'EUR', 'succeeded', 'external', $3, $4, now())`, uuid.New(), a.id, o2.order, tkt)
	// A refund that is not succeeded never counts.
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, order_id, payment_intent_id)
	      VALUES ($1, $2, 700, 'EUR', 'requested', 'provider', $3, $4)`, uuid.New(), a.id, o2.order, intent(a, o2))
	// o3: no labels on the order, labels from the sales link (source FB, campaign 999).
	order(a, "paid", `{}`, 3000, "3 days", &linkID)
	// o4: no labels at all.
	order(a, "paid", `{}`, 2000, "3 days", nil)
	// o8: refund only through the payment intent: 1000 - 400.
	o8 := order(a, "refunded", `{"utm_source":"fb","utm_campaign":"111"}`, 1000, "1 day", nil)
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, payment_intent_id, succeeded_at)
	      VALUES ($1, $2, 400, 'EUR', 'succeeded', 'provider', $3, now())`, uuid.New(), a.id, intent(a, o8))
	// Not counted: unpaid, paid long before the period, a test order, another organization.
	order(a, "pending_payment", `{"utm_source":"fb","utm_campaign":"111"}`, 777, "1 hour", nil)
	order(a, "paid", `{"utm_source":"fb","utm_campaign":"111"}`, 888, "100 days", nil)
	testMode = true
	order(a, "paid", `{"utm_source":"fb","utm_campaign":"111"}`, 666, "1 hour", nil)
	testMode = false
	order(b, "paid", `{"utm_source":"facebook","utm_campaign":"111"}`, 99999, "1 hour", nil)

	now := time.Now().UTC()
	since := now.AddDate(0, 0, -29).Format("2006-01-02") // allow:timeformat: test
	until := now.Format("2006-01-02")                    // allow:timeformat: test
	groups, err := QueryOrderGroups(ctx, pool, a.id, since, until, "")
	if err != nil {
		t.Fatal(err)
	}
	rep := AdsReport{
		AdAccount: AdAccountInfo{Currency: "EUR"},
		Period:    AdsPeriod{Since: since, Until: until, Days: 30},
		Campaigns: []AdCampaignItem{{ID: "111", Name: "Spring Show", AdMetrics: AdMetrics{SpendMinor: 900, MetaPurchases: 3}}},
	}
	got := Reconcile(rep, groups)
	want := []OursCurrency{{Currency: "EUR", Orders: 3, RevenueMinor: 7500 + 4000 + 600, MatchByID: 2, MatchByName: 1}}
	if len(got.Campaigns[0].Ours) != 1 || got.Campaigns[0].Ours[0] != want[0] {
		t.Fatalf("ours: %+v groups: %+v", got.Campaigns[0].Ours, groups)
	}
	if len(got.Campaigns[0].Flags) != 0 {
		t.Fatalf("flags: %v", got.Campaigns[0].Flags)
	}
	r := got.Reconciliation
	if r.OrdersTotal != 5 || r.OrdersTagged != 4 || r.OrdersUntagged != 1 {
		t.Fatalf("counts: %+v", r)
	}
	if r.UnmatchedMeta.Orders != 1 || len(r.UnmatchedMeta.ByCurrency) != 1 ||
		r.UnmatchedMeta.ByCurrency[0] != (CurrencyTotal{Currency: "EUR", Orders: 1, RevenueMinor: 3000}) {
		t.Fatalf("unmatched: %+v", r.UnmatchedMeta)
	}

	// Period bounds follow the ad account's zone: an order paid at 21.12 01:30
	// Asia/Jerusalem (23:30 UTC on the 20th) belongs to 21.12, not to 20.12.
	tzPaid := time.Date(2026, 12, 21, 1, 30, 0, 0, time.FixedZone("IST", 2*3600))
	tzOrder := order(a, "paid", `{"utm_source":"facebook","utm_campaign":"tz"}`, 1234, "1 hour", nil)
	exec(`UPDATE orders SET paid_at = $2 WHERE id = $1`, tzOrder.order, tzPaid)
	for _, c := range []struct {
		day, tz string
		want    int
	}{{"2026-12-21", "Asia/Jerusalem", 1}, {"2026-12-20", "Asia/Jerusalem", 0}, {"2026-12-20", "", 1}, {"2026-12-21", "", 0}} {
		g, err := QueryOrderGroups(ctx, pool, a.id, c.day, c.day, c.tz)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, x := range g {
			if x.Campaign == "tz" {
				n += int(x.Orders)
			}
		}
		if n != c.want {
			t.Fatalf("day %s zone %q: tz order count %d, want %d", c.day, c.tz, n, c.want)
		}
	}

	// A bare fbclid last touch counts to the campaign of a Meta first touch at
	// most 90 days older; an older first touch changes nothing.
	bare := func(campaign, firstLanded string) string {
		return `{"utm_source":"facebook","utm_medium":"fbclid","landed_at":"2026-12-20T12:00:00Z",` +
			`"first":{"utm_source":"ig","utm_campaign":"` + campaign + `","landed_at":"` + firstLanded + `"}}`
	}
	order(a, "paid", bare("ft-recent", "2026-09-21T12:00:00Z"), 100, "1 hour", nil)
	order(a, "paid", bare("ft-old", "2026-09-21T11:59:59Z"), 200, "1 hour", nil)
	ft, err := QueryOrderGroups(ctx, pool, a.id, since, until, "")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int64{}
	for _, x := range ft {
		seen[x.Source+"|"+x.Campaign] += x.Orders
	}
	if seen["ig|ft-recent"] != 1 || seen["facebook|"] != 1 || seen["ig|ft-old"] != 0 {
		t.Fatalf("first touch groups: %v", seen)
	}

	// The other organization sees only its own order.
	gb, err := QueryOrderGroups(ctx, pool, b.id, since, until, "")
	if err != nil || len(gb) != 1 || gb[0].Orders != 1 || gb[0].RevenueMinor != 99999 {
		t.Fatalf("org B: %+v %v", gb, err)
	}
}
