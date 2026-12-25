//go:build integration

package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/mytickets"
)

func TestMyTicketsTopUpOwnershipAvailabilityAndPayment(t *testing.T) {
	pool := integrationPool(t)
	ctx := t.Context()
	f := newAllPayFixture(t, ctx, pool, "ticket-topup")
	t.Cleanup(f.cleanup)
	defer requireConfigRecorded(t, pool, f.orgID)
	variant := installCheckoutShopFixture(t, pool, f.hostedOrgFixture)
	stub := newStubAllPayServer(t, f)
	srv := allpayServer(t, pool, stub)
	q := gen.New(pool)

	code, raw := f.startCheckoutWithLocale(t, srv, hostedTicketsBaseURL+"/my-tickets", "he")
	var start hostedStartResponse
	if err := json.Unmarshal(raw, &start); err != nil || code != http.StatusCreated {
		t.Fatalf("ticket checkout = %d %s", code, raw)
	}
	csID := uuid.MustParse(start.CheckoutSession.ID)
	cs, err := q.GetCheckoutSessionByID(ctx, csID)
	if err != nil || cs.Total == nil {
		t.Fatalf("ticket checkout: %v", err)
	}
	stub.markPaid(t, csID.String())
	if code, raw := postAllPayWebhook(t, srv, f.configWebhookPath(), f.webhook(t, csID.String(), 1, *cs.Total, f.apiKey)); code != http.StatusOK {
		t.Fatalf("ticket payment = %d %s", code, raw)
	}
	order, err := q.GetOrderByCheckoutSession(ctx, csID)
	if err != nil || order.Status != "paid" {
		t.Fatalf("ticket order status = %q, err = %v", order.Status, err)
	}
	// The payment only queues the issue job; a top-up needs an issued entry ticket.
	cs, err = q.GetCheckoutSessionByID(ctx, csID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ticketsHandler().IssueTicketsForCheckout(ctx, cs); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			"UPDATE order_items SET ticket_id = NULL WHERE ticket_id IN (SELECT id FROM tickets WHERE checkout_session_id = $1)",
			"DELETE FROM barcodes WHERE ticket_id IN (SELECT id FROM tickets WHERE checkout_session_id = $1)",
			"DELETE FROM tickets WHERE checkout_session_id = $1",
		} {
			if _, err := pool.Exec(context.Background(), sql, csID); err != nil {
				t.Error(err)
			}
		}
	})
	session := func(email string) string {
		t.Helper()
		token, err := mytickets.NewToken()
		if err != nil {
			t.Fatal(err)
		}
		shopCartExec(t, pool, `INSERT INTO my_tickets_sessions (org_id, email_normalized, token_hash, expires_at)
			VALUES ($1, $2, $3, now() + interval '1 hour')`, f.orgID, email, mytickets.HashToken(token))
		return token
	}
	owner, other := session(f.buyerMail), session("other-"+uuid.NewString()+"@arena-integration.test")
	orders := "/v1/public/my-tickets/orders"
	path := orders + "/" + order.ID.String() + "/shop-topup"
	payload, err := json.Marshal(map[string]any{
		"items":         []map[string]any{{"variant_id": variant, "qty": 1}},
		"age_confirmed": true, "expected_subtotal_minor": 700, "return_url": hostedTicketsBaseURL + "/my-tickets",
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path, token string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		return rec
	}
	w := call(http.MethodGet, path, "", nil)
	requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusUnauthorized, "my_tickets.session_invalid")
	w = call(http.MethodGet, path, other, nil)
	requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusNotFound, "shop.order_not_found")
	w = call(http.MethodPost, path, other, payload)
	requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusNotFound, "shop.order_not_found")

	for _, check := range []struct {
		name, change, restore string
		id                    uuid.UUID
	}{
		{"unpaid", "UPDATE orders SET status = 'pending_payment' WHERE id = $1", "UPDATE orders SET status = 'paid' WHERE id = $1", order.ID},
		{"refunded", "UPDATE orders SET status = 'refunded' WHERE id = $1", "UPDATE orders SET status = 'paid' WHERE id = $1", order.ID},
		{"cancelled session", "UPDATE sessions SET status = 'cancelled' WHERE id = $1", "UPDATE sessions SET status = 'scheduled' WHERE id = $1", f.sessionID},
		{"cutoff passed", "UPDATE event_shop_offers SET cutoff_minutes = 43200 WHERE event_id = $1", "UPDATE event_shop_offers SET cutoff_minutes = 1440 WHERE event_id = $1", f.eventID},
		{"ticket sales closed", "UPDATE ticket_tiers SET is_open = false WHERE id = $1", "UPDATE ticket_tiers SET is_open = true WHERE id = $1", f.tierID},
		{"out of stock", "UPDATE shop_variants SET stock = 0 WHERE id = $1", "UPDATE shop_variants SET stock = 4 WHERE id = $1", variant},
		{"inactive product", "UPDATE shop_products SET status = 'draft' WHERE org_id = $1", "UPDATE shop_products SET status = 'active' WHERE org_id = $1", f.orgID},
	} {
		t.Run(check.name, func(t *testing.T) {
			shopCartExec(t, pool, check.change, check.id)
			defer shopCartExec(t, pool, check.restore, check.id)
			w := call(http.MethodGet, path, owner, nil)
			requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusUnprocessableEntity, "shop.topup_unavailable")
			if check.name == "cancelled session" {
				w = call(http.MethodPost, path, owner, payload)
				requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusUnprocessableEntity, "shop.topup_unavailable")
			}
		})
	}
	// A partial refund leaves this purchase path open while an entry ticket remains.
	shopCartExec(t, pool, "UPDATE orders SET status = 'partially_refunded' WHERE id = $1", order.ID)
	w = call(http.MethodGet, orders, owner, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"shop_topup_available":true`) {
		t.Fatalf("orders = %d %s", w.Code, w.Body.String())
	}
	w = call(http.MethodGet, path, owner, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), variant.String()) {
		t.Fatalf("catalog = %d %s", w.Code, w.Body.String())
	}

	// AllPay left in test mode on a live configuration refuses for good: the
	// goods go back at once, the next order is not "already pending", and the
	// page AllPay made is closed.
	shopCartExec(t, pool, "UPDATE payment_provider_configs SET mode = 'live' WHERE id = $1", f.configID)
	stub.set(func(s *stubAllPayServer) { s.testMode = "1" })
	w = call(http.MethodPost, path, owner, payload)
	requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "checkout.payment_start_failed")
	var refusedRef, refusedStatus string
	if err := pool.QueryRow(ctx, `SELECT s.id::text, s.status FROM shop_orders s JOIN payment_intents pi ON pi.id = s.payment_intent_id
		WHERE s.org_id = $1 AND s.origin = 'ticket_topup' AND pi.hosted_checkout_url IS NULL`, f.orgID).Scan(&refusedRef, &refusedStatus); err != nil || refusedStatus != "expired" {
		t.Fatalf("refused top-up = %s, %v; want it expired", refusedStatus, err)
	}
	assertLinkedAvailable(t, q, f, variant, 4)
	wantRefusedLinkClosed(t, pool, f.orgID, stub, refusedRef)
	shopCartExec(t, pool, "UPDATE payment_provider_configs SET mode = 'test' WHERE id = $1", f.configID)
	stub.set(func(s *stubAllPayServer) { s.testMode = "" })

	// Both calls use the same paid ticket order. Only one may reserve stock.
	replies := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { replies <- call(http.MethodPost, path, owner, payload) }()
	}
	var created struct {
		Token      string `json:"order_token"`
		PaymentURL string `json:"payment_url"`
	}
	var accepted, refused int
	for range 2 {
		w := <-replies
		switch w.Code {
		case http.StatusCreated:
			accepted++
			if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.Token == "" ||
				!strings.HasPrefix(created.PaymentURL, "https://allpay.test/") {
				t.Fatalf("top-up checkout = %s", w.Body.String())
			}
		case http.StatusConflict:
			refused++
			requireShopCartError(t, w.Code, w.Body.Bytes(), http.StatusConflict, "shop.topup_pending")
		default:
			t.Fatalf("top-up checkout = %d %s", w.Code, w.Body.String())
		}
	}
	if accepted != 1 || refused != 1 {
		t.Fatalf("top-up checkouts: %d accepted, %d refused", accepted, refused)
	}
	productOrder, err := q.GetShopOrderByToken(ctx, created.Token)
	if err != nil {
		t.Fatal(err)
	}
	if productOrder.Origin != "ticket_topup" || productOrder.TicketOrderID == nil || *productOrder.TicketOrderID != order.ID ||
		productOrder.PickupSessionID == nil || *productOrder.PickupSessionID != f.sessionID || productOrder.CheckoutSessionID != nil ||
		productOrder.DeliveryKind != "pickup" || productOrder.ShippingFee != 0 || productOrder.Total != 700 ||
		productOrder.BuyerEmail != f.buyerMail || productOrder.BuyerLocale == nil || *productOrder.BuyerLocale != "he" ||
		productOrder.PaymentIntentID == nil {
		t.Fatalf("wrong top-up linkage, buyer, delivery or amount")
	}
	pi, err := q.GetPaymentIntentByProviderID(ctx, productOrder.ID.String())
	if err != nil || pi.ID != *productOrder.PaymentIntentID || pi.CheckoutSessionID != nil || pi.Provider != "allpay" || pi.Amount != 700 {
		t.Fatalf("wrong shop payment linkage: %v", err)
	}
	stub.markPaid(t, productOrder.ID.String())
	code, raw = postAllPayWebhook(t, srv, f.configWebhookPath(), f.webhook(t, productOrder.ID.String(), 1, 700, f.apiKey))
	if code != http.StatusOK {
		t.Fatalf("product payment = %d %s", code, raw)
	}
	paid, err := q.GetShopOrderByToken(ctx, created.Token)
	if err != nil || paid.Status != "paid" {
		t.Fatalf("product order status = %q, err = %v", paid.Status, err)
	}
	// The buyer sees the paid product with the tickets; another address does not.
	w = call(http.MethodGet, orders, owner, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"goods":[{"status":"paid","total":700`) ||
		strings.Contains(w.Body.String(), "Default Title") {
		t.Fatalf("orders with goods = %d %s", w.Code, w.Body.String())
	}
	if w = call(http.MethodGet, orders, other, nil); strings.Contains(w.Body.String(), `"goods"`) {
		t.Fatalf("foreign goods = %s", w.Body.String())
	}
	ticketOrder, err := q.GetOrderByCheckoutSession(ctx, csID)
	if err != nil || ticketOrder.Status != "partially_refunded" || ticketOrder.Total != order.Total {
		t.Fatalf("ticket order changed: status = %q, err = %v", ticketOrder.Status, err)
	}
}
