//go:build integration

package hcheckout_test

import (
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/hcheckout"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

func TestDecideLinkedPurchaseTx(t *testing.T) {
	ctx := t.Context()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	h := new(hcheckout.Handler).WithShopPayments(shop.New(pool, nil))
	type snapshot struct {
		payment, checkout, hold, tickets, goods          string
		stock, held, sales, releases, events, byOperator int
	}
	review := snapshot{"manual_review", "manual_review", "active", "manual_review", "manual_review", 2, 1, 0, 0, 0, 0}
	paid := snapshot{"succeeded", "completed", "active", "paid", "paid", 1, 0, 1, 0, 1, 1}
	cancelled := snapshot{"failed", "abandoned", "cancelled", "cancelled", "cancelled", 2, 0, 0, 1, 1, 1}
	for _, tc := range []struct {
		name, outcome        string
		replay, otherPayment bool
		want                 snapshot
	}{
		{"success", "succeeded", false, false, paid},
		{"failure", "failed", false, false, cancelled},
		{"repeat_success", "succeeded", true, false, paid},
		{"repeat_failure", "failed", true, false, cancelled},
		{"open_payment_rollback", "failed", false, true, review},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldFixture(t, ctx, pool, "general_admission", 10, 0)
			defer f.cleanup()
			res := f.newGACart(ctx, gen.New(pool), 1)
			// Keep jobs and outbox records private to the test. Each decision runs
			// in a savepoint so its rollback can be inspected before fixture cleanup.
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := tx.Exec(ctx, sql, args...); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}
			cs, pi, operator := uuid.New(), uuid.New(), uuid.New()
			product, variant, goods := uuid.New(), uuid.New(), uuid.New()
			exec(`UPDATE reservations SET state='active' WHERE id=$1`, res)
			exec(`INSERT INTO checkout_sessions(id,org_id,channel_id,reservation_id,state,subtotal,discount,platform_fee,provider_fee,tax,total,currency)
 VALUES($1,$2,$3,$4,'manual_review',1000,0,0,0,0,1000,'EUR')`, cs, f.orgID, f.channelID, res)
			exec(`INSERT INTO orders(org_id,channel_id,event_id,session_id,checkout_session_id,reservation_id,source,status,currency,subtotal,discount,charge,total)
 VALUES($1,$2,$3,$4,$5,$6,'public_feed','manual_review','EUR',1000,0,0,1000)`, f.orgID, f.channelID, f.eventID, f.sessionID, cs, res)
			const payment = `INSERT INTO payment_intents(id,org_id,checkout_session_id,provider,provider_payment_id,amount,shop_amount,currency,state)
 VALUES($1,$2,$3,'stripe',$4,1250,250,'EUR',$5)`
			exec(payment, pi, f.orgID, cs, uuid.NewString(), "manual_review")
			if tc.otherPayment {
				exec(payment, uuid.New(), f.orgID, cs, uuid.NewString(), "created")
			}
			exec(`INSERT INTO shop_products(id,org_id,slug,title,status,kind) VALUES($1,$2,'cap','Cap','active','physical')`, product, f.orgID)
			exec(`INSERT INTO shop_variants(id,product_id,title,price_minor,stock,track_stock) VALUES($1,$2,'Blue',250,2,true)`, variant, product)
			orderToken, err := shop.NewOrderToken()
			if err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO shop_orders(id,org_id,order_token,status,review_reason,buyer_email,delivery_kind,currency,subtotal,total,expires_at,origin,checkout_session_id,pickup_session_id)
 VALUES($1,$2,$3,'manual_review',$4,'buyer@example.test','pickup','EUR',250,250,now()+interval '1 hour','ticket_cart',$5,$6)`, goods, f.orgID, orderToken, shop.ReviewPaymentUnconfirmed, cs, f.sessionID)
			exec(`INSERT INTO shop_order_items(order_id,variant_id,product_title,variant_title,qty,unit_price_minor,total_minor,ordinal)
 VALUES($1,$2,'Cap','Blue',1,250,250,1)`, goods, variant)
			check := func(want snapshot) {
				t.Helper()
				var got snapshot
				err := tx.QueryRow(ctx, `SELECT p.state,c.state,r.state,o.status,s.status,v.stock,`+gen.ShopHeldSQL+`,
 (SELECT count(*) FROM shop_stock_moves WHERE order_id=s.id AND reason='sale'),
 (SELECT count(*) FROM shop_stock_moves WHERE order_id=s.id AND reason='release'),
 (SELECT count(*) FROM payment_intent_events WHERE payment_intent_id=p.id),
 (SELECT count(*) FROM payment_intent_events WHERE payment_intent_id=p.id AND event_type=$2 AND event_payload->>'operator_id'=$3)
 FROM payment_intents p JOIN checkout_sessions c ON c.id=p.checkout_session_id
 JOIN reservations r ON r.id=c.reservation_id JOIN orders o ON o.checkout_session_id=c.id
 JOIN shop_orders s ON s.checkout_session_id=c.id JOIN shop_order_items i ON i.order_id=s.id
 JOIN shop_variants v ON v.id=i.variant_id WHERE p.id=$1`, pi, "operator.linked."+tc.outcome, operator.String()).Scan(
					&got.payment, &got.checkout, &got.hold, &got.tickets, &got.goods, &got.stock, &got.held, &got.sales, &got.releases, &got.events, &got.byOperator)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("got %+v, want %+v", got, want)
				}
			}
			check(review)
			decide := func(replay bool) {
				t.Helper()
				sp, err := tx.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				row, changed, err := h.DecideLinkedPurchaseTx(ctx, sp, pi, tc.outcome, operator)
				if tc.otherPayment {
					if err == nil || err.Error() != "linked purchase cannot be settled in its current state" || changed {
						t.Fatalf("expected conflict, changed=%v err=%v", changed, err)
					}
					// Prove the conflict came after the attempted cancellation.
					var status string
					if err := sp.QueryRow(ctx, `SELECT status FROM shop_orders WHERE id=$1`, goods).Scan(&status); err != nil || status != "pending_payment" {
						t.Fatalf("before rollback: %q, %v", status, err)
					}
					if err := sp.Rollback(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					if err != nil || changed == replay || row.State != tc.outcome {
						t.Fatalf("state=%s changed=%v err=%v", row.State, changed, err)
					}
					if err := sp.Commit(ctx); err != nil {
						t.Fatal(err)
					}
				}
				check(tc.want)
			}
			decide(false)
			if tc.replay {
				decide(true)
			}
		})
	}
}
