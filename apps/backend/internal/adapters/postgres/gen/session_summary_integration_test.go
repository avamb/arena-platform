//go:build integration

package gen_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// TestSessionSummary_LiveDB runs the six hand-written session-summary
// wrappers against a real schema: a unit test cannot catch a column-count or
// type mismatch in a hand-maintained scanner. The fixture is one session with
// a seated category (one seat sold here, one sold upstream, one withheld, one
// free), one paid order and one external refund.
func TestSessionSummary_LiveDB(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set — skipping live DB integration test")
	}
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, mustPoolConfig(t, dsn, 4))
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()

	var (
		orgID, venueID, evtID, sessID = uuid.New(), uuid.New(), uuid.New(), uuid.New()
		chanID, resvID, csID, orderID = uuid.New(), uuid.New(), uuid.New(), uuid.New()
		tierID, tktID, itemID, refID  = uuid.New(), uuid.New(), uuid.New(), uuid.New()
		nonce                         = orgID.String()[:8]
		// The late-payment refund of an order that expired before its
		// payment arrived: money returned that was never counted as sold.
		lateOrderID, latePIID, lateRefID = uuid.New(), uuid.New(), uuid.New()
		lateResvID, lateCSID             = uuid.New(), uuid.New()
		shopID, shopRefundID, sharedPIID = uuid.New(), uuid.New(), uuid.New()
		linkID                           = uuid.New()
	)

	cleanup := func() {
		// tickets.refund_id and refunds.ticket_id point at each other.
		for _, step := range []struct {
			sql string
			arg uuid.UUID
		}{
			{`UPDATE tickets SET refund_id = NULL WHERE id = $1`, tktID},
			{`DELETE FROM refunds WHERE ticket_id = $1`, tktID},
			{`DELETE FROM refunds WHERE id = $1`, shopRefundID},
			{`DELETE FROM shop_orders WHERE id = $1`, shopID},
			{`DELETE FROM payment_intents WHERE id = $1`, sharedPIID},
			{`DELETE FROM refunds WHERE id = $1`, refID},
			{`DELETE FROM refunds WHERE id = $1`, lateRefID},
			{`DELETE FROM payment_intents WHERE id = $1`, latePIID},
			{`DELETE FROM orders WHERE id = $1`, lateOrderID},
			{`DELETE FROM checkout_sessions WHERE id = $1`, lateCSID},
			{`DELETE FROM reservations WHERE id = $1`, lateResvID},
			{`DELETE FROM order_items WHERE id = $1`, itemID},
			{`DELETE FROM tickets WHERE id = $1`, tktID},
			{`DELETE FROM orders WHERE id = $1`, orderID},
			{`DELETE FROM sales_links WHERE id = $1`, linkID},
			{`DELETE FROM session_seats WHERE session_id = $1`, sessID},
			{`DELETE FROM checkout_sessions WHERE id = $1`, csID},
			{`DELETE FROM reservations WHERE id = $1`, resvID},
			{`DELETE FROM ticket_tiers WHERE id = $1`, tierID},
			{`DELETE FROM sales_channels WHERE id = $1`, chanID},
			{`DELETE FROM sessions WHERE id = $1`, sessID},
			{`DELETE FROM events WHERE id = $1`, evtID},
			{`DELETE FROM venues WHERE id = $1`, venueID},
			{`DELETE FROM organizations WHERE id = $1`, orgID},
		} {
			if _, err := pool.Exec(context.Background(), step.sql, step.arg); err != nil {
				t.Logf("cleanup %q: %v", step.sql, err)
			}
		}
	}
	defer cleanup()

	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("fixture %q: %v", sql, err)
		}
	}
	exec(`INSERT INTO organizations (id, name, slug) VALUES ($1, $2, $3)`, orgID, "Summary Org "+nonce, "summary-"+nonce)
	exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, $3, 'Europe/Prague')`, venueID, orgID, "Summary Hall "+nonce)
	exec(`INSERT INTO events (id, org_id, name) VALUES ($1, $2, $3)`, evtID, orgID, "Summary Event "+nonce)
	exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, currency, currency_source)
	      VALUES ($1, $2, $3, now() + interval '30 days', now() + interval '30 days 2 hours', 100, 'CZK', 'override')`,
		sessID, evtID, venueID)
	exec(`INSERT INTO sales_channels (id, org_id, name, payment_mode, provider)
	      VALUES ($1, $2, $3, 'direct_merchant', 'stripe')`, chanID, orgID, "Channel "+nonce)
	exec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency)
	      VALUES ($1, $2, 'Balcony', 'fixed', 50000, 'CZK')`, tierID, sessID)
	exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at, converted_at)
	      VALUES ($1, $2, $3, $4, 1, 'converted', now() + interval '1 hour', now())`, resvID, orgID, chanID, sessID)
	exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state)
	      VALUES ($1, $2, $3, $4, 'completed')`, csID, orgID, chanID, resvID)

	seat := func(key, status string, reservation *uuid.UUID) {
		exec(`INSERT INTO session_seats (session_id, seat_key, sector_name, row_name, seat_number, tier_id, status, reservation_id)
		      VALUES ($1, $2, 'Balcony', '1', $2, $3, $4, $5)`, sessID, key, tierID, status, reservation)
	}
	seat("1", "sold", &resvID) // sold here
	seat("2", "sold", nil)     // sold upstream
	seat("3", "unavailable", nil)
	seat("4", "available", nil)

	exec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id,
	                          source, status, currency, subtotal, discount, charge, total, buyer_name, buyer_email)
	      VALUES ($1, $2, $3, $4, $5, $6, $7, 'bil24_gateway', 'paid', 'CZK', 50000, 1000, 2000, 51000, 'x', 'x@example.test')`,
		orderID, orgID, chanID, evtID, sessID, csID, resvID)
	exec(`INSERT INTO tickets (id, checkout_session_id, session_id, tier_id, holder_email, order_id)
	      VALUES ($1, $2, $3, $4, 'x@example.test', $5)`, tktID, csID, sessID, tierID, orderID)
	exec(`INSERT INTO order_items (id, order_id, ordinal, kind, tier_id, ticket_id, unit_price, discount, charge, total)
	      VALUES ($1, $2, 1, 'ticket', $3, $4, 50000, 1000, 2000, 51000)`, itemID, orderID, tierID, tktID)
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, order_id, ticket_id, succeeded_at)
	      VALUES ($1, $2, 51000, 'CZK', 'succeeded', 'external', $3, $4, now())`, refID, orgID, orderID, tktID)
	exec(`INSERT INTO sales_links (id, org_id, code, target_kind, event_id, label)
	      VALUES ($1, $2, $3, 'event', $4, 'Summary link')`,
		linkID, orgID, strings.NewReplacer("0", "2", "1", "3").Replace(nonce[:7]), evtID)
	exec(`UPDATE orders SET sales_link_id = $1 WHERE id = $2`, linkID, orderID)
	exec(`INSERT INTO payment_intents (id, org_id, checkout_session_id, provider, amount, shop_amount, currency, state)
	      VALUES ($1, $2, $3, 'stripe', 58000, 7000, 'CZK', 'succeeded')`, sharedPIID, orgID, csID)
	exec(`INSERT INTO shop_orders (id, org_id, order_token, status, delivery_kind, currency, subtotal, total, origin,
	                              checkout_session_id, ticket_order_id, pickup_session_id, payment_intent_id, paid_at)
	      VALUES ($1, $2, replace($1::uuid::text, '-', '') || repeat('0', 32), 'refunded', 'pickup', 'CZK',
	              7000, 7000, 'ticket_cart', $3, $4, $5, $6, now())`, shopID, orgID, csID, orderID, sessID, sharedPIID)
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, payment_intent_id, shop_order_id, succeeded_at)
	      VALUES ($1, $2, 7000, 'CZK', 'succeeded', 'provider', $3, $4, now())`, shopRefundID, orgID, sharedPIID, shopID)
	exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, quantity, state, expires_at)
	      VALUES ($1, $2, $3, $4, 1, 'expired', now() - interval '1 hour')`, lateResvID, orgID, chanID, sessID)
	exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state)
	      VALUES ($1, $2, $3, $4, 'expired')`, lateCSID, orgID, chanID, lateResvID)
	exec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id, reservation_id,
	                          source, status, currency, subtotal, discount, charge, total, buyer_name, buyer_email)
	      VALUES ($1, $2, $3, $4, $5, $6, $7, 'public_feed', 'expired', 'CZK', 30000, 0, 0, 30000, 'y', 'y@example.test')`,
		lateOrderID, orgID, chanID, evtID, sessID, lateCSID, lateResvID)
	exec(`INSERT INTO payment_intents (id, org_id, provider, amount, currency, state)
	      VALUES ($1, $2, 'stripe', 30000, 'CZK', 'succeeded')`, latePIID, orgID)
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, order_id, payment_intent_id, succeeded_at)
	      VALUES ($1, $2, 30000, 'CZK', 'succeeded', 'provider', $3, $4, now())`, lateRefID, orgID, lateOrderID, latePIID)

	q := gen.New(pool)

	header, err := q.GetSessionSummaryHeader(ctx, sessID, orgID)
	if err != nil {
		t.Fatalf("GetSessionSummaryHeader: %v", err)
	}
	if header.EventID != evtID || header.CapacityTotal != 100 || header.SeatingPlanVersionID != nil {
		t.Errorf("header: %+v", header)
	}
	if header.VenueTimezone == nil || *header.VenueTimezone != "Europe/Prague" {
		t.Errorf("venue timezone: %v", header.VenueTimezone)
	}
	// Another organization must not see the session at all.
	if _, err := q.GetSessionSummaryHeader(ctx, sessID, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("foreign org: got %v, want pgx.ErrNoRows", err)
	}

	places, err := q.ListSessionSummaryPlaces(ctx, []uuid.UUID{sessID})
	if err != nil {
		t.Fatalf("ListSessionSummaryPlaces: %v", err)
	}
	if len(places) != 1 {
		t.Fatalf("places rows: %+v", places)
	}
	p := places[0]
	if p.TierID == nil || *p.TierID != tierID || p.Kind != "seat" ||
		p.Available != 1 || p.Held != 0 || p.Sold != 2 || p.SoldUpstream != 1 || p.Unavailable != 1 {
		t.Errorf("places: %+v", p)
	}

	tiers, err := q.ListSessionSummaryTiers(ctx, []uuid.UUID{sessID})
	if err != nil {
		t.Fatalf("ListSessionSummaryTiers: %v", err)
	}
	if len(tiers) != 1 || tiers[0].ID != tierID || tiers[0].PaidItems != 1 || tiers[0].PaidRevenue != 51000 {
		t.Errorf("tiers: %+v", tiers)
	}

	orders, err := q.ListSessionSummaryOrders(ctx, []uuid.UUID{sessID})
	if err != nil {
		t.Fatalf("ListSessionSummaryOrders: %v", err)
	}
	// One paid row and one expired row (the late-payment order).
	paidRows := 0
	for _, o := range orders {
		if o.Status != "paid" {
			continue
		}
		paidRows++
		if o.Orders != 1 || o.Total != 51000 || o.Charge != 2000 || o.Discount != 1000 {
			t.Errorf("paid orders: %+v", o)
		}
	}
	if len(orders) != 2 || paidRows != 1 {
		t.Errorf("orders: %+v", orders)
	}

	ticketRows, err := q.ListSessionSummaryTickets(ctx, []uuid.UUID{sessID})
	if err != nil {
		t.Fatalf("ListSessionSummaryTickets: %v", err)
	}
	if len(ticketRows) != 1 {
		t.Fatalf("ticket rows: %+v", ticketRows)
	}
	if tickets := ticketRows[0]; tickets.SessionID != sessID || tickets.Active != 1 || tickets.Cancelled != 0 || tickets.Used != 0 {
		t.Errorf("tickets: %+v", tickets)
	}

	compl, err := q.ListSessionSummaryComplimentary(ctx, []uuid.UUID{sessID})
	if err != nil {
		t.Fatalf("ListSessionSummaryComplimentary: %v", err)
	}
	if len(compl) != 1 || compl[0].SessionID != sessID || compl[0].Orders != 0 || compl[0].Tickets != 0 {
		t.Errorf("complimentary: %+v", compl)
	}

	evHeader, err := q.GetEventSummaryHeader(ctx, evtID, orgID)
	if err != nil || evHeader.OrgID != orgID || evHeader.Name != "Summary Event "+nonce {
		t.Errorf("GetEventSummaryHeader: %+v %v", evHeader, err)
	}
	if _, err := q.GetEventSummaryHeader(ctx, evtID, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("foreign org event header: got %v, want pgx.ErrNoRows", err)
	}
	evSessions, err := q.ListEventSummarySessions(ctx, evtID)
	if err != nil || len(evSessions) != 1 || evSessions[0].ID != sessID || evSessions[0].VenueName == nil {
		t.Errorf("ListEventSummarySessions: %+v %v", evSessions, err)
	}

	refunds, err := q.ListSessionSummaryRefunds(ctx, []uuid.UUID{sessID})
	if err != nil {
		t.Fatalf("ListSessionSummaryRefunds: %v", err)
	}
	// The late-payment refund of the expired order is not in the summary: it
	// would drive the net below what was ever sold.
	if len(refunds) != 1 || refunds[0].Settlement != "external" || refunds[0].State != "succeeded" ||
		refunds[0].Refunds != 1 || refunds[0].Amount != 51000 {
		t.Errorf("refunds: %+v", refunds)
	}
	sources, err := q.ListSessionSummarySources(ctx, sessID, orgID)
	if err != nil || len(sources) != 1 || sources[0].Orders != 1 || sources[0].Amount != 0 {
		t.Errorf("session sources = %+v, %v, want one order netting zero", sources, err)
	}
	linkTotals, err := q.SalesLinkOrdersAggregate(ctx, linkID, orgID)
	if err != nil || len(linkTotals) != 1 || linkTotals[0].RevenueMinor != 0 {
		t.Errorf("sales link totals = %+v, %v, want zero net revenue", linkTotals, err)
	}
	now := time.Now().UTC()
	window := gen.FunnelWindow{EventID: evtID, OrgID: orgID, From: now.AddDate(0, 0, -1), To: now.AddDate(0, 0, 1), Zone: "UTC", SessionID: &sessID}
	funnel, err := q.ListFunnelServerRows(ctx, window)
	if err != nil {
		t.Fatal(err)
	}
	var paid, net int64
	for _, row := range funnel {
		paid += row.Paid
		net += row.Revenue
	}
	if paid != 1 || net != 0 {
		t.Errorf("funnel paid = %d, net = %d, want 1 and 0", paid, net)
	}
	exec(`UPDATE sales_channels SET settings = '{"gateway_token_hash":"fixture"}' WHERE id = $1`, chanID)
	gateway, err := q.ListFunnelGatewayOrders(ctx, window)
	if err != nil || len(gateway) != 1 || gateway[0].Paid != 1 || gateway[0].Revenue != 0 {
		t.Errorf("gateway funnel = %+v, %v, want one order netting zero", gateway, err)
	}
	report, err := q.AggregateRefundsForEvent(ctx, evtID)
	if err != nil || report.Quantity != 1 || report.NetAmount != 51000 {
		t.Errorf("event refunds = %+v, %v, want one ticket refund of 51000", report, err)
	}
	tickets, err := q.ListAccountingTickets(ctx, []uuid.UUID{sessID}, 0, 10)
	if err != nil || len(tickets) != 1 || tickets[0].RefundAmount == nil || *tickets[0].RefundAmount != 51000 {
		t.Errorf("accounting tickets = %+v, %v, want one ticket with its 51000 refund", tickets, err)
	}

	// Several refunds of one ticket: the workbook shows the money returned,
	// the same total as the summary, whatever tickets.refund_price says.
	accounting := func(step string, want int64, settlement string) {
		t.Helper()
		rows, err := q.ListAccountingTickets(ctx, []uuid.UUID{sessID}, 0, 10)
		if err != nil || len(rows) != 1 || rows[0].RefundAmount == nil || *rows[0].RefundAmount != want {
			t.Errorf("%s: accounting tickets = %+v, %v, want a refund of %d", step, rows, err, want)
			return
		}
		if got := rows[0].RefundSettlement; settlement == "" && got != nil || settlement != "" && (got == nil || *got != settlement) {
			t.Errorf("%s: settlement = %v, want %q", step, got, settlement)
		}
	}
	exec(`UPDATE refunds SET amount = 40000, succeeded_at = now() - interval '1 day' WHERE id = $1`, refID)
	exec(`INSERT INTO refunds (org_id, amount, currency, state, settlement, payment_intent_id, ticket_id, succeeded_at)
	      VALUES ($1, 10000, 'CZK', 'succeeded', 'provider', $2, $3, now())`, orgID, sharedPIID, tktID)
	exec(`INSERT INTO refunds (org_id, amount, currency, state, settlement, payment_intent_id, ticket_id)
	      VALUES ($1, 700, 'CZK', 'failed', 'provider', $2, $3)`, orgID, sharedPIID, tktID)
	exec(`INSERT INTO refunds (org_id, amount, currency, state, settlement, payment_intent_id, ticket_id, origin, succeeded_at)
	      VALUES ($1, 300, 'CZK', 'succeeded', 'provider', $2, $3, 'referral_cashback', now())`, orgID, sharedPIID, tktID)
	exec(`UPDATE tickets SET refund_price = 10000 WHERE id = $1`, tktID)
	accounting("two refunds", 50000, "provider")
	refunds, err = q.ListSessionSummaryRefunds(ctx, []uuid.UUID{sessID})
	if err != nil {
		t.Fatal(err)
	}
	var returned int64
	for _, r := range refunds {
		if r.State == "succeeded" && r.Origin != "referral_cashback" {
			returned += r.Amount
		}
	}
	if returned != 50000 {
		t.Errorf("summary refunds = %d, want the workbook's 50000", returned)
	}

	// A ticket whose refund the cancel route booked, linked by refund_id.
	exec(`DELETE FROM refunds WHERE ticket_id = $1`, tktID)
	markID := uuid.New()
	exec(`INSERT INTO refunds (id, org_id, amount, currency, state, settlement, payment_intent_id, cancelled_ticket_id, succeeded_at)
	      VALUES ($1, $2, 9000, 'CZK', 'succeeded', 'provider', $3, $4, now())`, markID, orgID, sharedPIID, tktID)
	exec(`UPDATE tickets SET refund_id = $2 WHERE id = $1`, tktID, markID)
	accounting("a cancel-route refund", 9000, "provider")
	exec(`UPDATE tickets SET refund_id = NULL WHERE id = $1`, tktID)
	exec(`DELETE FROM refunds WHERE id = $1`, markID)
	// No refund row at all: the ticket's own record answers.
	accounting("no refund row", 10000, "")
}
