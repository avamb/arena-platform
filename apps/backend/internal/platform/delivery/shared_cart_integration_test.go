//go:build integration

package delivery

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/cartreminder"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func TestSharedCartLetters(t *testing.T) {
	ctx := context.Background()
	tx, err := presentationPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	exec := func(sql string, args ...any) {
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Shadow just the read models used by the letters, keeping real column types.
	for _, table := range []string{"orders", "checkout_sessions", "payment_intents", "refunds", "tickets", "shop_orders"} {
		name := pgx.Identifier{table}.Sanitize()
		exec("CREATE TEMP TABLE " + name + " ON COMMIT DROP AS SELECT * FROM " + name + " WITH NO DATA")
	}
	order, checkout, intent, goods := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO checkout_sessions (id,total,currency) VALUES ($1,1000,'EUR')`, checkout)
	exec(`INSERT INTO orders (id,org_id,session_id,checkout_session_id,system_id,status,created_at,total,currency)
	      VALUES ($1,$2,$3,$4,42,'pending_payment',now(),1000,'EUR')`, order, uuid.New(), uuid.New(), checkout)
	exec(`INSERT INTO payment_intents (id,checkout_session_id,amount,shop_amount,state,hosted_checkout_url,created_at)
	      VALUES ($1,$2,41000,40000,'created','https://pay.example/cart',now()),
	             ($3,$2,1000,0,'failed','https://pay.example/old',now()+interval '1 minute')`, intent, checkout, uuid.New())
	reminder, err := cartreminder.LoadOrder(ctx, tx, order)
	if err != nil || reminder.Total != 41000 || reminder.PaymentURL != "https://pay.example/cart" {
		t.Fatalf("reminder total %d URL %q: %v", reminder.Total, reminder.PaymentURL, err)
	}

	ticket := uuid.New()
	exec(`UPDATE orders SET status='paid' WHERE id=$1`, order)
	exec(`INSERT INTO tickets (id,checkout_session_id) VALUES ($1,$2)`, ticket, checkout)
	exec(`INSERT INTO shop_orders (id,checkout_session_id,origin,status,paid_at,total)
	      VALUES ($1,$2,'ticket_cart','manual_review',now(),40000)`, goods, checkout)
	s, err := gen.New(tx).GetDeliveryPaymentSummaryByTicketID(ctx, ticket)
	if err != nil || !s.HasPaidGoods || buildPaymentData(s, "UTC", 1) == nil {
		t.Fatalf("payment summary %+v: %v", s, err)
	}
	if addGoodsToPayment(buildPaymentData(s, "UTC", 1), s, nil) != nil {
		t.Fatal("ticket-only total shown during stock review")
	}

	o := gen.ShopOrderRow{ID: goods, Origin: "ticket_cart", PaymentIntentID: &intent}
	item, other := uuid.New(), uuid.New()
	exec(`INSERT INTO refunds (id,payment_intent_id,shop_order_id,state,origin,amount,updated_at)
	      VALUES ($1,$2,NULL,'succeeded','platform',1000,now()-interval '1 minute'),
	             ($3,$2,$4,'succeeded','platform',39000,now())`, other, intent, item, goods)
	h := shopEmail{opts: ShopEmailOptions{DB: tx}}
	r, err := h.loadRefund(ctx, o, item)
	if err != nil || r == nil || r.Running != 39000 || r.Amount != 39000 {
		t.Fatalf("partial goods refund %+v: %v", r, err)
	}
	if got, err := h.loadRefund(ctx, o, other); err != nil || got != nil {
		t.Fatalf("ticket refund %+v: %v", got, err)
	}
	exec(`UPDATE refunds SET updated_at=now()+interval '1 minute' WHERE id=$1`, other)
	if id, err := shop.LatestSucceededRefundID(ctx, tx, o); err != nil || id != item {
		t.Fatalf("latest goods refund %v: %v", id, err)
	}
}
