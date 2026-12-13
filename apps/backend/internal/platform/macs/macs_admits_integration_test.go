//go:build integration

// macs_admits_integration_test.go — a ticket of a category that does not
// admit (migration 0238, ticket_tiers.admits = false: goods handed over by
// the ticket's barcode) never reaches MACS as an entry ticket (spec
// 08_architecture/71 §12).
//
// MACS stores every ticket it is handed as valid, so such a ticket is left
// out of the "all" and "valid" exports and of the order.paid push. A ticket
// exported before its category stopped admitting is still in MACS, so the
// "revoked" list carries it from the moment of the change
// (ticket_tiers.admits_changed_at) and the MACS operator strikes it by hand.
//
// Run with DATABASE_URL against a migrated database.
package macs_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/macs"
)

func TestMACS_NonAdmittingCategory_LeftOutOfEntryExportsAndListedAsRevoked(t *testing.T) {
	pool := roundtripPool(t)
	ctx := context.Background()

	suffix := uuid.New().String()[:8]
	orgID, cityID, venueID := uuid.New(), uuid.New(), uuid.New()
	eventID, sessionID, channelID := uuid.New(), uuid.New(), uuid.New()
	orderID, checkoutID := uuid.New(), uuid.New()
	mainTier, wineTier := uuid.New(), uuid.New()
	citySlug := "macs-admits-city-" + suffix

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed exec: %v\nSQL: %s", err, sql)
		}
	}

	var countryID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM countries WHERE iso2='IL' LIMIT 1`).Scan(&countryID); err != nil {
		t.Skipf("IL country not found (migration 0006 not applied?): %v", err)
	}
	mustExec(`INSERT INTO cities (id, country_id, slug) VALUES ($1, $2, $3)`, cityID, countryID, citySlug)
	mustExec(`INSERT INTO i18n_text (namespace, key, locale, value) VALUES ('geo.cities', $1, 'en', 'Admits City')`, citySlug)
	mustExec(`INSERT INTO organizations (id, name, slug) VALUES ($1, $2, $3)`,
		orgID, "MACS Admits Org "+suffix, "macs-admits-"+suffix)
	mustExec(`INSERT INTO venues (id, org_id, name, city_id, timezone) VALUES ($1, $2, $3, $4, 'Europe/Prague')`,
		venueID, orgID, "Admits Venue", cityID)
	mustExec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, $3, 'draft', 'private')`,
		eventID, orgID, "Admits Event")
	mustExec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, admission_mode, currency, currency_source)
		VALUES ($1, $2, $3, NOW()+INTERVAL '90 days', NOW()+INTERVAL '90 days 3 hours', 100, 'draft', 'general_admission', 'EUR', 'override')`,
		sessionID, eventID, venueID)
	mustExec(`INSERT INTO ticket_tiers (id, session_id, name, pricing_mode, price_amount, currency, sort_order)
		VALUES ($1, $3, 'Main', 'fixed', 2000, 'EUR', 0), ($2, $3, 'Wine', 'fixed', 1000, 'EUR', 1)`,
		mainTier, wineTier, sessionID)
	mustExec(`UPDATE ticket_tiers SET is_addon = true WHERE id = $1`, wineTier)
	mustExec(`INSERT INTO sales_channels (id, org_id, name) VALUES ($1, $2, $3)`, channelID, orgID, "Admits Channel")

	res, err := gen.New(pool).InsertReservation(ctx, orgID, channelID, sessionID, nil, nil, 2, time.Now().UTC().Add(30*time.Minute))
	if err != nil {
		t.Fatalf("InsertReservation: %v", err)
	}
	mustExec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state,
			subtotal, discount, total, currency, payment_provider, completed_at)
		VALUES ($1, $2, $3, $4, 'completed', 3000, 0, 3000, 'EUR', 'stripe', NOW())`,
		checkoutID, orgID, channelID, res.ID)
	mustExec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id,
			reservation_id, source, status, currency, subtotal, discount, charge, total, buyer_email, paid_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'checkout_api','paid','EUR',3000,0,0,3000,'admits@example.com',NOW())`,
		orderID, orgID, channelID, eventID, sessionID, checkoutID, res.ID)
	mainTicket, wineTicket := uuid.New(), uuid.New()
	mustExec(`INSERT INTO tickets (id, session_id, checkout_session_id, order_id, tier_id, status, issued_at, ordinal)
		VALUES ($1,$3,$4,$5,$6,'active',NOW(),1), ($2,$3,$4,$5,$7,'active',NOW(),2)`,
		mainTicket, wineTicket, sessionID, checkoutID, orderID, mainTier, wineTier)

	t.Cleanup(func() {
		c := context.Background()
		pool.Exec(c, `DELETE FROM tickets WHERE session_id=$1`, sessionID)
		pool.Exec(c, `DELETE FROM orders WHERE id=$1`, orderID)
		pool.Exec(c, `DELETE FROM checkout_sessions WHERE id=$1`, checkoutID)
		pool.Exec(c, `DELETE FROM reservations WHERE session_id=$1`, sessionID)
		pool.Exec(c, `DELETE FROM ticket_tiers WHERE session_id=$1`, sessionID)
		pool.Exec(c, `DELETE FROM sales_channels WHERE id=$1`, channelID)
		pool.Exec(c, `DELETE FROM sessions WHERE id=$1`, sessionID)
		pool.Exec(c, `DELETE FROM events WHERE id=$1`, eventID)
		pool.Exec(c, `DELETE FROM venues WHERE id=$1`, venueID)
		pool.Exec(c, `DELETE FROM organizations WHERE id=$1`, orgID)
		pool.Exec(c, `DELETE FROM i18n_text WHERE namespace='geo.cities' AND key=$1`, citySlug)
		pool.Exec(c, `DELETE FROM cities WHERE id=$1`, cityID)
	})

	export := func(mode macs.ExportMode, since *time.Time) macs.Export {
		t.Helper()
		out, err := macs.QueryAndBuildExportFiltered(ctx, pool, sessionID, mode, since)
		if err != nil {
			t.Fatalf("export %s: %v", mode, err)
		}
		return out
	}
	categories := func(e macs.Export) map[string]int {
		out := map[string]int{}
		for _, o := range e {
			for _, tk := range o.TicketList {
				out[tk.Category]++
			}
		}
		return out
	}

	// An add-on that still admits ("extra child") is an entry ticket.
	if got := categories(export(macs.ExportModeValid, nil)); got["Main"] != 1 || got["Wine"] != 1 {
		t.Fatalf("valid export while the add-on admits: %v, want Main and Wine", got)
	}

	beforeChange := time.Now().Add(-time.Minute)
	mustExec(`UPDATE ticket_tiers SET admits = false, admits_changed_at = now() WHERE id = $1`, wineTier)

	for _, mode := range []macs.ExportMode{macs.ExportModeAll, macs.ExportModeValid} {
		got := categories(export(mode, nil))
		if got["Wine"] != 0 || got["Main"] != 1 {
			t.Errorf("%s export: %v, want Main only", mode, got)
		}
	}

	revoked := export(macs.ExportModeRevoked, &beforeChange)
	if got := categories(revoked); got["Wine"] != 1 || got["Main"] != 0 {
		t.Errorf("revoked export since before the change: %v, want Wine only", got)
	}
	for _, o := range revoked {
		for _, tk := range o.TicketList {
			if tk.HolderStatus != macs.StatusRefunded {
				t.Errorf("revoked list holderStatus = %d, want %d", tk.HolderStatus, macs.StatusRefunded)
			}
			if tk.RefundDate == nil {
				t.Errorf("revoked list carries no date for %s", tk.Category)
			}
		}
	}
	afterChange := time.Now().Add(time.Hour)
	if got := categories(export(macs.ExportModeRevoked, &afterChange)); len(got) != 0 {
		t.Errorf("revoked export since after the change: %v, want none", got)
	}

	// The order.paid push carries the entry ticket only.
	order, err := macs.QueryAndBuildOrder(ctx, pool, orderID)
	if err != nil || order == nil {
		t.Fatalf("QueryAndBuildOrder: %v %v", order, err)
	}
	if len(order.TicketList) != 1 || order.TicketList[0].Category != "Main" {
		t.Errorf("order.paid ticketList = %+v, want the Main ticket only", order.TicketList)
	}
}
