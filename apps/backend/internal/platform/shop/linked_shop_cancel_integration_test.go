//go:build integration && stage2_2

package shop

import (
	"context"
	"net/http"
	"testing"
)

// Spec 71 section 6.5: the goods of a ticket cart are released only together
// with the tickets' checkout. The organization's shop cancel refuses a linked
// order with 409 shop.order_linked_to_tickets and writes nothing.
func TestLinkedShopCancel_RefusesTicketCartOrder(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	ctx := context.Background()

	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	order, err := UpsertLinkedShopOrderTx(ctx, tx, e.checkout, e.session, []LinkedItem{e.item(2)}, true)
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("UpsertLinkedShopOrderTx: %v", err)
	}
	if order == nil {
		_ = tx.Rollback(ctx)
		t.Fatal("UpsertLinkedShopOrderTx created no order")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	heldBefore := e.held(e.pool)
	reserveN, reserveD := e.moves(e.pool, order.ID, MoveReserve)
	releaseN, releaseD := e.moves(e.pool, order.ID, MoveRelease)
	if heldBefore != 2 || reserveN == 0 {
		t.Fatalf("before cancel: held = %d, reserve moves = %d; want 2 held and a reserve row", heldBefore, reserveN)
	}

	svc := New(e.pool, nil)
	_, err = svc.Cancel(ctx, e.org, order.ID)
	shopErr, ok := AsError(err)
	if !ok || shopErr.Status != http.StatusConflict || shopErr.Code != "shop.order_linked_to_tickets" {
		t.Fatalf("Cancel error = %v, want 409 shop.order_linked_to_tickets", err)
	}

	o, found := e.orderIn(e.pool, e.checkout.ID)
	if !found || o.ID != order.ID || o.Status != StatusPendingPayment {
		t.Errorf("order after refused cancel: found=%v status=%s, want pending_payment", found, o.Status)
	}
	if n := e.held(e.pool); n != heldBefore {
		t.Errorf("held = %d after refused cancel, want %d", n, heldBefore)
	}
	if n, d := e.moves(e.pool, order.ID, MoveReserve); n != reserveN || d != reserveD {
		t.Errorf("reserve moves = %d/%d, want %d/%d", n, d, reserveN, reserveD)
	}
	if n, d := e.moves(e.pool, order.ID, MoveRelease); n != releaseN || d != releaseD {
		t.Errorf("release moves = %d/%d, want %d/%d", n, d, releaseN, releaseD)
	}
	cs, err := e.q.GetCheckoutSessionByID(ctx, e.checkout.ID)
	if err != nil {
		t.Fatalf("GetCheckoutSessionByID: %v", err)
	}
	if cs.State != e.checkout.State {
		t.Errorf("checkout state = %s, want %s", cs.State, e.checkout.State)
	}
	if state, qty := e.reservation(e.pool, e.res); state != "active" || qty != 2 {
		t.Errorf("reservation = %s/%d, want active/2", state, qty)
	}
}

// An ordinary pending shop order still cancels and its hold is released.
func TestLinkedShopCancel_PlainShopOrderStillCancels(t *testing.T) {
	e := newLinkedShopEnv(t, linkedShopOpts{})
	ctx := context.Background()
	id := e.insertOrder("shop", StatusPendingPayment, 1, nil, nil, "plain@example.test")

	svc := New(e.pool, nil)
	v, err := svc.Cancel(ctx, e.org, id)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if v.Status != StatusCancelled {
		t.Errorf("status = %s, want cancelled", v.Status)
	}
	if n, _ := e.moves(e.pool, id, MoveRelease); n == 0 {
		t.Error("no release move journaled for the cancelled order")
	}
	if n := e.held(e.pool); n != 0 {
		t.Errorf("held = %d after cancel, want 0", n)
	}
}
