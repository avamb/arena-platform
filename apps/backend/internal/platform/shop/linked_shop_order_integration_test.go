//go:build integration && stage2_2

package shop

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Tests of the stage 2.2 interface of spec 71 (sections 6.2, 6.3 and the
// "Склад и бронь" and "Прочее" lists of section 14):
//
//	UpsertLinkedShopOrderTx(tx, checkout, sessionID, items []ShopItem, ageConfirmed bool) (*ShopOrder, error)
//	ReplaceLinkedShopItemsTx(tx, checkoutID, items, ageConfirmed, linesVersion) error
//
// Assumed shapes, to be adjusted in one place if stage 2.2 differs:
// ShopItem{VariantID uuid.UUID; Qty int}, ShopOrder has an ID uuid.UUID,
// ReplaceLinkedShopItemsTx returns only an error (see replaceItems below).

// upsert is the one place that calls UpsertLinkedShopOrderTx.
func (e *linkedShopEnv) upsert(tx pgx.Tx, checkout gen.CheckoutSessionRow, items []ShopItem, age bool) (uuid.UUID, error) {
	o, err := UpsertLinkedShopOrderTx(tx, checkout, e.session, items, age)
	if err != nil {
		return uuid.Nil, err
	}
	return o.ID, nil
}

// replaceItems is the one place that calls ReplaceLinkedShopItemsTx.
func (e *linkedShopEnv) replaceItems(tx pgx.Tx, checkoutID uuid.UUID, items []ShopItem, age bool) error {
	return ReplaceLinkedShopItemsTx(tx, checkoutID, items, age, linkedShopVersionSeen)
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

// ----- section 6.2: checks -----

// A cart with goods and no admitting ticket is 422 and nothing is written.
func TestLinkedShopOrder_ItemsWithoutTicket_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{addonOnlyBuy: true})
	tx := e.beginTx()
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(1)}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "checkout.shop_items_without_ticket")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("a linked order was written for a cart without an entry ticket")
	}
}

// The platform does not sell an organizer's goods as merchant of record.
func TestLinkedShopOrder_MerchantOfRecord_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{paymentMode: "merchant_of_record"})
	tx := e.beginTx()
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(1)}, true)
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
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(1)}, true)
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
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(1)}, false)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "shop.age_confirmation_required")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("an order was written without the age confirmation")
	}

	tx2 := e.beginTx()
	if _, err := e.upsert(tx2, e.checkout, []ShopItem{e.item(1)}, true); err != nil {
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
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(3)}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("an order was written above max_per_order")
	}
	tx2 := e.beginTx()
	if _, err := e.upsert(tx2, e.checkout, []ShopItem{e.item(2)}, true); err != nil {
		t.Fatalf("qty == max_per_order: %v", err)
	}
}

// qty above shop_settings.max_line_qty is refused even when the offer allows it.
func TestLinkedShopOrder_QtyAboveShopMaxLineQty_422(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{maxLineQty: 3, maxPerOrder: 10})
	tx := e.beginTx()
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(4)}, true)
	wantRefusal(t, err, http.StatusUnprocessableEntity, "")
	if _, found := e.orderIn(tx, e.checkout.ID); found {
		t.Fatal("an order was written above max_line_qty")
	}
	tx2 := e.beginTx()
	if _, err := e.upsert(tx2, e.checkout, []ShopItem{e.item(3)}, true); err != nil {
		t.Fatalf("qty == max_line_qty: %v", err)
	}
}

// A shortage is 409 shop.out_of_stock with its lines, and the ticket booking
// of the cart is neither released nor changed.
func TestLinkedShopOrder_OutOfStock409_KeepsTicketBooking(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{stock: 1})
	tx := e.beginTx()
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(2)}, true)
	se := wantRefusal(t, err, http.StatusConflict, "shop.out_of_stock")
	if len(se.Details) == 0 {
		t.Error("shop.out_of_stock carries no list of short lines")
	}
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
	id, err := e.upsert(tx, e.checkout, []ShopItem{e.item(2)}, true)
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
	if _, err := e.upsert(tx, e.checkout, []ShopItem{e.item(1)}, true); err != nil {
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
	if _, err := e.upsert(tx, e.checkout, []ShopItem{e.item(2)}, true); err != nil {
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
	if _, err := e.upsert(tx, e.checkout, []ShopItem{e.item(3)}, true); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := e.replaceItems(tx, e.checkout.ID, []ShopItem{e.item(1)}, true); err != nil {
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
	if n, delta := e.moves(tx, o.ID, MoveRelease); n < 1 || delta != 3 {
		t.Errorf("%s rows = %d with delta %d, want at least 1 with +3", MoveRelease, n, delta)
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
	if _, err := e.upsert(tx, e.checkout, []ShopItem{e.item(2)}, true); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := e.replaceItems(tx, e.checkout.ID, nil, true); err != nil {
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

// The limit of unpaid orders per e-mail does not count a linked order.
func TestLinkedShopOrder_UnpaidLimitIgnoresTicketCart(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	future := time.Now().Add(time.Hour)
	_, c2 := e.newCart(e.mainTier, 1)
	const email = "limit@example.test"
	e.insertOrder("ticket_cart", "pending_payment", 1, nil, &e.checkout.ID, email)
	e.insertOrder("ticket_cart", "pending_payment", 1, &future, &c2.ID, email)
	n, err := e.q.CountLivePendingShopOrders(context.Background(), e.org, email)
	if err != nil {
		t.Fatalf("CountLivePendingShopOrders: %v", err)
	}
	if n != 0 {
		t.Fatalf("live pending count = %d with only linked orders, want 0", n)
	}
	// Control: a plain unpaid order still counts.
	e.insertOrder("shop", "pending_payment", 1, &future, nil, email)
	if n, _ := e.q.CountLivePendingShopOrders(context.Background(), e.org, email); n != 1 {
		t.Fatalf("live pending count with one plain order = %d, want 1", n)
	}
}

// ----- last unit -----

// The last bottle, two carts at once: exactly one order is written, the other
// cart gets 409 shop.out_of_stock, and one unit stays held.
func TestLinkedShopOrder_LastBottleTwoCarts(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{stock: 1})
	_, second := e.newCart(e.mainTier, 1)
	carts := []gen.CheckoutSessionRow{e.checkout, second}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, len(carts))
	for i := range carts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			ctx := context.Background()
			tx, err := e.pool.Begin(ctx)
			if err != nil {
				errs[i] = err
				return
			}
			if _, err := e.upsert(tx, carts[i], []ShopItem{e.item(1)}, true); err != nil {
				_ = tx.Rollback(ctx)
				errs[i] = err
				return
			}
			errs[i] = tx.Commit(ctx)
		}(i)
	}
	close(start)
	wg.Wait()

	var won, lost int
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		default:
			wantRefusal(t, err, http.StatusConflict, "shop.out_of_stock")
			lost++
		}
	}
	if won != 1 || lost != 1 {
		t.Fatalf("results = %d won, %d lost (%v), want 1 and 1", won, lost, errs)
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

// The last unit held by a ticket_cart parked in manual_review stays held: the
// next cart gets 409 and its tickets keep their booking.
func TestLinkedShopOrder_LastUnitInManualReviewStaysHeld(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{stock: 1})
	_, other := e.newCart(e.mainTier, 1)
	e.insertOrder("ticket_cart", "manual_review", 1, nil, &other.ID, "mr@example.test")

	tx := e.beginTx()
	_, err := e.upsert(tx, e.checkout, []ShopItem{e.item(1)}, true)
	wantRefusal(t, err, http.StatusConflict, "shop.out_of_stock")
	if state, quantity := e.reservation(tx, e.res); state != "active" || quantity != 2 {
		t.Fatalf("ticket booking = %s x%d, want active x2", state, quantity)
	}
}
