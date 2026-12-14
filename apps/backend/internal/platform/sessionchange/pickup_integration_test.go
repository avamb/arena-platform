//go:build integration

package sessionchange

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestPickupCancellationReview(t *testing.T) {
	ctx := t.Context()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL required")
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	sess := Session{ID: uuid.New(), OrgID: uuid.New()}
	_, err = conn.Exec(ctx, `CREATE TEMP TABLE shop_orders AS SELECT gen_random_uuid() AS id, 1::bigint AS number,
		NULL::uuid AS ticket_order_id,NULL::timestamptz AS shipped_at,NULL::text AS fulfillment_step,
		$1::uuid AS org_id,$2::uuid AS pickup_session_id,'pickup'::text AS delivery_kind,
		'manual_review'::text AS status, reason AS review_reason
		FROM (VALUES ('late_payment_no_stock'),('payment_unconfirmed')) AS reasons(reason)`, sess.OrgID, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	for want, cancelled := range []bool{false, true} {
		_, total, waiting, err := pickupOrders(ctx, conn, sess, cancelled)
		if err != nil || total != want || waiting != want {
			t.Fatalf("cancelled=%t total=%d waiting=%d error=%v", cancelled, total, waiting, err)
		}
	}
}
