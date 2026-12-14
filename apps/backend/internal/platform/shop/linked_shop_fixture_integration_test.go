//go:build integration && stage2_2

package shop

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
)

// Fixture of the stage 2.2 tests (spec 71 sections 6.2, 6.3, 14). It is written
// here because the shop package has no integration tests of its own (the shop
// fixtures live in httpserver, which imports this package, so they cannot be
// reused). Every row is plain SQL over the schema of migrations 0172, 0238 and
// 0239; nothing here calls code of stage 2.2.

// linkedShopVersionSeen is the lines_version the tests hand to
// ReplaceLinkedShopItemsTx. Spec 71 section 6.1 only says it is "the version
// the client saw"; stage 2.2 decides where it is stored, so a test that cares
// about its meaning is not written here.
const linkedShopVersionSeen = 0

func linkedShopPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Fatal("DATABASE_URL is required for this integration test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("pool.Ping: %v", err)
	}
	return pool
}

// linkedShopOpts is what a test changes in the default world: an AllPay,
// direct-merchant channel, an open shop of one product with the given stock,
// an offer of that product on the event, and a main (admitting) ticket tier.
type linkedShopOpts struct {
	provider     string // sales_channels.provider, default allpay
	paymentMode  string // default direct_merchant
	ageGate      *int   // shop_settings.age_gate_min_age
	maxLineQty   int    // shop_settings.max_line_qty, default 24
	maxPerOrder  int    // event_shop_offers.max_per_order, default 6
	stock        int    // shop_variants.stock, default 10
	addonOnlyBuy bool   // the first cart holds ONLY a non-admitting add-on tier
}

type linkedShopEnv struct {
	t        *testing.T
	pool     *pgxpool.Pool
	q        *gen.Queries
	org      uuid.UUID
	channel  uuid.UUID
	venue    uuid.UUID
	event    uuid.UUID
	session  uuid.UUID
	mainTier uuid.UUID
	addon    uuid.UUID // non-admitting add-on tier (admits = false)
	product  uuid.UUID
	variant  uuid.UUID
	price    int64
	opts     linkedShopOpts

	res      uuid.UUID
	checkout gen.CheckoutSessionRow
}

func newLinkedShopEnv(t *testing.T, o linkedShopOpts) *linkedShopEnv {
	t.Helper()
	if o.provider == "" {
		o.provider = "allpay"
	}
	if o.paymentMode == "" {
		o.paymentMode = "direct_merchant"
	}
	if o.maxLineQty == 0 {
		o.maxLineQty = 24
	}
	if o.maxPerOrder == 0 {
		o.maxPerOrder = 6
	}
	if o.stock == 0 {
		o.stock = 10
	}
	e := &linkedShopEnv{t: t, pool: linkedShopPool(t), price: 2500, opts: o}
	e.q = gen.New(e.pool)
	ctx := context.Background()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]

	org, err := e.q.InsertOrganization(ctx, "Linked shop "+suffix, "linked-"+suffix, "IL", "en", 1200)
	if err != nil {
		t.Fatalf("InsertOrganization: %v", err)
	}
	e.org = org.ID
	t.Cleanup(e.cleanup)

	e.channel, e.venue, e.event, e.session = uuid.New(), uuid.New(), uuid.New(), uuid.New()
	e.product = uuid.New()
	e.exec(`INSERT INTO org_module_periods (org_id, module, starts_on, monthly_price_minor, currency, reason)
	        VALUES ($1, 'shop', (now() - interval '1 month')::date, 0, 'EUR', 'linked shop test fixture')`, e.org)
	e.exec(`INSERT INTO sales_channels (id, org_id, name, provider, payment_mode, provider_account_id)
	        VALUES ($1, $2, 'Linked channel', $3, $4, 'acct_linked_test')`, e.channel, e.org, o.provider, o.paymentMode)
	e.exec(`INSERT INTO shop_settings (org_id, currency, country_iso2, enabled, age_gate_min_age, max_line_qty)
	        VALUES ($1, 'ILS', 'IL', true, $2, $3)`, e.org, o.ageGate, o.maxLineQty)
	e.exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind) VALUES ($1, $2, $3, 'Event product', 'active', 'physical')`,
		e.product, e.org, "product-"+suffix)
	e.variant = e.newVariant("Default Title", o.stock)

	e.exec(`INSERT INTO venues (id, org_id, name, timezone) VALUES ($1, $2, $3, 'Asia/Jerusalem')`, e.venue, e.org, "Linked Hall "+suffix)
	e.exec(`INSERT INTO events (id, org_id, name, status, visibility) VALUES ($1, $2, $3, 'published', 'public')`, e.event, e.org, "Linked Show "+suffix)
	e.session, e.mainTier = e.newPickupSession()
	e.queryRow(`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency, capacity, is_open, is_addon, admits)
	            VALUES ($1, 'Product voucher', 'free', 0, 'ILS', 50, true, true, false) RETURNING id`, e.session).Scan(&e.addon)
	e.exec(`INSERT INTO event_shop_offers (org_id, event_id, product_id, max_per_order, cutoff_minutes)
	        VALUES ($1, $2, $3, $4, 60)`, e.org, e.event, e.product, o.maxPerOrder)

	tier := e.mainTier
	if o.addonOnlyBuy {
		tier = e.addon
	}
	e.res, e.checkout = e.newCart(tier, 2)
	return e
}

func (e *linkedShopEnv) newVariant(title string, stock int) uuid.UUID {
	e.t.Helper()
	var variant uuid.UUID
	if err := e.queryRow(`INSERT INTO shop_variants (product_id, title, price_minor, stock, track_stock)
	                     VALUES ($1, $2, $3, $4, true) RETURNING id`, e.product, title, e.price, stock).Scan(&variant); err != nil {
		e.t.Fatalf("insert shop variant: %v", err)
	}
	return variant
}

// newPickupSession adds another session of the same event, with an admitting tier.
func (e *linkedShopEnv) newPickupSession() (uuid.UUID, uuid.UUID) {
	e.t.Helper()
	session := uuid.New()
	start := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Minute)
	e.exec(`INSERT INTO sessions (id, event_id, venue_id, start_at, end_at, capacity_total, status, currency, currency_source)
	        VALUES ($1, $2, $3, $4, $4::timestamptz + interval '2 hours', 50, 'scheduled', 'ILS', 'override')`, session, e.event, e.venue, start)
	var tier uuid.UUID
	if err := e.queryRow(`INSERT INTO ticket_tiers (session_id, name, pricing_mode, price_amount, currency, capacity, is_open)
	                     VALUES ($1, 'Standing', 'fixed', 9000, 'ILS', 50, true) RETURNING id`, session).Scan(&tier); err != nil {
		e.t.Fatalf("insert admitting tier: %v", err)
	}
	e.exec(`INSERT INTO inventory_ledger (session_id, tier_id, capacity_total) VALUES ($1, NULL, 50)`, session)
	return session, tier
}

func (e *linkedShopEnv) newTicketOrder(tiers ...uuid.UUID) uuid.UUID {
	e.t.Helper()
	orderID := uuid.New()
	e.exec(`INSERT INTO orders (id, org_id, channel_id, event_id, session_id, checkout_session_id,
	                            reservation_id, source, status, currency)
	        VALUES ($1, $2, $3, $4, $5, $6, $7, 'public_feed', 'pending_payment', 'ILS')`,
		orderID, e.org, e.channel, e.event, e.session, e.checkout.ID, e.res)
	for i, tier := range tiers {
		e.exec(`INSERT INTO order_items (order_id, ordinal, tier_id, unit_price, total)
		        VALUES ($1, $2, $3, 9000, 9000)`, orderID, i+1, tier)
	}
	return orderID
}

// newCart books quantity places of tier and opens a checkout over the booking.
func (e *linkedShopEnv) newCart(tier uuid.UUID, quantity int) (uuid.UUID, gen.CheckoutSessionRow) {
	e.t.Helper()
	res, cs := uuid.New(), uuid.New()
	e.exec(`INSERT INTO reservations (id, org_id, channel_id, session_id, tier_id, quantity, state, expires_at)
	        VALUES ($1, $2, $3, $4, $5, $6, 'active', now() + interval '1 hour')`, res, e.org, e.channel, e.session, tier, quantity)
	e.exec(`INSERT INTO checkout_sessions (id, org_id, channel_id, reservation_id, state)
	        VALUES ($1, $2, $3, $4, 'created')`, cs, e.org, e.channel, res)
	row, err := e.q.GetCheckoutSessionByID(context.Background(), cs)
	if err != nil {
		e.t.Fatalf("GetCheckoutSessionByID: %v", err)
	}
	return res, row
}

func (e *linkedShopEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("fixture exec %.60q: %v", sql, err)
	}
}

func (e *linkedShopEnv) queryRow(sql string, args ...any) pgx.Row {
	e.t.Helper()
	return e.pool.QueryRow(context.Background(), sql, args...)
}

func (e *linkedShopEnv) cleanup() {
	c := context.Background()
	sessions := `(SELECT id FROM sessions WHERE event_id = $1)`
	for _, st := range []struct {
		sql string
		arg uuid.UUID
	}{
		{`DELETE FROM shop_stock_moves WHERE org_id = $1`, e.org},
		{`DELETE FROM shop_order_items WHERE order_id IN (SELECT id FROM shop_orders WHERE org_id = $1)`, e.org},
		{`DELETE FROM shop_orders WHERE org_id = $1`, e.org},
		{`DELETE FROM orders WHERE org_id = $1`, e.org},
		{`DELETE FROM checkout_sessions WHERE org_id = $1`, e.org},
		{`DELETE FROM reservations WHERE org_id = $1`, e.org},
		{`DELETE FROM event_shop_offers WHERE org_id = $1`, e.org},
		{`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $1)`, e.org},
		{`DELETE FROM shop_products WHERE org_id = $1`, e.org},
		{`DELETE FROM shop_settings WHERE org_id = $1`, e.org},
		{`DELETE FROM inventory_ledger WHERE session_id IN ` + sessions, e.event},
		{`DELETE FROM ticket_tiers WHERE session_id IN ` + sessions, e.event},
		{`DELETE FROM sessions WHERE event_id = $1`, e.event},
		{`DELETE FROM events WHERE id = $1`, e.event},
		{`DELETE FROM venues WHERE id = $1`, e.venue},
		{`DELETE FROM sales_channels WHERE id = $1`, e.channel},
		{`DELETE FROM org_module_periods WHERE org_id = $1`, e.org},
		{`DELETE FROM organizations WHERE id = $1`, e.org},
	} {
		if _, err := e.pool.Exec(c, st.sql, st.arg); err != nil {
			e.t.Logf("linked shop cleanup %.50q: %v", st.sql, err)
		}
	}
}

// item is one cart line of the fixture's product.
func (e *linkedShopEnv) item(qty int) LinkedItem {
	return LinkedItem{VariantID: e.variant, Qty: qty}
}

// beginTx opens a transaction that is rolled back when the test ends.
func (e *linkedShopEnv) beginTx() pgx.Tx {
	e.t.Helper()
	tx, err := e.pool.Begin(context.Background())
	if err != nil {
		e.t.Fatalf("Begin: %v", err)
	}
	e.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// linkedOrder is a shop_orders row as the tests read it.
type linkedOrder struct {
	ID         uuid.UUID
	Status     string
	Origin     string
	Delivery   string
	ExpiresAt  *time.Time
	CheckoutID *uuid.UUID
	PickupSess *uuid.UUID
	Total      int64
}

func (e *linkedShopEnv) orderIn(q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, checkoutID uuid.UUID) (linkedOrder, bool) {
	e.t.Helper()
	return e.orderInSession(q, checkoutID, e.session)
}

func (e *linkedShopEnv) orderInSession(q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, checkoutID, sessionID uuid.UUID) (linkedOrder, bool) {
	e.t.Helper()
	var o linkedOrder
	err := q.QueryRow(context.Background(),
		`SELECT id, status, origin, delivery_kind, expires_at, checkout_session_id, pickup_session_id, total
		 FROM shop_orders WHERE checkout_session_id = $1 AND pickup_session_id = $2`, checkoutID, sessionID).
		Scan(&o.ID, &o.Status, &o.Origin, &o.Delivery, &o.ExpiresAt, &o.CheckoutID, &o.PickupSess, &o.Total)
	if err == pgx.ErrNoRows {
		return o, false
	}
	if err != nil {
		e.t.Fatalf("read linked order: %v", err)
	}
	return o, true
}

// moves returns how many journal rows of reason the order has and the sum of
// their deltas.
func (e *linkedShopEnv) moves(q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, orderID uuid.UUID, reason string) (count int, delta int) {
	e.t.Helper()
	err := q.QueryRow(context.Background(),
		`SELECT count(*)::int, COALESCE(sum(delta), 0)::int FROM shop_stock_moves WHERE order_id = $1 AND reason = $2`,
		orderID, reason).Scan(&count, &delta)
	if err != nil {
		e.t.Fatalf("read stock moves: %v", err)
	}
	return count, delta
}

// held is what gen.ShopHeldSQL says the fixture's variant holds right now.
func (e *linkedShopEnv) held(q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) int {
	e.t.Helper()
	var n int
	err := q.QueryRow(context.Background(),
		`SELECT `+gen.ShopHeldSQL+` FROM shop_variants v WHERE v.id = $1`, e.variant).Scan(&n)
	if err != nil {
		e.t.Fatalf("read held: %v", err)
	}
	return n
}

// reservation reads the booking behind a cart: its state and quantity.
func (e *linkedShopEnv) reservation(q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id uuid.UUID) (state string, quantity int) {
	e.t.Helper()
	if err := q.QueryRow(context.Background(),
		`SELECT state, quantity FROM reservations WHERE id = $1`, id).Scan(&state, &quantity); err != nil {
		e.t.Fatalf("read reservation: %v", err)
	}
	return state, quantity
}

// insertOrder writes a linked (origin ticket_cart) or plain shop order that
// holds qty of the fixture's variant, directly, for the tests of the queries
// around the order (hold, sweep, limits). expiresAt nil means NULL.
func (e *linkedShopEnv) insertOrder(origin, status string, qty int, expiresAt *time.Time, checkoutID *uuid.UUID, email string) uuid.UUID {
	e.t.Helper()
	id := uuid.New()
	token := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:64]
	total := e.price * int64(qty)
	var cs, pickup *uuid.UUID
	delivery := "shipping"
	if origin == "ticket_cart" {
		cs, pickup, delivery = checkoutID, &e.session, "pickup"
	}
	e.exec(`INSERT INTO shop_orders (id, org_id, order_token, status, buyer_email, delivery_kind, currency, subtotal, total,
	                                 expires_at, origin, checkout_session_id, pickup_session_id)
	        VALUES ($1, $2, $3, $4, $5, $6, 'ILS', $7, $7, $8, $9, $10, $11)`,
		id, e.org, token, status, email, delivery, total, expiresAt, origin, cs, pickup)
	e.exec(`INSERT INTO shop_order_items (order_id, variant_id, product_title, variant_title, qty, unit_price_minor, total_minor, ordinal)
	        VALUES ($1, $2, 'Event product', 'Default Title', $3, $4, $5, 1)`, id, e.variant, qty, e.price, total)
	return id
}
