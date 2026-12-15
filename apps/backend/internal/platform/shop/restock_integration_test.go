//go:build integration

package shop

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// restockEnv is one organization with a shop variant of stock 10 and a paid,
// stock-taking shop order of 2 of it (sale move -2, stock 8), paid by a
// succeeded payment intent of 5000 ILS.
type restockEnv struct {
	t       *testing.T
	pool    *pgxpool.Pool
	svc     *Service
	org     uuid.UUID
	variant uuid.UUID
	payment uuid.UUID
	order   uuid.UUID
}

func newRestockEnv(t *testing.T, status, step string, shipped bool) *restockEnv {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	e := &restockEnv{t: t, pool: pool, svc: New(pool, nil)}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	org, err := gen.New(pool).InsertOrganization(ctx, "Restock "+suffix, "restock-"+suffix, "IL", "en", 1200)
	if err != nil {
		t.Fatalf("InsertOrganization: %v", err)
	}
	e.org = org.ID
	t.Cleanup(e.cleanup)

	product := uuid.New()
	e.exec(`INSERT INTO shop_settings (org_id, currency, country_iso2, enabled) VALUES ($1, 'ILS', 'IL', true)`, e.org)
	e.exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind) VALUES ($1, $2, $3, 'Mug', 'active', 'physical')`,
		product, e.org, "mug-"+suffix)
	if err := pool.QueryRow(ctx, `INSERT INTO shop_variants (product_id, title, price_minor, stock, track_stock)
		VALUES ($1, 'Default Title', 2500, 8, true) RETURNING id`, product).Scan(&e.variant); err != nil {
		t.Fatalf("insert variant: %v", err)
	}
	e.payment, e.order = uuid.New(), uuid.New()
	e.exec(`INSERT INTO payment_intents (id, org_id, provider, amount, currency, state)
		VALUES ($1, $2, 'allpay', 5000, 'ILS', 'succeeded')`, e.payment, e.org)
	token := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:64]
	var stepArg *string
	if step != "" {
		stepArg = &step
	}
	e.exec(`INSERT INTO shop_orders (id, org_id, order_token, status, delivery_kind, currency, subtotal, total,
		                             payment_intent_id, provider, paid_at, shipped_at, fulfillment_step)
		VALUES ($1, $2, $3, $4, 'shipping', 'ILS', 5000, 5000, $5, 'allpay', now(),
		        CASE WHEN $6 THEN now() END, $7)`,
		e.order, e.org, token, status, e.payment, shipped, stepArg)
	e.exec(`INSERT INTO shop_order_items (order_id, variant_id, product_title, variant_title, qty, unit_price_minor, total_minor, ordinal)
		VALUES ($1, $2, 'Mug', 'Default Title', 2, 2500, 5000, 1)`, e.order, e.variant)
	e.exec(`INSERT INTO shop_stock_moves (org_id, variant_id, order_id, delta, reason) VALUES ($1, $2, $3, -2, 'sale')`,
		e.org, e.variant, e.order)
	return e
}

func (e *restockEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("fixture exec %.60q: %v", sql, err)
	}
}

func (e *restockEnv) cleanup() {
	c := context.Background()
	for _, sql := range []string{
		`DELETE FROM worker_jobs WHERE payload->>'order_id' IN (SELECT id::text FROM shop_orders WHERE org_id = $1)`,
		`DELETE FROM outbox_events WHERE aggregate_type = 'shop_order' AND aggregate_id IN (SELECT id::text FROM shop_orders WHERE org_id = $1)`,
		`DELETE FROM refunds WHERE org_id = $1`,
		`DELETE FROM shop_stock_moves WHERE org_id = $1`,
		`DELETE FROM shop_order_items WHERE order_id IN (SELECT id FROM shop_orders WHERE org_id = $1)`,
		`DELETE FROM shop_orders WHERE org_id = $1`,
		`DELETE FROM payment_intents WHERE org_id = $1`,
		`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $1)`,
		`DELETE FROM shop_products WHERE org_id = $1`,
		`DELETE FROM shop_settings WHERE org_id = $1`,
		`DELETE FROM organizations WHERE id = $1`,
	} {
		if _, err := e.pool.Exec(c, sql, e.org); err != nil {
			e.t.Logf("restock cleanup %.50q: %v", sql, err)
		}
	}
}

// refund records a succeeded provider refund of amount on the order's payment.
func (e *restockEnv) refund(amount int64) {
	e.t.Helper()
	e.exec(`INSERT INTO refunds (payment_intent_id, org_id, shop_order_id, amount, currency, reason, state, settlement,
		                         provider, provider_refund_id, origin, succeeded_at, settled_at)
		VALUES ($1, $2, $3, $4, 'ILS', 'restock test', 'succeeded', 'provider', 'allpay', $5, 'provider_dashboard', now(), now())`,
		e.payment, e.org, e.order, amount, uuid.NewString())
}

// project runs the refund engine's projection hook in a transaction of its own.
func (e *restockEnv) project() {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatalf("Begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := e.svc.ProjectPaymentTx(ctx, tx, e.payment); err != nil {
		e.t.Fatalf("ProjectPaymentTx: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		e.t.Fatalf("Commit: %v", err)
	}
}

func (e *restockEnv) state() (status string, stock int, refundMoves int, refundDelta int) {
	e.t.Helper()
	err := e.pool.QueryRow(context.Background(), `
		SELECT o.status, v.stock,
		       (SELECT count(*)::int FROM shop_stock_moves m WHERE m.order_id = o.id AND m.reason = 'refund'),
		       (SELECT COALESCE(sum(delta), 0)::int FROM shop_stock_moves m WHERE m.order_id = o.id AND m.reason = 'refund')
		FROM shop_orders o, shop_variants v WHERE o.id = $1 AND v.id = $2`, e.order, e.variant).
		Scan(&status, &stock, &refundMoves, &refundDelta)
	if err != nil && err != pgx.ErrNoRows {
		e.t.Fatalf("read state: %v", err)
	}
	return
}

func TestRestockIntegration_FullRefundRestocksOncePartialNothing(t *testing.T) {
	e := newRestockEnv(t, StatusPaid, StepWaiting, false)

	e.refund(2000)
	e.project()
	if status, stock, n, _ := e.state(); status != StatusPartiallyRefunded || stock != 8 || n != 0 {
		t.Fatalf("after a partial refund: status %s stock %d refund moves %d, want partially_refunded 8 0", status, stock, n)
	}

	e.refund(3000)
	e.project()
	if status, stock, n, d := e.state(); status != StatusRefunded || stock != 10 || n != 1 || d != 2 {
		t.Fatalf("after the full refund: status %s stock %d refund moves %d (+%d), want refunded 10 1 (+2)", status, stock, n, d)
	}

	// A replayed projection, a SyncRefunds and a direct second restock.
	e.project()
	if _, err := e.svc.SyncRefunds(context.Background(), e.org, e.order); err != nil {
		t.Fatalf("SyncRefunds: %v", err)
	}
	o, err := gen.New(e.pool).GetShopOrder(context.Background(), e.order, e.org)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.restockRefundedTx(context.Background(), gen.New(e.pool), o); err != nil {
		t.Fatalf("second restock: %v", err)
	}
	if _, stock, n, _ := e.state(); stock != 10 || n != 1 {
		t.Fatalf("after replays: stock %d refund moves %d, want 10 1", stock, n)
	}
}

func TestRestockIntegration_HandedOverGoodsStayWithTheBuyer(t *testing.T) {
	e := newRestockEnv(t, StatusShipped, StepHandedOver, true)
	e.refund(5000)
	e.project()
	if status, stock, n, _ := e.state(); status != StatusRefunded || stock != 8 || n != 0 {
		t.Fatalf("refunded shipped order: status %s stock %d refund moves %d, want refunded 8 0", status, stock, n)
	}
}
