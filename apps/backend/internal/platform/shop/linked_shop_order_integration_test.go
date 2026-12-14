//go:build integration && stage2_2

package shop

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Tests of the stage 2.2 interface of spec 71 (sections 6.2, 6.3 and the
// "Склад и бронь" and "Прочее" lists of section 14):
//
//	UpsertLinkedShopOrderTx(ctx, tx, checkout, sessionID, items []LinkedItem, ageConfirmed bool) (*LinkedOrder, error)
//	ReplaceLinkedShopItemsTx(ctx, tx, checkoutID, items, ageConfirmed, linesVersion) error
//
// Assumed shapes, to be adjusted in one place if stage 2.2 differs:
// LinkedItem{VariantID uuid.UUID; Qty int}, LinkedOrder has an ID uuid.UUID,
// ReplaceLinkedShopItemsTx returns only an error (see replaceItems below).

// upsert is the one place that calls UpsertLinkedShopOrderTx.
func (e *linkedShopEnv) upsert(ctx context.Context, tx pgx.Tx, checkout gen.CheckoutSessionRow, items []LinkedItem, age bool) (uuid.UUID, error) {
	o, err := UpsertLinkedShopOrderTx(ctx, tx, checkout, e.session, items, age)
	if err != nil {
		return uuid.Nil, err
	}
	return o.ID, nil
}

// replaceItems is the one place that calls ReplaceLinkedShopItemsTx.
func (e *linkedShopEnv) replaceItems(ctx context.Context, tx pgx.Tx, checkoutID uuid.UUID, items []LinkedItem, age bool) error {
	return ReplaceLinkedShopItemsTx(ctx, tx, checkoutID, items, age, linkedShopVersionSeen)
}

// wantRefusal fails unless err is a typed shop refusal with this status (and,
// when code is not empty, this code).
func wantRefusal(t *testing.T, err error, status int, code string) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want status %d %s", status, code)
	}
	se, ok := AsError(err)
	if !ok {
		t.Fatalf("error %v is not a typed shop refusal, want status %d %s", err, status, code)
	}
	if se.Status != status || (code != "" && se.Code != code) {
		t.Fatalf("refusal = %d %s, want %d %s", se.Status, se.Code, status, code)
	}
	return se
}

func wantShortage(t *testing.T, err error, variantID uuid.UUID, requested, available int) {
	t.Helper()
	se := wantRefusal(t, err, http.StatusConflict, "shop.out_of_stock")
	raw, err := json.Marshal(se.Details["items"])
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("read short lines: %v", err)
	}
	want := []map[string]any{{
		"variant_id": variantID.String(),
		"requested":  float64(requested),
		"available":  float64(available),
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("short lines = %s, want %v", raw, want)
	}
}

// ----- section 6.2: checks -----

// A cart with goods and no admitting ticket is 422 and nothing is written.
func TestLinkedShopOrder_ItemsWithoutTicket_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{addonOnlyBuy: true})
	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("a linked order was written for a cart without an entry ticket")
	}
}

func TestLinkedShopOrder_TicketForDifferentSession_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	otherSession, _ := e.newPickupSession()
	e.newTicketOrder(e.mainTier)

	tx := e.beginTx()
	ctx := context.Background()
	item := e.item(1)
	item.SessionID = otherSession
	err := e.replaceItems(ctx, tx, e.checkout.ID, []LinkedItem{item}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket")
	if _, found := e.orderInSession(tx, e.checkout.ID, otherSession); found {
		t.Fatal("a linked order was written for a pickup session without an entry ticket")
	}
	if n := e.held(tx); n != 0 {
		t.Fatalf("held = %d after the refusal, want 0", n)
	}

	item.SessionID = e.session
	if err := e.replaceItems(ctx, tx, e.checkout.ID, []LinkedItem{item}, true); err != nil {
		t.Fatalf("same product with pickup at the ticketed session: %v", err)
	}
}

func TestLinkedShopOrder_OrdersForDifferentSessionsStaySeparate(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	otherSession, otherTier := e.newPickupSession()
	e.newTicketOrder(e.mainTier, otherTier)
	tx := e.beginTx()
	ctx := context.Background()
	otherItem := e.item(2)
	otherItem.SessionID = otherSession
	if err := e.replaceItems(ctx, tx, e.checkout.ID, []LinkedItem{otherItem, e.item(1)}, true); err != nil {
		t.Fatal(err)
	}
	first, foundFirst := e.orderIn(tx, e.checkout.ID)
	second, foundSecond := e.orderInSession(tx, e.checkout.ID, otherSession)
	if !foundFirst || !foundSecond || first.ID == second.ID ||
		first.Status != StatusPendingPayment || second.Status != StatusPendingPayment ||
		first.Total != e.price || second.Total != 2*e.price {
		t.Fatalf("expected separate pending orders with totals %d and %d, got %+v and %+v", e.price, 2*e.price, first, second)
	}
	id, err := e.upsert(ctx, tx, e.checkout, []LinkedItem{e.item(3)}, true)
	if err != nil {
		t.Fatal(err)
	}
	updated, found := e.orderIn(tx, e.checkout.ID)
	if id != first.ID || !found || updated.ID != first.ID || updated.Total != 3*e.price {
		t.Fatalf("updated order = %+v, want order %s with total %d", updated, first.ID, 3*e.price)
	}
	untouched, found := e.orderInSession(tx, e.checkout.ID, otherSession)
	if !found || untouched.ID != second.ID || untouched.Status != second.Status || untouched.Total != second.Total {
		t.Fatalf("updating the first order changed the other session's order: before %+v, after %+v", second, untouched)
	}
	if n, delta := e.moves(tx, second.ID, MoveRelease); n != 0 || delta != 0 {
		t.Errorf("the untouched order has %d release rows with delta %d, want none", n, delta)
	}
	if n := e.held(tx); n != 5 {
		t.Errorf("held across both sessions = %d, want 5", n)
	}
}

// The platform does not sell an organizer's goods as merchant of record.
func TestLinkedShopOrder_MerchantOfRecord_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{paymentMode: "merchant_of_record"})
	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "checkout.shop_items_not_allowed")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("a linked order was written on a merchant_of_record channel")
	}
}

// Only AllPay is on the explicit provider list (owner decision 11.12): a Stripe
// channel answers 422 even though Stripe can refund partially.
func TestLinkedShopOrder_ProviderNotAllPay_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{provider: "stripe"})
	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, true)
	se := wantRefusal(t, err, http.StatusUnprocessableEntity, "")
	if se.Code == "" {
		t.Fatal("the provider refusal has no code")
	}
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("a linked order was written on a Stripe channel")
	}
}

// The age gate needs the buyer's tick; with it the order is written.
func TestLinkedShopOrder_AgeGate(t *testing.T) {
	age := 18
	e := newLinkedShopEnv(t, linkedShopOpts{ageGate: &age})
	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, false)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "shop.age_confirmation_required")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("an order was written without the age confirmation")
	}

	tx2 := e.beginTx()
	if _, err := e.upsert(context.Background(), tx2, e.checkout, []LinkedItem{e.item(1)}, true); err != nil {
		t.Fatalf("with age_confirmed: %v", err)
	}
	if _, found := e.orderIn(tx2, e.checkout.ID); !found {
		t.Fatal("no order after a confirmed age")
	}
}

// qty above the offer's max_per_order is refused; the limit itself is fine.
func TestLinkedShopOrder_QtyAboveOfferMaxPerOrder_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{maxPerOrder: 2})
	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(3)}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("an order was written above max_per_order")
	}
	tx2 := e.beginTx()
	if _, err := e.upsert(context.Background(), tx2, e.checkout, []LinkedItem{e.item(2)}, true); err != nil {
		t.Fatalf("qty == max_per_order: %v", err)
	}
}

// qty above shop_settings.max_line_qty is refused even when the offer allows it.
func TestLinkedShopOrder_QtyAboveShopMaxLineQty_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{maxLineQty: 3, maxPerOrder: 10})
	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(4)}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("an order was written above max_line_qty")
	}
	tx2 := e.beginTx()
	if _, err := e.upsert(context.Background(), tx2, e.checkout, []LinkedItem{e.item(3)}, true); err != nil {
		t.Fatalf("qty == max_line_qty: %v", err)
	}
}

func TestLinkedShopOrder_UnavailableShop(t *testing.T) {
	for _, tt := range []struct {
		name string
		sql  string
	}{
		{"disabled", "UPDATE shop_settings SET enabled = false WHERE org_id = $1"},
		{"module closed", "DELETE FROM org_module_periods WHERE org_id = $1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newLinkedShopEnv(t, linkedShopOpts{})
			e.exec(tt.sql, e.org)
			tx := e.beginTx()
			_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, true)
			wantRefusal(t, err, http.StatusNotFound, "shop.not_found")
			if _, found := e.orderIn(tx, e.checkout.ID); found {
				t.Fatal("a linked order was written for an unavailable shop")
			}
		})
	}
}

func TestLinkedShopOrder_RejectsStaleVersionAndKeepsExistingHold(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{stock: 2})
	tx := e.beginTx()
	if _, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, true); err != nil {
		t.Fatal(err)
	}
	err := e.replaceItems(context.Background(), tx, e.checkout.ID, []LinkedItem{e.item(3)}, true)
	wantShortage(t, err, e.variant, 3, 2)
	if n := e.held(tx); n != 1 {
		t.Fatalf("held = %d after the refused replacement, want 1", n)
	}
	if err := e.replaceItems(context.Background(), tx, e.checkout.ID, []LinkedItem{e.item(2)}, true); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, e.replaceItems(context.Background(), tx, e.checkout.ID, nil, true), http.StatusConflict, "checkout.shop_items_changed")
	if n := e.held(tx); n != 2 {
		t.Fatalf("held = %d after the stale replacement, want 2", n)
	}
}

func TestLinkedShopOrder_CopiesPreparedBuyer(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		buyerBeforeShopOrder bool
	}{
		{"buyer attached after creation", false},
		{"buyer already attached at creation", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newLinkedShopEnv(t, linkedShopOpts{})
			ticketOrderID := e.newTicketOrder(e.mainTier)
			tx := e.beginTx()
			ctx := context.Background()
			q := gen.New(tx)
			name, email, phone, locale := "Test Buyer", "buyer@example.test", "+972501234567", "he"
			attachBuyer := func() {
				t.Helper()
				changed, err := q.AttachOrderBuyer(ctx, ticketOrderID, email, &name, &phone, nil)
				if err != nil || !changed {
					t.Fatalf("attach buyer = %v, %v", changed, err)
				}
				if err := q.SetCheckoutBuyerLocale(ctx, e.checkout.ID, locale); err != nil {
					t.Fatal(err)
				}
			}
			if tt.buyerBeforeShopOrder {
				attachBuyer()
			}
			id, err := e.upsert(ctx, tx, e.checkout, []LinkedItem{e.item(1)}, true)
			if err != nil {
				t.Fatal(err)
			}
			if !tt.buyerBeforeShopOrder {
				attachBuyer()
			}
			order, err := q.GetShopOrder(ctx, id, e.org)
			if err != nil {
				t.Fatal(err)
			}
			if order.BuyerEmail != email || order.BuyerName != name || order.BuyerPhone != phone ||
				order.BuyerLocale == nil || *order.BuyerLocale != locale ||
				order.TicketOrderID == nil || *order.TicketOrderID != ticketOrderID {
				t.Fatal("the linked order did not get the attached buyer and ticket order")
			}
		})
	}
}

// A shortage is 409 shop.out_of_stock with its lines, and the ticket booking
// of the cart is neither released nor changed.
func TestLinkedShopOrder_OutOfStock409_KeepsTicketBooking(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{stock: 1})
	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(2)}, true)
	wantShortage(t, err, e.variant, 2, 1)
	// The same transaction is still usable and the booking is untouched.
	state, quantity := e.reservation(tx, e.res)
	if state != "active" || quantity != 2 {
		t.Fatalf("ticket booking = %s x%d, want active x2", state, quantity)
	}
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("an order was written for a short cart")
	}
	if n := e.held(tx); n != 0 {
		t.Fatalf("held = %d after a refused cart, want 0", n)
	}
}

// ----- section 6.3: the order and the hold -----

// The first non-empty list creates the linked order: origin ticket_cart,
// pending_payment, pickup, tied to the checkout and the pickup session, and
// with NO expires_at of its own.
func TestLinkedShopOrder_CreatesTicketCartOrder(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	tx := e.beginTx()
	id, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(2)}, true)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	o, found := e.orderIn(tx, e.checkout.ID)
	if !found || o.ID != id {
		t.Fatalf("linked order for the checkout: found=%v id=%s, want %s", found, o.ID, id)
	}
	if o.Origin != "ticket_cart" || o.Status != "pending_payment" || o.Delivery != "pickup" {
		t.Errorf("order = origin %s status %s delivery %s, want ticket_cart pending_payment pickup", o.Origin, o.Status, o.Delivery)
	}
	if o.PickupSess == nil || *o.PickupSess != e.session || o.CheckoutID == nil || *o.CheckoutID != e.checkout.ID {
		t.Errorf("order links = checkout %v pickup %v, want %s and %s", o.CheckoutID, o.PickupSess, e.checkout.ID, e.session)
	}
	if o.Total != 2*e.price {
		t.Errorf("order total = %d, want %d", o.Total, 2*e.price)
	}
}

// A linked order never lives by its own hour: expires_at is NULL.
func TestLinkedShopOrder_ExpiresAtIsNull(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	tx := e.beginTx()
	if _, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, true); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	o, found := e.orderIn(tx, e.checkout.ID)
	if !found {
		t.Fatal("no linked order")
	}
	if o.ExpiresAt != nil {
		t.Fatalf("expires_at = %v, want NULL", *o.ExpiresAt)
	}
}

// The journal gets one MoveReserve row per tracked variant, for -qty, and the
// goods count as held through ShopHeldSQL.
func TestLinkedShopOrder_JournalsMoveReserve(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	tx := e.beginTx()
	if _, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(2)}, true); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	o, _ := e.orderIn(tx, e.checkout.ID)
	if n, delta := e.moves(tx, o.ID, MoveReserve); n != 1 || delta != -2 {
		t.Fatalf("%s rows = %d with delta %d, want 1 with -2", MoveReserve, n, delta)
	}
	if n := e.held(tx); n != 2 {
		t.Fatalf("held = %d, want 2", n)
	}
}

// A replacement rewrites the lines; the journal writes the release of the old
// hold and a new hold, so the net effect is the new quantity only.
func TestLinkedShopOrder_ReplaceWritesReleaseAndNewReserve(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	tx := e.beginTx()
	if _, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(3)}, true); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := e.replaceItems(context.Background(), tx, e.checkout.ID, []LinkedItem{e.item(1)}, true); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	o, found := e.orderIn(tx, e.checkout.ID)
	if !found || o.Status != "pending_payment" {
		t.Fatalf("order after replace: found=%v status=%s, want pending_payment", found, o.Status)
	}
	var lines, qty int
	if err := tx.QueryRow(context.Background(),
		`SELECT count(*)::int, COALESCE(sum(qty), 0)::int FROM shop_order_items WHERE order_id = $1`, o.ID).Scan(&lines, &qty); err != nil {
		t.Fatal(err)
	}
	if lines != 1 || qty != 1 {
		t.Fatalf("lines = %d with qty %d, want 1 with 1", lines, qty)
	}
	if n, delta := e.moves(tx, o.ID, MoveRelease); n != 1 || delta != 3 {
		t.Errorf("%s rows = %d with delta %d, want 1 with +3", MoveRelease, n, delta)
	}
	if n, delta := e.moves(tx, o.ID, MoveReserve); n != 2 || delta != -4 {
		t.Errorf("%s rows = %d with delta %d, want 2 with -4 (3 then 1)", MoveReserve, n, delta)
	}
	if n := e.held(tx); n != 1 {
		t.Errorf("held after replace = %d, want 1", n)
	}
}

// An empty list cancels the order and frees the goods.
func TestLinkedShopOrder_EmptyReplacementCancels(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	tx := e.beginTx()
	if _, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(2)}, true); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := e.replaceItems(context.Background(), tx, e.checkout.ID, nil, true); err != nil {
		t.Fatalf("empty replacement: %v", err)
	}
	o, found := e.orderIn(tx, e.checkout.ID)
	if !found || o.Status != "cancelled" {
		t.Fatalf("order after an empty list: found=%v status=%s, want cancelled", found, o.Status)
	}
	if n, delta := e.moves(tx, o.ID, MoveRelease); n != 1 || delta != 2 {
		t.Errorf("%s rows = %d with delta %d, want 1 with +2", MoveRelease, n, delta)
	}
	if n := e.held(tx); n != 0 {
		t.Errorf("held after cancel = %d, want 0", n)
	}
	// The ticket booking is not touched by a goods change.
	if state, quantity := e.reservation(tx, e.res); state != "active" || quantity != 2 {
		t.Errorf("ticket booking = %s x%d, want active x2", state, quantity)
	}
}

// ShopHeldSQL holds a ticket_cart in pending_payment and in manual_review with
// no condition on expires_at; a plain shop order keeps the old rule.
func TestLinkedShopOrder_HeldSQLHoldsTicketCart(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	past := time.Now().Add(-time.Hour)
	_, c2 := e.newCart(e.mainTier, 1)
	_, c3 := e.newCart(e.mainTier, 1)
	_, c4 := e.newCart(e.mainTier, 1)
	e.insertOrder("ticket_cart", "pending_payment", 1, nil, &e.checkout.ID, "a@example.test")
	e.insertOrder("ticket_cart", "manual_review", 2, nil, &c2.ID, "b@example.test")
	e.insertOrder("ticket_cart", "pending_payment", 4, &past, &c3.ID, "c@example.test") // no gate on expires_at
	// Not held: a closed linked order, a stale plain order.
	e.insertOrder("ticket_cart", "cancelled", 8, nil, &c4.ID, "d@example.test")
	e.insertOrder("shop", "pending_payment", 16, &past, nil, "e@example.test")
	if got := e.held(e.pool); got != 1+2+4 {
		t.Fatalf("held = %d, want 7 (pending 1 + manual_review 2 + past-expiry ticket_cart 4)", got)
	}
}

// ExpireShopOrders does not touch a ticket_cart, even one with a past expires_at
// in pending_payment; a plain stale order still expires (the control).
func TestLinkedShopOrder_ExpireShopOrdersLeavesTicketCart(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	past := time.Now().Add(-time.Hour)
	_, c2 := e.newCart(e.mainTier, 1)
	nullExp := e.insertOrder("ticket_cart", "pending_payment", 1, nil, &e.checkout.ID, "n@example.test")
	pastExp := e.insertOrder("ticket_cart", "pending_payment", 1, &past, &c2.ID, "p@example.test")
	plain := e.insertOrder("shop", "pending_payment", 1, &past, nil, "s@example.test")

	// The sweep is global, so take the whole batch and look for our rows.
	due, err := e.q.ExpireShopOrders(context.Background(), 10000)
	if err != nil {
		t.Fatalf("ExpireShopOrders: %v", err)
	}
	var sawPlain bool
	for _, d := range due {
		switch d[0] {
		case nullExp, pastExp:
			t.Fatalf("ExpireShopOrders expired a ticket_cart order %s", d[0])
		case plain:
			sawPlain = true
		}
	}
	if !sawPlain {
		t.Fatal("control failed: the stale plain order was not expired")
	}
	for _, id := range []uuid.UUID{nullExp, pastExp} {
		var status string
		if err := e.pool.QueryRow(context.Background(), `SELECT status FROM shop_orders WHERE id = $1`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != "pending_payment" {
			t.Errorf("ticket_cart %s status = %s, want pending_payment", id, status)
		}
	}
}

// Neither unpaid-order limit counts a linked order.
func TestLinkedShopOrder_UnpaidLimitIgnoresTicketCart(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	future := time.Now().Add(time.Hour)
	_, c2 := e.newCart(e.mainTier, 1)
	const email = "limit@example.test"
	const ipHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	e.insertOrder("ticket_cart", "pending_payment", 1, nil, &e.checkout.ID, email)
	linked := e.insertOrder("ticket_cart", "pending_payment", 1, &future, &c2.ID, email)
	e.exec(`UPDATE shop_orders SET buyer_ip_hash = $1 WHERE id = $2`, ipHash, linked)
	n, err := e.q.CountLivePendingShopOrders(context.Background(), e.org, email)
	if err != nil {
		t.Fatalf("CountLivePendingShopOrders: %v", err)
	}
	if n != 0 {
		t.Fatalf("live pending count = %d with only linked orders, want 0", n)
	}
	if n, err := e.q.CountLivePendingShopOrdersByIP(context.Background(), e.org, ipHash); err != nil || n != 0 {
		t.Fatalf("live pending count by address = %d, %v with only linked orders, want 0", n, err)
	}
	// Control: a plain unpaid order still counts.
	plain := e.insertOrder("shop", "pending_payment", 1, &future, nil, email)
	e.exec(`UPDATE shop_orders SET buyer_ip_hash = $1 WHERE id = $2`, ipHash, plain)
	if n, _ := e.q.CountLivePendingShopOrders(context.Background(), e.org, email); n != 1 {
		t.Fatalf("live pending count with one plain order = %d, want 1", n)
	}
	if n, err := e.q.CountLivePendingShopOrdersByIP(context.Background(), e.org, ipHash); err != nil || n != 1 {
		t.Fatalf("live pending count by address = %d, %v with one plain order, want 1", n, err)
	}
}

// ----- last unit -----

// The last unit, two carts at once: exactly one order is written, the other
// cart gets 409 shop.out_of_stock, and one unit stays held.
func TestLinkedShopOrder_LastUnitTwoCarts(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{stock: 1})
	secondRes, second := e.newCart(e.mainTier, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	firstTx := e.beginTx()
	if _, err := e.upsert(ctx, firstTx, e.checkout, []LinkedItem{e.item(1)}, true); err != nil {
		t.Fatal(err)
	}

	// Force the second checkout to read availability after waiting for the
	// first. A read performed in the locking statement can see a stale hold.
	secondPID, result := e.startShopChange(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := e.upsert(ctx, tx, second, []LinkedItem{e.item(1)}, true)
		return err
	})
	e.waitForShopBlock(ctx, secondPID, int32(firstTx.Conn().PgConn().PID()), result)
	if err := firstTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wantShortage(t, <-result, e.variant, 1, 0)
	if state, qty := e.reservation(e.pool, secondRes); state != "active" || qty != 1 {
		t.Fatalf("losing cart's booking = %s x%d, want active x1", state, qty)
	}
	if _, found := e.orderIn(e.pool, second.ID); found {
		t.Fatal("the losing cart has a linked order")
	}
	if n := e.held(e.pool); n != 1 {
		t.Fatalf("held = %d, want 1", n)
	}
	var orders int
	if err := e.pool.QueryRow(context.Background(),
		`SELECT count(*)::int FROM shop_orders WHERE org_id = $1 AND origin = 'ticket_cart' AND status = 'pending_payment'`, e.org).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 1 {
		t.Fatalf("pending linked orders = %d, want 1", orders)
	}
}

func TestLinkedShopOrder_ReplaceLocksOrdersBeforeVariantsInIDOrder(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	_, second := e.newCart(e.mainTier, 1)
	ticketOrderID := e.newTicketOrder(e.mainTier)
	low, high := e.variant, e.newVariant("Second variant", e.opts.stock)
	if low.String() > high.String() {
		low, high = high, low
	}
	lowItem, highItem := LinkedItem{VariantID: low, Qty: 1}, LinkedItem{VariantID: high, Qty: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	setup := e.beginTx()
	firstID, err := e.upsert(ctx, setup, e.checkout, []LinkedItem{highItem}, true)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := e.upsert(ctx, setup, second, []LinkedItem{lowItem}, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := setup.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	blocker := e.beginTx()
	if _, err := blocker.Exec(ctx, `SELECT id FROM shop_variants WHERE id = $1 FOR UPDATE`, high); err != nil {
		t.Fatal(err)
	}
	orderBlocker := e.beginTx()
	if _, err := orderBlocker.Exec(ctx, `SELECT id FROM shop_orders WHERE id = $1 FOR UPDATE`, firstID); err != nil {
		t.Fatal(err)
	}
	firstPID, firstResult := e.startShopChange(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return e.replaceItems(ctx, tx, e.checkout.ID, []LinkedItem{highItem, lowItem}, true)
	})
	e.waitForShopBlock(ctx, firstPID, int32(orderBlocker.Conn().PgConn().PID()), firstResult)

	// A ticket lock precedes the shop order lock, which in turn precedes
	// both variant locks.
	_, err = e.pool.Exec(ctx, `SELECT id FROM orders WHERE id = $1 FOR UPDATE NOWAIT`, ticketOrderID)
	var lockErr *pgconn.PgError
	if !errors.As(err, &lockErr) || lockErr.Code != "55P03" {
		t.Fatalf("ticket order %s should already be locked, got %v", ticketOrderID, err)
	}
	if _, err := e.pool.Exec(ctx, `SELECT id FROM shop_variants WHERE id = $1 FOR UPDATE NOWAIT`, low); err != nil {
		t.Fatalf("lower variant should still be unlocked while waiting for the shop order: %v", err)
	}
	if err := orderBlocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	e.waitForShopBlock(ctx, firstPID, int32(blocker.Conn().PgConn().PID()), firstResult)

	// Both replacements need the same variants, but their old holds and
	// request orders are reversed. The second must wait for the first on the
	// lower variant, before it can reach the externally locked higher one.
	secondPID, secondResult := e.startShopChange(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return e.replaceItems(ctx, tx, second.ID, []LinkedItem{lowItem, highItem}, true)
	})
	e.waitForShopBlock(ctx, secondPID, firstPID, secondResult)
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if firstErr, secondErr := <-firstResult, <-secondResult; firstErr != nil || secondErr != nil {
		t.Fatalf("concurrent replacements failed: first %v, second %v", firstErr, secondErr)
	}

	for _, id := range []uuid.UUID{firstID, secondID} {
		lines, err := e.q.ListShopOrderItems(ctx, []uuid.UUID{id})
		if err != nil {
			t.Fatal(err)
		}
		want := map[uuid.UUID]int32{low: 1, high: 1}
		got := make(map[uuid.UUID]int32)
		for _, line := range lines {
			if line.VariantID == nil {
				t.Fatalf("order %s has a line without a variant", id)
			}
			got[*line.VariantID] = line.Qty
		}
		if len(lines) != 2 || !reflect.DeepEqual(got, want) {
			t.Errorf("order %s has %d lines with quantities %v, want %v", id, len(lines), got, want)
		}
	}
}

func (e *linkedShopEnv) startShopChange(ctx context.Context, change func(context.Context, pgx.Tx) error) (int32, <-chan error) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		cancel()
		e.t.Fatal(err)
	}
	pid := int32(tx.Conn().PgConn().PID())
	result := make(chan error, 1)
	done := make(chan struct{})
	e.t.Cleanup(func() {
		cancel()
		<-done
	})
	go func() {
		defer close(done)
		defer tx.Rollback(context.Background())
		err := change(ctx, tx)
		if err == nil {
			err = tx.Commit(ctx)
		}
		result <- err
	}()
	return pid, result
}

func (e *linkedShopEnv) waitForShopBlock(ctx context.Context, waiting, blocker int32, result <-chan error) {
	e.t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := e.pool.QueryRow(ctx, `SELECT $2::int = ANY(pg_blocking_pids($1))`, waiting, blocker).Scan(&blocked)
		if err != nil {
			e.t.Fatalf("check whether %d is blocked by %d: %v", waiting, blocker, err)
		}
		if blocked {
			return
		}
		select {
		case err := <-result:
			e.t.Fatalf("transaction %d finished before blocking on %d: %v", waiting, blocker, err)
		case <-ctx.Done():
			e.t.Fatalf("transaction %d did not block on %d: %v", waiting, blocker, ctx.Err())
		case <-ticker.C:
		}
	}
}

// The last unit held by a ticket_cart parked in manual_review stays held: the
// next cart gets 409 and its tickets keep their booking.
func TestLinkedShopOrder_LastUnitInManualReviewStaysHeld(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{stock: 1})
	_, other := e.newCart(e.mainTier, 1)
	e.insertOrder("ticket_cart", "manual_review", 1, nil, &other.ID, "mr@example.test")

	tx := e.beginTx()
	_, err := e.upsert(context.Background(), tx, e.checkout, []LinkedItem{e.item(1)}, true)
	wantShortage(t, err, e.variant, 1, 0)
	if state, quantity := e.reservation(tx, e.res); state != "active" || quantity != 2 {
		t.Fatalf("ticket booking = %s x%d, want active x2", state, quantity)
	}
}
