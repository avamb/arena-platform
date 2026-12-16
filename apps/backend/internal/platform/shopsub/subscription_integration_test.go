//go:build integration

package shopsub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shop"
)

// subEnv is one organization with an open shop (ILS, Israel), the shop
// module connected, two goods of a plan (A and B), a gift variant G and an
// active plan offering boxes of 3, 6 and 12.
type subEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	shop   *shop.Service
	org    uuid.UUID
	a, b   uuid.UUID
	gift   uuid.UUID
	plan   gen.ShopSubscriptionPlanRow
	suffix string
}

type stocks struct{ a, b, gift int }

func newSubEnv(t *testing.T, st stocks) *subEnv {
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
	e := &subEnv{t: t, pool: pool, shop: shop.New(pool, nil)}
	e.suffix = strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	q := gen.New(pool)
	org, err := q.InsertOrganization(ctx, "Subscription "+e.suffix, "sub-"+e.suffix, "IL", "en", 1200)
	if err != nil {
		t.Fatalf("InsertOrganization: %v", err)
	}
	e.org = org.ID
	t.Cleanup(e.cleanup)

	e.exec(`INSERT INTO org_module_periods (org_id, module, starts_on, reason)
	        VALUES ($1, 'shop', (now() - interval '1 month')::date, 'subscription test fixture')`, e.org)
	e.exec(`INSERT INTO shop_settings (org_id, currency, country_iso2, enabled, shipping_fee_minor)
	        VALUES ($1, 'ILS', 'IL', true, 1500)`, e.org)
	e.a = e.variant("Goods A", 9000, st.a)
	e.b = e.variant("Goods B", 12000, st.b)
	e.gift = e.variant("Gift", 3000, st.gift)

	minAge := int16(18)
	e.plan, err = q.InsertShopSubscriptionPlan(ctx, gen.InsertShopSubscriptionPlanParams{
		OrgID: e.org, Slug: "monthly-" + e.suffix, Title: "Monthly box", State: PlanActive, Currency: "ILS",
		Timezone: "Asia/Jerusalem", ShippingFeeMinor: 2000, MaxCycleMinor: 500000, MinAge: &minAge,
		GiftVariantID: &e.gift, TermsText: "Monthly terms",
	})
	if err != nil {
		t.Fatalf("InsertShopSubscriptionPlan: %v", err)
	}
	for i, v := range []uuid.UUID{e.a, e.b} {
		if err := q.InsertShopSubscriptionPlanItem(ctx, e.plan.ID, v, int32(i)); err != nil {
			t.Fatalf("plan item: %v", err)
		}
	}
	return e
}

func (e *subEnv) variant(title string, price int64, stock int) uuid.UUID {
	e.t.Helper()
	product := uuid.New()
	e.exec(`INSERT INTO shop_products (id, org_id, slug, title, status, kind) VALUES ($1, $2, $3, $4, 'active', 'physical')`,
		product, e.org, strings.ToLower(strings.ReplaceAll(title, " ", "-"))+"-"+e.suffix, title)
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO shop_variants (product_id, title, price_minor, stock, track_stock)
		VALUES ($1, 'Default Title', $2, $3, true) RETURNING id`, product, price, stock).Scan(&id); err != nil {
		e.t.Fatalf("insert variant: %v", err)
	}
	return id
}

func (e *subEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("fixture exec %.60q: %v", sql, err)
	}
}

// cleanup removes every row of the organization. The journal is append-only:
// PurgeJournalTx (one subscription at a time) is what lets a fixture delete it.
func (e *subEnv) cleanup() {
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Logf("cleanup begin: %v", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var ids []uuid.UUID
	rows, err := tx.Query(ctx, `SELECT id FROM shop_subscriptions WHERE org_id = $1`, e.org)
	if err != nil {
		e.t.Logf("cleanup list: %v", err)
		return
	}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if _, err := PurgeJournalTx(ctx, tx, id); err != nil {
			e.t.Logf("cleanup purge %s: %v", id, err)
			return
		}
	}
	subs := `(SELECT id FROM shop_subscriptions WHERE org_id = $1)`
	for _, sql := range []string{
		`DELETE FROM shop_subscription_starts WHERE org_id = $1`,
		`DELETE FROM shop_subscription_gift_claims WHERE org_id = $1`,
		`DELETE FROM shop_subscription_skips WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_stock_moves WHERE org_id = $1`,
		`DELETE FROM shop_order_items WHERE order_id IN (SELECT id FROM shop_orders WHERE org_id = $1)`,
		`DELETE FROM shop_orders WHERE org_id = $1`,
		`DELETE FROM shop_subscription_cycles WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_items WHERE item_set_id IN (SELECT id FROM shop_subscription_item_sets WHERE subscription_id IN ` + subs + `)`,
		`DELETE FROM shop_subscription_item_sets WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscription_addresses WHERE subscription_id IN ` + subs,
		`DELETE FROM shop_subscriptions WHERE org_id = $1`,
		`DELETE FROM shop_subscription_plan_items WHERE plan_id IN (SELECT id FROM shop_subscription_plans WHERE org_id = $1)`,
		`DELETE FROM shop_subscription_plans WHERE org_id = $1`,
		`DELETE FROM shop_sales WHERE org_id = $1`,
		`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $1)`,
		`DELETE FROM shop_products WHERE org_id = $1`,
		`DELETE FROM shop_settings WHERE org_id = $1`,
		`DELETE FROM org_module_periods WHERE org_id = $1`,
		`DELETE FROM organizations WHERE id = $1`,
	} {
		if _, err := tx.Exec(ctx, sql, e.org); err != nil {
			e.t.Logf("subscription cleanup %.60q: %v", sql, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		e.t.Logf("subscription cleanup commit: %v", err)
	}
}

func (e *subEnv) inTx(fn func(tx pgx.Tx) error) error {
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (e *subEnv) startInput(key, email string, items []ItemChoice) StartInput {
	consent := RequestFingerprint("I agree to a monthly charge", email)
	return StartInput{
		OrgID: e.org, PlanID: e.plan.ID, IdemKey: key, RequestSHA256: RequestFingerprint(key, email),
		BuyerName: "Dana Levi", BuyerEmail: email, BuyerPhone: "+972501234567", Locale: "he",
		BoxSize: 3, Items: items, AgeConfirmedMin: 18, PaymentMode: PaymentToken,
		Address: AddressInput{Line1: "Herzl 1", City: "Haifa", Postal: "3100000", Country: "IL"},
		Consent: Consent{At: time.Now(), TermsVersion: e.plan.TermsVersion, TextSHA256: consent},
	}
}

func (e *subEnv) start(email string, items []ItemChoice) StartResult {
	e.t.Helper()
	var res StartResult
	if err := e.inTx(func(tx pgx.Tx) error {
		var err error
		res, err = Start(context.Background(), tx, e.startInput("key-"+uuid.NewString(), email, items))
		return err
	}); err != nil {
		e.t.Fatalf("Start: %v", err)
	}
	return res
}

// orderInput builds the order of a cycle from the box and the address in
// force for it (what stage S4 pins at the first attempt).
func (e *subEnv) orderInput(ctx context.Context, q *gen.Queries, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow, withGift bool) shop.SubscriptionOrderInput {
	e.t.Helper()
	set, err := q.GetShopSubscriptionItemSetAt(ctx, sub.ID, cycle.CycleNo)
	if err != nil {
		e.t.Fatalf("item set: %v", err)
	}
	items, err := q.ListShopSubscriptionItems(ctx, set.ID)
	if err != nil {
		e.t.Fatalf("items: %v", err)
	}
	addr, err := q.GetShopSubscriptionAddressAt(ctx, sub.ID, cycle.CycleNo)
	if err != nil {
		e.t.Fatalf("address: %v", err)
	}
	in := shop.SubscriptionOrderInput{
		OrgID: e.org, SubscriptionID: sub.ID, CycleID: cycle.ID, CustomerID: sub.CustomerID,
		Buyer:  shop.Buyer{Name: sub.BuyerName, Email: sub.BuyerEmail, Phone: sub.BuyerPhone},
		Ship:   shop.Address{Name: addr.ShipName, Address1: addr.ShipLine1, Address2: addr.ShipLine2, City: addr.ShipCity, Postal: addr.ShipPostal, Country: addr.ShipCountry},
		Locale: sub.Locale, Currency: sub.Currency, ShippingFeeMinor: set.ShippingFeeMinor, HoldFor: time.Hour,
	}
	for _, it := range items {
		in.Lines = append(in.Lines, shop.SubscriptionLine{VariantID: it.VariantID, Qty: int(it.Qty), UnitPriceMinor: it.UnitPriceMinor})
	}
	if withGift {
		in.Gift = e.plan.GiftVariantID
		in.GiftKeys = GiftKeys(sub.BuyerEmailNorm, sub.BuyerPhone)
	}
	return in
}

func (e *subEnv) placeOrder(ctx context.Context, sub gen.ShopSubscriptionRow, cycle gen.ShopSubscriptionCycleRow, withGift bool) (shop.SubscriptionOrder, error) {
	var out shop.SubscriptionOrder
	err := e.inTx(func(tx pgx.Tx) error {
		var err error
		out, err = e.shop.PlaceSubscriptionOrderTx(ctx, tx, e.orderInput(ctx, gen.New(tx), sub, cycle, withGift))
		return err
	})
	return out, err
}

func (e *subEnv) held(id uuid.UUID) int {
	e.t.Helper()
	rows, err := gen.New(e.pool).ReadShopVariantsForCheckout(context.Background(), e.org, []uuid.UUID{id})
	if err != nil || len(rows) != 1 {
		e.t.Fatalf("read variant: %v %d", err, len(rows))
	}
	return int(rows[0].Held)
}

// addCycle creates one more cycle of a subscription, monthsAhead after the
// first one.
func (e *subEnv) addCycle(sub gen.ShopSubscriptionRow, first gen.ShopSubscriptionCycleRow, monthsAhead int) gen.ShopSubscriptionCycleRow {
	e.t.Helper()
	var c gen.ShopSubscriptionCycleRow
	if err := e.inTx(func(tx pgx.Tx) error {
		ctx := context.Background()
		locked, err := gen.New(tx).GetShopSubscriptionForUpdate(ctx, sub.ID, e.org)
		if err != nil {
			return err
		}
		pm := first.PeriodMonth.AddDate(0, monthsAhead, 0)
		c, err = CreateCycleTx(ctx, tx, locked, pm, first.ChargeAt.AddDate(0, monthsAhead, 0), Actor{Type: ActorSystem})
		return err
	}); err != nil {
		e.t.Fatalf("addCycle: %v", err)
	}
	return c
}

func (e *subEnv) email() string { return "buyer-" + e.suffix + "@example.com" }

// TestShopSub_PlaceOrderHoldsStock: the order of a cycle is an ordinary
// pending shop order of origin subscription that holds its goods (and the
// gift) like any shop order, so the storefront cannot sell the same units.
func TestShopSub_PlaceOrderHoldsStock(t *testing.T) {
	e := newSubEnv(t, stocks{a: 5, b: 10, gift: 2})
	ctx := context.Background()
	res := e.start(e.email(), []ItemChoice{{e.a, 2}, {e.b, 1}})
	if res.Subscription.Status != StatusPendingPayment || res.Cycle.CycleNo != 1 || res.Cycle.State != CycleScheduled {
		t.Fatalf("start: %+v %+v", res.Subscription, res.Cycle)
	}
	placed, err := e.placeOrder(ctx, res.Subscription, res.Cycle, true)
	if err != nil {
		t.Fatalf("PlaceSubscriptionOrderTx: %v", err)
	}
	o := placed.Order
	if o.Origin != shop.OriginSubscription || o.Status != shop.StatusPendingPayment || o.Currency != "ILS" ||
		o.BuyerLocale == nil || *o.BuyerLocale != "he" || o.ShippingFee != 2000 || o.Total != 2*9000+12000+2000 {
		t.Fatalf("order: %+v", o)
	}
	if !placed.GiftAdded {
		t.Fatalf("the first cycle must carry the gift (skipped: %q)", placed.GiftSkipped)
	}
	var cycleID uuid.UUID
	var gifts int
	if err := e.pool.QueryRow(ctx, `SELECT subscription_cycle_id, (SELECT count(*)::int FROM shop_order_items WHERE order_id = $1 AND is_gift AND unit_price_minor = 0)
		FROM shop_orders WHERE id = $1`, o.ID).Scan(&cycleID, &gifts); err != nil {
		t.Fatal(err)
	}
	if cycleID != res.Cycle.ID || gifts != 1 {
		t.Fatalf("cycle link %v, gift lines %d", cycleID, gifts)
	}
	if e.held(e.a) != 2 || e.held(e.b) != 1 || e.held(e.gift) != 1 {
		t.Fatalf("held a=%d b=%d gift=%d", e.held(e.a), e.held(e.b), e.held(e.gift))
	}
	var reserves int
	if err := e.pool.QueryRow(ctx, `SELECT count(*)::int FROM shop_stock_moves WHERE order_id = $1 AND reason = 'reserve'`, o.ID).Scan(&reserves); err != nil || reserves != 3 {
		t.Fatalf("reserve moves = %d %v", reserves, err)
	}
	var claims int
	if err := e.pool.QueryRow(ctx, `SELECT count(*)::int FROM shop_subscription_gift_claims WHERE subscription_id = $1 AND state = 'reserved'`,
		res.Subscription.ID).Scan(&claims); err != nil || claims != 2 {
		t.Fatalf("gift claims = %d %v", claims, err)
	}

	// A second live order for the same cycle cannot exist.
	if _, err := e.placeOrder(ctx, res.Subscription, res.Cycle, false); err == nil {
		t.Fatal("a second live order of the same cycle was accepted")
	}
	// The storefront sees only 3 of A left.
	_, err = e.shop.PlaceOrder(ctx, shop.CheckoutInput{
		OrgID: e.org, Items: []shop.CheckoutItem{{VariantID: e.a, Qty: 4}},
		Buyer: shop.Buyer{Name: "Other", Email: "other-" + e.suffix + "@example.com"},
		Ship:  shop.Address{Address1: "Herzl 2", City: "Haifa", Postal: "3100000", Country: "IL"}, HoldFor: 30 * time.Minute,
	})
	se, ok := shop.AsError(err)
	if !ok || se.Code != "shop.out_of_stock" {
		t.Fatalf("storefront buyer of the held units: want shop.out_of_stock, got %v", err)
	}
	// A box the shelf cannot serve is blocked, nothing written.
	cycle2 := e.addCycle(res.Subscription, res.Cycle, 1)
	e.exec(`UPDATE shop_variants SET stock = 2 WHERE id = $1`, e.a)
	_, err = e.placeOrder(ctx, res.Subscription, cycle2, false)
	if b, ok := shop.AsSubscriptionBlocked(err); !ok || b.Reason != shop.SubscriptionBlockOutOfStock {
		t.Fatalf("want out_of_stock block, got %v", err)
	}
}

// TestShopSub_NoBuyerLockNoPendingLimit: a subscription order neither waits
// on the buyer's checkout lock nor counts the buyer's pending orders.
func TestShopSub_NoBuyerLockNoPendingLimit(t *testing.T) {
	e := newSubEnv(t, stocks{a: 50, b: 50, gift: 0})
	ctx := context.Background()
	email := e.email()
	for i := 0; i < shop.MaxPendingPerBuyer; i++ {
		token := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")[:64]
		e.exec(`INSERT INTO shop_orders (org_id, order_token, status, buyer_name, buyer_email, delivery_kind, currency, subtotal, total, expires_at)
			VALUES ($1, $2, 'pending_payment', 'Dana', $3, 'shipping', 'ILS', 100, 100, now() + interval '1 hour')`, e.org, token, email)
	}
	res := e.start(email, []ItemChoice{{e.a, 3}})

	// Another session holds the buyer's checkout lock for the whole test.
	locker, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Rollback(ctx) //nolint:errcheck
	if err := gen.New(locker).LockShopBuyer(ctx, e.org, email); err != nil {
		t.Fatal(err)
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := e.placeOrder(tctx, res.Subscription, res.Cycle, false); err != nil {
		t.Fatalf("subscription order with the buyer lock held and %d pending orders: %v", shop.MaxPendingPerBuyer, err)
	}
	n, err := gen.New(e.pool).CountLivePendingShopOrders(ctx, e.org, email)
	if err != nil || n != shop.MaxPendingPerBuyer {
		t.Fatalf("the subscription order must not count: %d %v", n, err)
	}
}

// TestShopSub_OrdinaryOrderAfterSubscriptionNotLimited: live subscription
// orders do not use up the buyer's own pending-order allowance.
func TestShopSub_OrdinaryOrderAfterSubscriptionNotLimited(t *testing.T) {
	e := newSubEnv(t, stocks{a: 50, b: 50, gift: 0})
	ctx := context.Background()
	email := e.email()
	res := e.start(email, []ItemChoice{{e.b, 3}})
	cycles := []gen.ShopSubscriptionCycleRow{res.Cycle, e.addCycle(res.Subscription, res.Cycle, 1), e.addCycle(res.Subscription, res.Cycle, 2)}
	for _, c := range cycles {
		if _, err := e.placeOrder(ctx, res.Subscription, c, false); err != nil {
			t.Fatalf("cycle %d order: %v", c.CycleNo, err)
		}
	}
	if n, err := gen.New(e.pool).CountLivePendingShopOrders(ctx, e.org, email); err != nil || n != 0 {
		t.Fatalf("live pending (subscription excluded) = %d %v", n, err)
	}
	for i := 0; i < shop.MaxPendingPerBuyer; i++ {
		if _, err := e.shop.PlaceOrder(ctx, shop.CheckoutInput{
			OrgID: e.org, Items: []shop.CheckoutItem{{VariantID: e.a, Qty: 1}},
			Buyer: shop.Buyer{Name: "Dana", Email: email},
			Ship:  shop.Address{Address1: "Herzl 1", City: "Haifa", Postal: "3100000", Country: "IL"}, HoldFor: 30 * time.Minute,
		}); err != nil {
			t.Fatalf("ordinary order %d after 3 subscription orders: %v", i+1, err)
		}
	}
}

// TestShopSub_SalePriceIgnored: a running sale changes neither the price of
// a subscription order nor the sale's own usage.
func TestShopSub_SalePriceIgnored(t *testing.T) {
	e := newSubEnv(t, stocks{a: 20, b: 20, gift: 0})
	ctx := context.Background()
	res := e.start(e.email(), []ItemChoice{{e.a, 3}})
	var sale uuid.UUID
	if err := e.pool.QueryRow(ctx, `INSERT INTO shop_sales (org_id, title, state, discount_kind, percent, scope, starts_at, ends_at)
		VALUES ($1, 'Half price', 'published', 'percent', 50, 'all', now() - interval '1 hour', now() + interval '1 day')
		RETURNING id`, e.org).Scan(&sale); err != nil {
		t.Fatalf("insert sale: %v", err)
	}
	placed, err := e.placeOrder(ctx, res.Subscription, res.Cycle, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range placed.Items {
		if it.UnitPriceMinor != 9000 || it.SaleID != nil || it.ListPriceMinor != nil {
			t.Fatalf("subscription line took the sale: %+v", it)
		}
	}
	var withSale int
	if err := e.pool.QueryRow(ctx, `SELECT count(*)::int FROM shop_order_items WHERE order_id = $1 AND (sale_id IS NOT NULL OR list_price_minor IS NOT NULL)`,
		placed.Order.ID).Scan(&withSale); err != nil || withSale != 0 {
		t.Fatalf("stored lines with a sale: %d %v", withSale, err)
	}
	if placed.Order.Subtotal != 27000 || placed.Order.Discount != 0 {
		t.Fatalf("order money: %+v", placed.Order)
	}
}

// TestShopSub_CycleSameMonthAfterCancel: a cancelled cycle frees its month,
// so a resumed subscription can get a new cycle for it, but two open cycles
// of one month cannot exist.
func TestShopSub_CycleSameMonthAfterCancel(t *testing.T) {
	e := newSubEnv(t, stocks{a: 20, b: 20, gift: 0})
	ctx := context.Background()
	res := e.start(e.email(), []ItemChoice{{e.a, 3}})
	sys := Actor{Type: ActorSystem}
	if err := e.inTx(func(tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.GetShopSubscriptionForUpdate(ctx, res.Subscription.ID, e.org); err != nil {
			return err
		}
		c, err := q.GetShopSubscriptionCycleForUpdate(ctx, res.Cycle.ID, res.Subscription.ID)
		if err != nil {
			return err
		}
		_, err = SetCycleStateTx(ctx, tx, c, CycleCancelled, "", sys)
		return err
	}); err != nil {
		t.Fatalf("cancel cycle: %v", err)
	}
	again := e.addCycle(res.Subscription, res.Cycle, 0)
	if again.CycleNo != 2 || !again.PeriodMonth.Equal(res.Cycle.PeriodMonth) || again.State != CycleScheduled {
		t.Fatalf("new cycle of the same month: %+v", again)
	}
	err := e.inTx(func(tx pgx.Tx) error {
		locked, err := gen.New(tx).GetShopSubscriptionForUpdate(ctx, res.Subscription.ID, e.org)
		if err != nil {
			return err
		}
		_, err = CreateCycleTx(ctx, tx, locked, res.Cycle.PeriodMonth, res.Cycle.ChargeAt, sys)
		return err
	})
	if !errors.Is(err, ErrCycleExists) {
		t.Fatalf("a second open cycle of the month: want ErrCycleExists, got %v", err)
	}
}

// TestShopSub_JournalAppendOnly: the database refuses to change or remove a
// journal entry.
func TestShopSub_JournalAppendOnly(t *testing.T) {
	e := newSubEnv(t, stocks{a: 20, b: 20, gift: 0})
	ctx := context.Background()
	res := e.start(e.email(), []ItemChoice{{e.a, 3}})
	events, err := gen.New(e.pool).ListShopSubscriptionEvents(ctx, res.Subscription.ID)
	if err != nil || len(events) < 2 || events[0].Kind != EventCreated || events[1].Kind != EventCycleCreated ||
		events[0].Seq >= events[1].Seq || !events[0].At.Equal(events[1].At) {
		t.Fatalf("journal after start, in write order (created, then cycle_created, one transaction): %v %+v", err, events)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE shop_subscription_events SET kind = 'forged' WHERE id = $1`, events[0].ID); err == nil {
		t.Fatal("UPDATE of the journal was accepted")
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM shop_subscription_events WHERE id = $1`, events[0].ID); err == nil {
		t.Fatal("DELETE of the journal was accepted")
	}
	after, err := gen.New(e.pool).ListShopSubscriptionEvents(ctx, res.Subscription.ID)
	if err != nil || len(after) != len(events) || after[0].Kind != EventCreated {
		t.Fatalf("journal changed: %v %+v", err, after)
	}
	// The journal never carries a token.
	err = e.inTx(func(tx pgx.Tx) error {
		return Append(ctx, gen.New(tx), Event{SubscriptionID: res.Subscription.ID, Kind: "card_saved",
			Actor: Actor{Type: ActorSystem}, Data: map[string]any{"allpay_token": "secret"}})
	})
	if !errors.Is(err, errTokenInJournal) {
		t.Fatalf("a token in the journal: want errTokenInJournal, got %v", err)
	}
}

// TestShopSub_StartIdempotent: the same Idempotency-Key and request create
// one subscription, also when two arrive at once; the same key with another
// request is refused.
func TestShopSub_StartIdempotent(t *testing.T) {
	e := newSubEnv(t, stocks{a: 20, b: 20, gift: 0})
	ctx := context.Background()
	in := e.startInput("idem-"+e.suffix, e.email(), []ItemChoice{{e.a, 2}, {e.b, 1}})

	var wg sync.WaitGroup
	results := make([]StartResult, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = e.inTx(func(tx pgx.Tx) error {
				var err error
				results[i], err = Start(ctx, tx, in)
				return err
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	if results[0].Subscription.ID != results[1].Subscription.ID || results[0].Cycle.ID != results[1].Cycle.ID {
		t.Fatalf("two subscriptions for one key: %v %v", results[0].Subscription.ID, results[1].Subscription.ID)
	}
	if results[0].Replayed == results[1].Replayed {
		t.Fatalf("exactly one of the two must be the replay: %v %v", results[0].Replayed, results[1].Replayed)
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT count(*)::int FROM shop_subscriptions WHERE org_id = $1`, e.org).Scan(&n); err != nil || n != 1 {
		t.Fatalf("subscriptions = %d %v", n, err)
	}
	changed := in
	changed.RequestSHA256 = RequestFingerprint("another request")
	err := e.inTx(func(tx pgx.Tx) error {
		_, err := Start(ctx, tx, changed)
		return err
	})
	if !errors.Is(err, ErrStartKeyReused) {
		t.Fatalf("same key, other request: want ErrStartKeyReused, got %v", err)
	}
}

// activate moves a fresh subscription to active, as the first payment will.
func (e *subEnv) activate(sub gen.ShopSubscriptionRow) gen.ShopSubscriptionRow {
	e.t.Helper()
	return e.transition(sub.ID, StatusChange{To: StatusActive, Actor: Actor{Type: ActorSystem}})
}

func (e *subEnv) transition(id uuid.UUID, ch StatusChange) gen.ShopSubscriptionRow {
	e.t.Helper()
	var out gen.ShopSubscriptionRow
	if err := e.inTx(func(tx pgx.Tx) error {
		ctx := context.Background()
		cur, err := gen.New(tx).GetShopSubscriptionForUpdate(ctx, id, e.org)
		if err != nil {
			return err
		}
		out, err = TransitionTx(ctx, tx, cur, ch)
		return err
	}); err != nil {
		e.t.Fatalf("transition to %s: %v", ch.To, err)
	}
	return out
}

// cycleAt creates a cycle charged at chargeAt, its month taken in the plan's
// zone.
func (e *subEnv) cycleAt(subID uuid.UUID, chargeAt time.Time) gen.ShopSubscriptionCycleRow {
	e.t.Helper()
	loc, err := LoadLocation(e.plan.Timezone)
	if err != nil {
		e.t.Fatal(err)
	}
	var c gen.ShopSubscriptionCycleRow
	if err := e.inTx(func(tx pgx.Tx) error {
		ctx := context.Background()
		locked, err := gen.New(tx).GetShopSubscriptionForUpdate(ctx, subID, e.org)
		if err != nil {
			return err
		}
		c, err = CreateCycleTx(ctx, tx, locked, PeriodMonthOf(chargeAt, loc), chargeAt, Actor{Type: ActorSystem})
		return err
	}); err != nil {
		e.t.Fatalf("cycleAt %v: %v", chargeAt, err)
	}
	return c
}

func (e *subEnv) cancelCycle(subID, cycleID uuid.UUID) {
	e.t.Helper()
	if err := e.inTx(func(tx pgx.Tx) error {
		ctx := context.Background()
		q := gen.New(tx)
		if _, err := q.GetShopSubscriptionForUpdate(ctx, subID, e.org); err != nil {
			return err
		}
		c, err := q.GetShopSubscriptionCycleForUpdate(ctx, cycleID, subID)
		if err != nil {
			return err
		}
		_, err = SetCycleStateTx(ctx, tx, c, CycleCancelled, "", Actor{Type: ActorSystem})
		return err
	}); err != nil {
		e.t.Fatalf("cancel cycle: %v", err)
	}
}

func (e *subEnv) skip(subID, cycleID uuid.UUID, now time.Time) (SkipResult, error) {
	var r SkipResult
	err := e.inTx(func(tx pgx.Tx) error {
		var err error
		r, err = SkipTx(context.Background(), tx, SkipInput{OrgID: e.org, SubscriptionID: subID, CycleID: cycleID,
			Actor: Actor{Type: ActorBuyer}, Channel: "buyer_page", Counted: true, Now: now})
		return err
	})
	return r, err
}

// TestShopSub_SkipLimitYearBoundaryAndCancelResume drives SkipTx and UnskipTx
// on the database: two skips a calendar year in the plan's zone (a charge on
// 31 December 22:30 UTC is January in Jerusalem and uses the new year's
// allowance), cancel and resume give nothing back, a month skipped before the
// cancel starts skipped again, and only an unskip returns a skip.
func TestShopSub_SkipLimitYearBoundaryAndCancelResume(t *testing.T) {
	e := newSubEnv(t, stocks{a: 50, b: 50, gift: 0})
	jer, err := LoadLocation(e.plan.Timezone)
	if err != nil {
		t.Fatal(err)
	}
	sub := e.activate(e.start(e.email(), []ItemChoice{{e.a, 3}}).Subscription)
	now := time.Date(2027, 9, 1, 12, 0, 0, 0, jer)
	oct := e.cycleAt(sub.ID, time.Date(2027, 10, 10, 10, 0, 0, 0, jer))
	nov := e.cycleAt(sub.ID, time.Date(2027, 11, 10, 10, 0, 0, 0, jer))
	dec := e.cycleAt(sub.ID, time.Date(2027, 12, 10, 10, 0, 0, 0, jer))
	jan := e.cycleAt(sub.ID, time.Date(2027, 12, 31, 22, 30, 0, 0, time.UTC))
	if jan.PeriodMonth.Year() != 2028 || jan.PeriodMonth.Month() != time.January {
		t.Fatalf("the 31 December 22:30 UTC charge must be January in Jerusalem, got %v", jan.PeriodMonth)
	}

	if r, err := e.skip(sub.ID, nov.ID, now); err != nil || r.Left != 1 {
		t.Fatalf("first skip: %+v %v", r, err)
	}
	if r, err := e.skip(sub.ID, dec.ID, now); err != nil || r.Left != 0 {
		t.Fatalf("second skip: %+v %v", r, err)
	}
	if _, err := e.skip(sub.ID, oct.ID, now); !errors.Is(err, ErrSkipLimit) {
		t.Fatalf("third skip of 2027: want ErrSkipLimit, got %v", err)
	}
	if r, err := e.skip(sub.ID, jan.ID, now); err != nil || r.Left != 1 {
		t.Fatalf("January belongs to 2028: %+v %v", r, err)
	}

	// Cancel (its cycles go to cancelled) and resume.
	e.transition(sub.ID, StatusChange{To: StatusCancelled, Actor: Actor{Type: ActorBuyer}, CancelChannel: CancelBuyerPage})
	for _, c := range []gen.ShopSubscriptionCycleRow{oct, nov, dec} {
		e.cancelCycle(sub.ID, c.ID)
	}
	e.transition(sub.ID, StatusChange{To: StatusActive, Actor: Actor{Type: ActorOperator, ID: "op"}})

	dec2 := e.cycleAt(sub.ID, time.Date(2027, 12, 10, 10, 0, 0, 0, jer))
	if dec2.State != CycleSkipped {
		t.Fatalf("a month skipped before the cancel must start skipped again, got %s", dec2.State)
	}
	oct2 := e.cycleAt(sub.ID, time.Date(2027, 10, 10, 10, 0, 0, 0, jer))
	if _, err := e.skip(sub.ID, oct2.ID, now); !errors.Is(err, ErrSkipLimit) {
		t.Fatalf("cancel and resume must not give a skip back: want ErrSkipLimit, got %v", err)
	}
	var r SkipResult
	if err := e.inTx(func(tx pgx.Tx) error {
		var err error
		r, err = UnskipTx(context.Background(), tx, SkipInput{OrgID: e.org, SubscriptionID: sub.ID, CycleID: dec2.ID,
			Actor: Actor{Type: ActorBuyer}, Channel: "buyer_page", Now: now})
		return err
	}); err != nil || r.Left != 1 || r.Cycle.State != CycleScheduled {
		t.Fatalf("unskip: %+v %v", r, err)
	}
	if r, err := e.skip(sub.ID, oct2.ID, now); err != nil || r.Left != 0 {
		t.Fatalf("after the unskip one skip is free again: %+v %v", r, err)
	}
	// Too late: 2 local days before the charge.
	late := e.cycleAt(sub.ID, time.Date(2028, 2, 10, 10, 0, 0, 0, jer))
	if _, err := e.skip(sub.ID, late.ID, time.Date(2028, 2, 8, 0, 30, 0, 0, jer)); !errors.Is(err, ErrSkipTooLate) {
		t.Fatalf("want ErrSkipTooLate, got %v", err)
	}
}

// TestShopSub_SaveItemsAndAddressVersions drives SaveItemsTx and
// SaveAddressTx: a new version starts at the next cycle far enough away, kept
// positions keep their price, the version and the currency are checked, and
// a cancelled subscription refuses both.
func TestShopSub_SaveItemsAndAddressVersions(t *testing.T) {
	e := newSubEnv(t, stocks{a: 50, b: 50, gift: 0})
	ctx := context.Background()
	sub := e.activate(e.start(e.email(), []ItemChoice{{e.a, 2}, {e.b, 1}}).Subscription)
	e.exec(`UPDATE shop_variants SET price_minor = 9999 WHERE id = $1`, e.a)

	total := int64(3*9000 + 3*12000 + 2000)
	in := SaveItemsInput{OrgID: e.org, SubscriptionID: sub.ID, ExpectedVersion: sub.Version, ExpectedTotal: &total,
		BoxSize: 6, Items: []ItemChoice{{e.a, 3}, {e.b, 3}}, Actor: Actor{Type: ActorBuyer}}
	var saved SaveItemsResult
	if err := e.inTx(func(tx pgx.Tx) error {
		var err error
		saved, err = SaveItemsTx(ctx, tx, in)
		return err
	}); err != nil {
		t.Fatalf("SaveItemsTx: %v", err)
	}
	// Cycle 1 is due now, so the change starts with cycle 2.
	if saved.ItemSet.FromCycleNo != 2 || saved.Total != total || saved.Version != sub.Version+1 {
		t.Fatalf("saved: %+v", saved)
	}
	for _, it := range saved.Items {
		if it.VariantID == e.a && it.UnitPriceMinor != 9000 {
			t.Fatalf("a kept position must keep its price, got %d", it.UnitPriceMinor)
		}
	}
	stale := in
	err := e.inTx(func(tx pgx.Tx) error { _, err := SaveItemsTx(ctx, tx, stale); return err })
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale version: want ErrVersionConflict, got %v", err)
	}

	e.exec(`UPDATE shop_settings SET currency = 'USD' WHERE org_id = $1`, e.org)
	fresh := in
	fresh.ExpectedVersion = saved.Version
	err = e.inTx(func(tx pgx.Tx) error { _, err := SaveItemsTx(ctx, tx, fresh); return err })
	if !errors.Is(err, ErrCurrencyChanged) {
		t.Fatalf("shop currency changed: want ErrCurrencyChanged, got %v", err)
	}
	e.exec(`UPDATE shop_settings SET currency = 'ILS' WHERE org_id = $1`, e.org)

	addrIn := SaveAddressInput{OrgID: e.org, SubscriptionID: sub.ID, ExpectedVersion: saved.Version, Actor: Actor{Type: ActorBuyer},
		Address: AddressInput{Line1: "Dizengoff 10", City: "Tel Aviv", Postal: "6100000", Country: "il"}}
	var addr SaveAddressResult
	if err := e.inTx(func(tx pgx.Tx) error {
		var err error
		addr, err = SaveAddressTx(ctx, tx, addrIn)
		return err
	}); err != nil {
		t.Fatalf("SaveAddressTx: %v", err)
	}
	if addr.Address.FromCycleNo != 2 || addr.Address.ShipCountry != "IL" || addr.Version != saved.Version+1 {
		t.Fatalf("address version: %+v", addr)
	}
	eu := addrIn
	eu.ExpectedVersion = addr.Version
	eu.Address = AddressInput{Line1: "Unter den Linden 1", City: "Berlin", Postal: "10117", Country: "DE"}
	err = e.inTx(func(tx pgx.Tx) error { _, err := SaveAddressTx(ctx, tx, eu); return err })
	if !errors.Is(err, ErrCountryNotAllowed) {
		t.Fatalf("EU address: want ErrCountryNotAllowed, got %v", err)
	}

	cancelled := e.transition(sub.ID, StatusChange{To: StatusCancelled, Actor: Actor{Type: ActorBuyer}, CancelChannel: CancelBuyerPage})
	addrIn.ExpectedVersion = cancelled.Version
	err = e.inTx(func(tx pgx.Tx) error { _, err := SaveAddressTx(ctx, tx, addrIn); return err })
	if !errors.Is(err, ErrTransitionRefused) {
		t.Fatalf("address of a cancelled subscription: want ErrTransitionRefused, got %v", err)
	}
	fresh.ExpectedVersion = cancelled.Version
	err = e.inTx(func(tx pgx.Tx) error { _, err := SaveItemsTx(ctx, tx, fresh); return err })
	if !errors.Is(err, ErrTransitionRefused) {
		t.Fatalf("box of a cancelled subscription: want ErrTransitionRefused, got %v", err)
	}
}

// TestShopSub_TransitionJournalAndLifecycle drives TransitionTx: the
// lifecycle grows on cancel and resume, the resume clears the cancel fields
// and the journal keeps them, and a stale row is refused.
func TestShopSub_TransitionJournalAndLifecycle(t *testing.T) {
	e := newSubEnv(t, stocks{a: 50, b: 50, gift: 0})
	ctx := context.Background()
	started := e.start(e.email(), []ItemChoice{{e.a, 3}}).Subscription
	active := e.activate(started)
	if active.LifecycleNo != started.LifecycleNo {
		t.Fatalf("the first payment must not start a new lifecycle: %d -> %d", started.LifecycleNo, active.LifecycleNo)
	}
	cancelled := e.transition(active.ID, StatusChange{To: StatusCancelled, Actor: Actor{Type: ActorBuyer}, CancelChannel: CancelBuyerPage})
	if cancelled.LifecycleNo != active.LifecycleNo+1 || cancelled.CancelNoticeAt == nil || cancelled.NextChargeAt != nil {
		t.Fatalf("cancel: %+v", cancelled)
	}
	resumed := e.transition(active.ID, StatusChange{To: StatusActive, Actor: Actor{Type: ActorOperator, ID: "op"}})
	if resumed.LifecycleNo != cancelled.LifecycleNo+1 || resumed.CancelNoticeAt != nil || resumed.CancelChannel != nil {
		t.Fatalf("resume: %+v", resumed)
	}
	events, err := gen.New(e.pool).ListShopSubscriptionEvents(ctx, active.ID)
	if err != nil {
		t.Fatal(err)
	}
	// data is jsonb: compare decoded values, never the text Postgres prints.
	var sawCancel, sawKept bool
	for _, ev := range events {
		if ev.Kind != EventStatusChanged {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("journal data: %v", err)
		}
		sawCancel = sawCancel || (ev.Channel == CancelBuyerPage && data["to"] == StatusCancelled)
		sawKept = sawKept || data["previous_cancel_channel"] == CancelBuyerPage
	}
	if !sawCancel || !sawKept {
		for _, ev := range events {
			t.Logf("event %d %s channel=%q data=%s", ev.Seq, ev.Kind, ev.Channel, ev.Data)
		}
		t.Fatalf("journal lacks the cancel (%v) or the cleared values (%v): %d events", sawCancel, sawKept, len(events))
	}
	err = e.inTx(func(tx pgx.Tx) error {
		_, err := TransitionTx(ctx, tx, active, StatusChange{To: StatusPastDue, Actor: Actor{Type: ActorSystem}})
		return err
	})
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale row: want ErrVersionConflict, got %v", err)
	}
	// The journal hatch is scoped to one subscription.
	other := e.start("other-"+e.suffix+"@example.com", []ItemChoice{{e.b, 3}}).Subscription
	err = e.inTx(func(tx pgx.Tx) error {
		if _, err := PurgeJournalTx(ctx, tx, active.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM shop_subscription_events WHERE subscription_id = $1`, other.ID)
		return err
	})
	if err == nil {
		t.Fatal("purging one subscription opened the journal of another")
	}
}

// TestShopSub_GiftClaimSurvivesRetryOfCycleOne: a new attempt of the first
// cycle keeps its own gift claim; another subscription of the same buyer
// gets no gift.
func TestShopSub_GiftClaimSurvivesRetryOfCycleOne(t *testing.T) {
	e := newSubEnv(t, stocks{a: 50, b: 50, gift: 5})
	ctx := context.Background()
	res := e.start(e.email(), []ItemChoice{{e.a, 3}})
	first, err := e.placeOrder(ctx, res.Subscription, res.Cycle, true)
	if err != nil || !first.GiftAdded {
		t.Fatalf("first attempt: %+v %v", first, err)
	}
	// The attempt fails and its order closes; the next attempt of cycle 1.
	e.exec(`UPDATE shop_orders SET status = 'expired' WHERE id = $1`, first.Order.ID)
	retry, err := e.placeOrder(ctx, res.Subscription, res.Cycle, true)
	if err != nil || !retry.GiftAdded {
		t.Fatalf("retry of cycle 1 lost its gift: added=%v skipped=%q err=%v", retry.GiftAdded, retry.GiftSkipped, err)
	}
	var claims int
	if err := e.pool.QueryRow(ctx, `SELECT count(*)::int FROM shop_subscription_gift_claims WHERE subscription_id = $1`,
		res.Subscription.ID).Scan(&claims); err != nil || claims != 2 {
		t.Fatalf("claims = %d %v", claims, err)
	}
	second := e.start(e.email(), []ItemChoice{{e.b, 3}})
	again, err := e.placeOrder(ctx, second.Subscription, second.Cycle, true)
	if err != nil || again.GiftAdded || again.GiftSkipped != shop.GiftSkippedAlreadyClaimed {
		t.Fatalf("a second subscription of the same buyer: added=%v skipped=%q err=%v", again.GiftAdded, again.GiftSkipped, err)
	}
}

// TestShopSub_BadPinnedAddressBlocksTheCycle: an address the shop's rule
// refuses blocks the order with a typed reason, never a plain 422.
func TestShopSub_BadPinnedAddressBlocksTheCycle(t *testing.T) {
	e := newSubEnv(t, stocks{a: 50, b: 50, gift: 0})
	ctx := context.Background()
	res := e.start(e.email(), []ItemChoice{{e.a, 3}})
	e.exec(`UPDATE shop_subscription_addresses SET ship_postal = '12' WHERE subscription_id = $1`, res.Subscription.ID)
	_, err := e.placeOrder(ctx, res.Subscription, res.Cycle, false)
	b, ok := shop.AsSubscriptionBlocked(err)
	if !ok || b.Reason != shop.SubscriptionBlockInvalidAddress || b.Code != "shop.invalid_postal" {
		t.Fatalf("want an invalid_address block, got %v", err)
	}
}
