//go:build integration

package shop

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

func TestLinkedFulfillPaid(t *testing.T) {
	f := newLinkedFulfillFixture(t, 3)
	orderID := f.order(linkedOrderOrigin, StatusPendingPayment)
	first := f.intent("created", true, 2000)
	second := f.intent("created", true, 2000)
	for _, id := range []uuid.UUID{first, second} {
		if err := BindLinkedPaymentIntentTx(f.ctx, f.tx, id); err != nil {
			t.Fatal(err)
		}
		f.checkOrder(orderID, StatusPendingPayment, "", &id, false)
	}

	if err := ParkLinkedTx(f.ctx, f.tx, f.checkout, "paid_amount_mismatch"); err != nil {
		t.Fatal(err)
	}
	f.checkOrder(orderID, StatusManualReview, ReviewPaymentUnconfirmed, &second, false)
	f.succeed(first)
	f.fulfill(first)
	f.succeed(second)
	f.fulfill(second)
	f.checkOrder(orderID, StatusPaid, "", &first, true)
	f.checkStock(1)
	f.checkCount(1, `SELECT count(*) FROM shop_stock_moves WHERE order_id = $1 AND reason = 'sale' AND delta = -2`, orderID)
	f.checkCount(1, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = $2`, orderID.String(), EventOrderPaid)
	f.checkCount(1, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = $2 AND payload->>'origin' = 'ticket_cart'`,
		orderID.String(), EventOrderPaid)
	f.checkJob(orderID, JobTypeOrderEmail, 0)
	f.checkJob(orderID, JobTypeLinkedStockReview, 0)
}

type reviewDB struct{ pgx.Tx }

func (db reviewDB) BeginTx(ctx context.Context, _ pgx.TxOptions) (pgx.Tx, error) {
	return db.Begin(ctx)
}

func TestLinkedShortageDecisions(t *testing.T) {
	f := newLinkedFulfillFixture(t, 1)
	id := f.order(linkedOrderOrigin, StatusPendingPayment)
	f.fulfill(f.intent("succeeded", true, 2000))
	svc := New(reviewDB{f.tx}, nil)
	in := ResolveInput{OrderID: id, OrgID: uuid.New(), Action: ResolveRefundAndCancel, IdempotencyKey: "first"}
	if _, err := svc.Resolve(f.ctx, in); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("other org: %v", err)
	}
	in.OrgID = f.org
	in.Action = ResolveFulfil
	if _, err := svc.Resolve(f.ctx, in); err == nil {
		t.Fatal("fulfilled before restock")
	}
	in.Action = ResolveRefundAndCancel
	first, err := svc.Resolve(f.ctx, in)
	if err != nil || first.Replayed || first.Refund == nil || first.Refund.Amount != 2000 {
		t.Fatalf("first refund: %+v %v", first.Refund, err)
	}
	in.IdempotencyKey = "second"
	in.RequestedBy = "second admin"
	second, err := svc.Resolve(f.ctx, in)
	if err != nil || !second.Replayed || second.Refund == nil || second.Refund.ID != first.Refund.ID {
		t.Fatalf("second refund: %+v %v", second.Refund, err)
	}
	f.checkCount(1, `SELECT count(*) FROM refunds WHERE shop_order_id=$1 AND idempotency_key=$2 AND amount=2000`, id, "shortage:"+id.String())
	f.exec(`UPDATE refunds SET state='failed' WHERE id=$1`, first.Refund.ID)
	retry, err := svc.Resolve(f.ctx, in)
	if err != nil || retry.Replayed || retry.Refund == nil || retry.Refund.ID == first.Refund.ID {
		t.Fatalf("new attempt: %+v %v", retry, err)
	}
	first = retry
	second, err = svc.Resolve(f.ctx, in)
	if err != nil || !second.Replayed || second.Refund == nil || second.Refund.ID != first.Refund.ID {
		t.Fatalf("replayed attempt: %+v %v", second, err)
	}
	f.exec(`UPDATE refunds SET state='succeeded', succeeded_at=now() WHERE id=$1`, first.Refund.ID)
	for range 2 {
		result, err := svc.Resolve(f.ctx, in)
		if err != nil || !result.Replayed || result.Order.Status != StatusRefunded || result.Refund == nil || result.Refund.ID != first.Refund.ID {
			t.Fatalf("settled refund: %+v %v", result.Refund, err)
		}
	}
	f.checkCount(1, `SELECT count(*) FROM worker_jobs WHERE job_type=$1 AND payload->>'kind'=$2
		AND payload->>'refund_id'=$3 AND payload->>'order_id'=$4`, JobTypeOrderEmail, EmailRefunded, first.Refund.ID.String(), id.String())
}

func TestLinkedShortageRestocked(t *testing.T) {
	f := newLinkedFulfillFixture(t, 1)
	id := f.order(linkedOrderOrigin, StatusPendingPayment)
	pi := f.intent("succeeded", true, 2000)
	f.fulfill(pi)
	f.exec(`UPDATE shop_variants SET stock=3 WHERE id=$1`, f.variant)
	svc := New(reviewDB{f.tx}, nil)
	in := ResolveInput{OrderID: id, OrgID: f.org, Action: ResolveFulfil, IdempotencyKey: "restock"}
	if _, err := svc.Resolve(f.ctx, in); err != nil {
		t.Fatal(err)
	}
	f.checkOrder(id, StatusPaid, "", &pi, true)
	f.checkStock(1)
	in.Action = ResolveRefundAndCancel
	if _, err := svc.Resolve(f.ctx, in); err == nil {
		t.Fatal("refunded after fulfil")
	}
	f.checkCount(0, `SELECT count(*) FROM refunds WHERE shop_order_id=$1`, id)
}

func TestLinkedFulfillStockReview(t *testing.T) {
	f := newLinkedFulfillFixture(t, 1)
	orderID := f.order(linkedOrderOrigin, StatusPendingPayment)
	intent := f.intent("succeeded", true, 2000)
	f.fulfill(intent)
	f.fulfill(intent)
	f.checkOrder(orderID, StatusManualReview, ReviewLatePaymentNoStock, &intent, true)
	f.checkStock(1)
	f.checkCount(0, `SELECT count(*) FROM shop_stock_moves WHERE order_id = $1 AND reason IN ('sale', 'release')`, orderID)
	f.checkCount(0, `SELECT count(*) FROM refunds WHERE shop_order_id = $1`, orderID)
	f.checkCount(0, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1`, orderID.String())
	f.checkJob(orderID, JobTypeOrderEmail, 0)
	f.checkJob(orderID, JobTypeLinkedStockReview, 1)
	f.checkCount(1, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'order_id' = $2
		AND payload->>'org_id' = $3 AND payload->>'reason' = $4
		AND payload->'short_items' = jsonb_build_array(jsonb_build_object('variant_id', $5::text, 'ordered', 2, 'available', 1))`,
		JobTypeLinkedStockReview, orderID.String(), f.org.String(), ReviewLatePaymentNoStock, f.variant.String())
}

func TestLinkedFulfillClosed(t *testing.T) {
	for _, status := range []string{StatusExpired, StatusCancelled} {
		t.Run(status, func(t *testing.T) {
			f := newLinkedFulfillFixture(t, 3)
			orderID := f.order(linkedOrderOrigin, status)
			intent := f.intent("succeeded", true, 2000)
			err := f.svc.FulfillLinkedOrderTx(f.ctx, f.tx, intent, LinkedTicketsCompleted, nil)
			if !errors.Is(err, ErrLinkedOrderClosed) {
				t.Fatalf("fulfill closed order: %v", err)
			}
			f.checkOrder(orderID, status, "", nil, false)
			f.checkStock(3)
			f.checkCount(0, `SELECT count(*) FROM shop_stock_moves WHERE order_id = $1`, orderID)
			f.checkCount(0, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1`, orderID.String())
			f.checkJob(orderID, JobTypeLinkedStockReview, 0)
		})
	}
}

func TestLinkedFulfillPark(t *testing.T) {
	f := newLinkedFulfillFixture(t, 5)
	pending := f.order(linkedOrderOrigin, StatusPendingPayment)
	f.session = f.pickupSession()
	closed := f.order(linkedOrderOrigin, StatusExpired)
	unrelated := f.order("shop", StatusPendingPayment)
	for i := 0; i < 2; i++ {
		if err := ParkLinkedTx(f.ctx, f.tx, f.checkout, "paid_amount_mismatch"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []uuid.UUID{pending, closed} {
		f.checkOrder(id, StatusManualReview, ReviewPaymentUnconfirmed, nil, false)
		f.checkCount(1, `SELECT count(*) FROM shop_orders WHERE id = $1 AND metadata->>'linked_review_reason' = 'paid_amount_mismatch'`, id)
	}
	f.checkOrder(unrelated, StatusPendingPayment, "", nil, false)
	f.checkStock(5)
	f.checkCount(1, `SELECT count(*) FROM shop_stock_moves WHERE order_id = $1 AND reason = 'reserve' AND delta = -2`, closed)
	var held int
	f.scan(`SELECT `+gen.ShopHeldSQL+` FROM shop_variants v WHERE v.id = $1`, []any{f.variant}, &held)
	if held != 4 {
		t.Fatalf("held = %d, want 4", held)
	}
}

func TestLinkedFulfillMultiplePickupOrders(t *testing.T) {
	f := newLinkedFulfillFixture(t, 5)
	first := f.order(linkedOrderOrigin, StatusPendingPayment)
	f.session = f.pickupSession()
	second := f.order(linkedOrderOrigin, StatusPendingPayment)
	intent := f.intent("created", true, 4000)
	if err := BindLinkedPaymentIntentTx(f.ctx, f.tx, intent); !errors.Is(err, ErrLinkedPaymentMultipleOrders) {
		t.Fatalf("bind multi-order payment: %v", err)
	}
	f.succeed(intent)
	if err := f.svc.FulfillLinkedOrderTx(f.ctx, f.tx, intent, LinkedTicketsCompleted, nil); !errors.Is(err, ErrLinkedPaymentMultipleOrders) {
		t.Fatalf("fulfill multi-order payment: %v", err)
	}
	for _, id := range []uuid.UUID{first, second} {
		f.checkOrder(id, StatusPendingPayment, "", nil, false)
	}
	f.checkStock(5)
}

func TestLinkedFulfillIgnoresRemovedPickup(t *testing.T) {
	f := newLinkedFulfillFixture(t, 3)
	orderID := f.order(linkedOrderOrigin, StatusPendingPayment)
	f.session = f.pickupSession()
	removed := f.order(linkedOrderOrigin, StatusCancelled)
	f.exec(`DELETE FROM shop_order_items WHERE order_id = $1`, removed)
	f.exec(`UPDATE shop_orders SET subtotal = 0, total = 0 WHERE id = $1`, removed)

	intent := f.intent("succeeded", true, 2000)
	f.fulfill(intent)
	f.checkOrder(orderID, StatusPaid, "", &intent, true)
	f.checkOrder(removed, StatusCancelled, "", nil, false)
	f.checkStock(1)
}

func TestLinkedFulfillStandaloneAndTopup(t *testing.T) {
	for _, origin := range []string{"shop", "ticket_topup"} {
		t.Run(origin, func(t *testing.T) {
			f := newLinkedFulfillFixture(t, 3)
			orderID := f.order(origin, StatusExpired)
			intent := f.intent("succeeded", false, 0)
			if err := f.q.SetShopOrderPayment(f.ctx, orderID, intent, "allpay"); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				handled, err := f.svc.FulfillPaidOrderTx(f.ctx, f.tx, intent, nil)
				if err != nil || !handled {
					t.Fatalf("fulfill %s: handled=%t, err=%v", origin, handled, err)
				}
			}
			f.checkOrder(orderID, StatusPaid, "", &intent, true)
			f.checkStock(1)
			f.checkCount(1, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = $2 AND NOT (payload ? 'origin')`,
				orderID.String(), EventOrderPaid)
			f.checkJob(orderID, JobTypeOrderEmail, 1)
		})
	}
}

type linkedFulfillFixture struct {
	t   *testing.T
	ctx context.Context
	tx  pgx.Tx
	q   *gen.Queries
	svc *Service

	org, channel, venue, event, session, checkout, reservation, variant uuid.UUID
}

func newLinkedFulfillFixture(t *testing.T, stock int) *linkedFulfillFixture {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Fatal("DATABASE_URL is required for this integration test")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	f := &linkedFulfillFixture{
		t: t, ctx: ctx, tx: tx, q: gen.New(tx), svc: New(pool, nil),
		channel: uuid.New(), venue: uuid.New(), event: uuid.New(),
		checkout: uuid.New(), reservation: uuid.New(), variant: uuid.New(),
	}
	suffix := uuid.NewString()
	org, err := f.q.InsertOrganization(ctx, "Linked products", "linked-"+suffix, "IL", "en", 1200)
	if err != nil {
		t.Fatal(err)
	}
	f.org = org.ID
	f.exec(`INSERT INTO sales_channels (id, org_id, name, provider, payment_mode, provider_account_id)
		VALUES ($1, $2, 'Linked products', 'allpay', 'direct_merchant', 'acct_test')`, f.channel, f.org)
	f.exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, 'Hall', 'Asia/Jerusalem')`, f.venue, f.org)
	f.exec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, 'Show', 'published', 'public')`, f.event, f.org)
	f.session = f.pickupSession()
	var tier uuid.UUID
	f.scan(`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency, capacity, is_open)
		VALUES ($1, 'Entry', 'fixed', 9000, 'ILS', 50, true) RETURNING id`, []any{f.session}, &tier)
	f.exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, tier_id, quantity, state, expires_at)
		VALUES ($1, $2, $3, $4, $5, 1, 'active', now() + interval '1 hour')`,
		f.reservation, f.org, f.channel, f.session, tier)
	f.exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state)
		VALUES ($1, $2, $3, $4, 'created')`, f.checkout, f.org, f.channel, f.reservation)
	product := uuid.New()
	f.exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind)
		VALUES ($1, $2, 'test-product', 'Product', 'active', 'physical')`, product, f.org)
	f.exec(`INSERT INTO shop_variants (id, product_id, title, price_minor, stock, track_stock)
		VALUES ($1, $2, 'Product', 1000, $3, true)`, f.variant, product, stock)
	return f
}

func (f *linkedFulfillFixture) pickupSession() uuid.UUID {
	id := uuid.New()
	f.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
		VALUES ($1, $2, $3, now() + interval '3 days', now() + interval '74 hours', 50, 'scheduled', 'ILS', 'override')`,
		id, f.event, f.venue)
	return id
}

func (f *linkedFulfillFixture) order(origin, status string) uuid.UUID {
	id := uuid.New()
	token, err := NewOrderToken()
	if err != nil {
		f.t.Fatal(err)
	}
	delivery := "shipping"
	var checkout, session, ticketOrder *uuid.UUID
	switch origin {
	case linkedOrderOrigin:
		checkout, session, delivery = &f.checkout, &f.session, "pickup"
	case "ticket_topup":
		var id uuid.UUID
		f.scan(`INSERT INTO orders (org_id, channel_id, event_id, session_id, checkout_session_id,
			reservation_id, source, status, currency)
			VALUES ($1, $2, $3, $4, $5, $6, 'public_feed', 'paid', 'ILS') RETURNING id`,
			[]any{f.org, f.channel, f.event, f.session, f.checkout, f.reservation}, &id)
		ticketOrder, session, delivery = &id, &f.session, "pickup"
	}
	f.exec(`INSERT INTO shop_orders (id, org_id, order_token, status, buyer_email, origin, delivery_kind,
		checkout_session_id, pickup_session_id, ticket_order_id, currency, subtotal, total)
		VALUES ($1, $2, $3, $4, 'buyer@example.test', $5, $6, $7, $8, $9, 'ILS', 2000, 2000)`,
		id, f.org, token, status, origin, delivery, checkout, session, ticketOrder)
	f.exec(`INSERT INTO shop_order_items (order_id, variant_id, product_title, variant_title, qty, unit_price_minor, total_minor, ordinal)
		VALUES ($1, $2, 'Product', 'Product', 2, 1000, 2000, 1)`, id, f.variant)
	return id
}

func (f *linkedFulfillFixture) intent(state string, linked bool, shopAmount int64) uuid.UUID {
	var checkout *uuid.UUID
	amount := int64(2000)
	if linked {
		checkout, amount = &f.checkout, 9000+shopAmount
	}
	id := uuid.New()
	f.exec(`INSERT INTO payment_intents (id, org_id, checkout_session_id, provider, amount, shop_amount, currency, state)
		VALUES ($1, $2, $3, 'allpay', $4, $5, 'ILS', $6)`, id, f.org, checkout, amount, shopAmount, state)
	return id
}

func (f *linkedFulfillFixture) succeed(id uuid.UUID) {
	f.exec(`UPDATE payment_intents SET state = 'succeeded', succeeded_at = now() WHERE id = $1`, id)
}

func (f *linkedFulfillFixture) fulfill(id uuid.UUID) {
	f.t.Helper()
	if err := f.svc.FulfillLinkedOrderTx(f.ctx, f.tx, id, LinkedTicketsCompleted, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *linkedFulfillFixture) checkOrder(id uuid.UUID, status, reason string, intent *uuid.UUID, paid bool) {
	f.t.Helper()
	var gotStatus, gotReason string
	var gotIntent *uuid.UUID
	var gotPaid bool
	f.scan(`SELECT status, COALESCE(review_reason, ''), payment_intent_id, paid_at IS NOT NULL FROM shop_orders WHERE id = $1`,
		[]any{id}, &gotStatus, &gotReason, &gotIntent, &gotPaid)
	matchIntent := gotIntent == nil && intent == nil || gotIntent != nil && intent != nil && *gotIntent == *intent
	if gotStatus != status || gotReason != reason || gotPaid != paid || !matchIntent {
		f.t.Fatalf("order = %s/%s/%v, bound intent matches: %t; want %s/%s/%v", gotStatus, gotReason, gotPaid, matchIntent, status, reason, paid)
	}
}

func (f *linkedFulfillFixture) checkStock(want int) {
	f.t.Helper()
	var got int
	f.scan(`SELECT stock FROM shop_variants WHERE id = $1`, []any{f.variant}, &got)
	if got != want {
		f.t.Fatalf("stock = %d, want %d", got, want)
	}
}

func (f *linkedFulfillFixture) checkJob(id uuid.UUID, jobType string, want int) {
	f.t.Helper()
	f.checkCount(want, `SELECT count(*) FROM worker_jobs WHERE job_type = $1 AND payload->>'order_id' = $2`, jobType, id.String())
}

func (f *linkedFulfillFixture) checkCount(want int, sql string, args ...any) {
	f.t.Helper()
	var got int
	f.scan(sql, args, &got)
	if got != want {
		f.t.Fatalf("%s returned %d, want %d", strings.TrimSpace(sql), got, want)
	}
}

func (f *linkedFulfillFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.tx.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *linkedFulfillFixture) scan(sql string, args []any, dest ...any) {
	f.t.Helper()
	if err := f.tx.QueryRow(f.ctx, sql, args...).Scan(dest...); err != nil {
		f.t.Fatal(err)
	}
}
