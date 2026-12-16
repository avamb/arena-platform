//go:build integration

// shop_subscription.email against a live database (DATABASE_URL, like
// presentation_integration_test.go): a letter is sent once per key, payment
// letters print the attempt's order and not the subscription's later state,
// a payment-link reminder is dropped once the link closed, and the cancel
// link of the footer opens the subscription.
package delivery

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/email"
	"github.com/abhteam/arena_new/apps/backend/internal/adapters/postgres/gen"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/shopsub"
)

const ssubLinkKey = "shop-sub-email-test-key-0123456789abcdef"

type ssubSender struct {
	mu   sync.Mutex
	sent []email.Message
}

func (s *ssubSender) Send(_ context.Context, m email.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, m)
	return nil
}

func (s *ssubSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

type ssubFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	ctx     context.Context
	org     uuid.UUID
	plan    uuid.UUID
	sub     uuid.UUID
	variant uuid.UUID
	sender  *ssubSender
	handle  func(context.Context, []byte) error
}

func (f *ssubFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("fixture: %v\n%s", err, sql)
	}
}

func (f *ssubFixture) id(sql string, args ...any) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&id); err != nil {
		f.t.Fatalf("fixture: %v\n%s", err, sql)
	}
	return id
}

func newSSubFixture(t *testing.T) *ssubFixture {
	pool := presentationPool(t)
	ctx := context.Background()
	f := &ssubFixture{t: t, pool: pool, ctx: ctx, sender: &ssubSender{}}
	slug := "ssub-" + uuid.NewString()[:8]
	org, err := gen.New(pool).InsertOrganization(ctx, "Sub Letters "+slug, slug, "IL", "en", 1200)
	if err != nil {
		t.Fatalf("InsertOrganization: %v", err)
	}
	f.org = org.ID
	f.exec(`UPDATE organizations SET contact_email = 'seller@example.test' WHERE id = $1`, f.org)
	product := f.id(`INSERT INTO shop_products (org_id, slug, title, status) VALUES ($1, $2, 'Snapshot A', 'active') RETURNING id`, f.org, slug)
	f.variant = f.id(`INSERT INTO shop_variants (product_id, price_minor) VALUES ($1, 1000) RETURNING id`, product)
	f.plan = f.id(`INSERT INTO shop_subscription_plans (org_id, slug, title, state, currency, timezone, max_cycle_minor)
		VALUES ($1, $2, 'Monthly box', 'active', 'ILS', 'Asia/Jerusalem', 1000000) RETURNING id`, f.org, slug)
	f.sub = f.id(`INSERT INTO shop_subscriptions (org_id, plan_id, status, payment_mode, currency, buyer_name, buyer_email,
		buyer_email_norm, locale, anchor_day, next_charge_at, age_confirmed_at, age_confirmed_min, consent_at,
		consent_terms_version, consent_text_sha256)
		VALUES ($1, $2, 'active', 'link', 'ILS', 'Buyer One', 'buyer@example.test', 'buyer@example.test', 'en', 5,
		now() + interval '20 days', now(), 18, now(), 1, 'sha') RETURNING id`, f.org, f.plan)
	set := f.id(`INSERT INTO shop_subscription_item_sets (subscription_id, from_cycle_no, box_size, shipping_fee_minor)
		VALUES ($1, 1, 3, 0) RETURNING id`, f.sub)
	f.exec(`INSERT INTO shop_subscription_items (item_set_id, variant_id, qty, unit_price_minor) VALUES ($1, $2, 3, 1000)`, set, f.variant)
	t.Cleanup(func() {
		c := context.Background()
		tx, err := pool.Begin(c)
		if err == nil {
			_, _ = shopsub.PurgeJournalTx(c, tx, f.sub)
			_ = tx.Commit(c)
		}
		for _, sql := range []string{
			`DELETE FROM shop_subscription_charges WHERE cycle_id IN (SELECT id FROM shop_subscription_cycles WHERE subscription_id = $1)`,
			`DELETE FROM shop_order_items WHERE order_id IN (SELECT id FROM shop_orders WHERE org_id = $2)`,
			`DELETE FROM shop_orders WHERE org_id = $2`,
			`DELETE FROM payment_intents WHERE org_id = $2`,
			`DELETE FROM shop_subscription_cycles WHERE subscription_id = $1`,
			`DELETE FROM shop_subscription_item_sets WHERE subscription_id = $1`,
			`DELETE FROM shop_subscriptions WHERE id = $1`,
			`DELETE FROM shop_subscription_plans WHERE org_id = $2`,
			`DELETE FROM shop_variants WHERE product_id IN (SELECT id FROM shop_products WHERE org_id = $2)`,
			`DELETE FROM shop_products WHERE org_id = $2`,
			`DELETE FROM organizations WHERE id = $2`,
		} {
			_, _ = pool.Exec(c, sql, f.sub, f.org)
		}
	})
	f.handle = NewShopSubEmailHandler(ShopSubEmailOptions{
		HandlerOptions: HandlerOptions{Sender: f.sender},
		DB:             pool,
		ShopBaseURL:    "https://shop.example",
		LinkKey:        ssubLinkKey,
		Now:            time.Now,
	})
	return f
}

func (f *ssubFixture) send(p shopsub.LetterPayload) error {
	p.SubscriptionID, p.OrgID = f.sub.String(), f.org.String()
	raw, _ := json.Marshal(p)
	return f.handle(f.ctx, raw)
}

func (f *ssubFixture) run(p shopsub.LetterPayload) {
	f.t.Helper()
	if err := f.send(p); err != nil {
		f.t.Fatalf("handler: %v", err)
	}
}

func (f *ssubFixture) cycle(no int, state string) uuid.UUID {
	return f.id(`INSERT INTO shop_subscription_cycles (subscription_id, cycle_no, period_month, charge_at, state)
		VALUES ($1, $2::int, (date_trunc('month', now()) + make_interval(months => $2::int))::date, now() + interval '3 days', $3) RETURNING id`,
		f.sub, no, state)
}

// attempt is a link attempt with its order (one line "Snapshot A" × 3) and
// payment intent.
func (f *ssubFixture) attempt(cycle uuid.UUID, state, orderStatus string, expires time.Time) uuid.UUID {
	pi := f.id(`INSERT INTO payment_intents (id, org_id, provider, provider_payment_id, amount, currency, state, hosted_checkout_url)
		VALUES (gen_random_uuid(), $1, 'allpay', gen_random_uuid()::text, 3000, 'ILS', 'created', 'https://pay.example/page') RETURNING id`, f.org)
	token := strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	order := f.id(`INSERT INTO shop_orders (org_id, order_token, status, origin, delivery_kind, subscription_cycle_id, currency,
		subtotal, total, payment_intent_id, buyer_email, buyer_name, expires_at, paid_at)
		VALUES ($1, $2, $3, 'subscription', 'none', $4, 'ILS', 3000, 3000, $5, 'buyer@example.test', 'Buyer One', $6,
		CASE WHEN $3 = 'paid' THEN now() END) RETURNING id`, f.org, token, orderStatus, cycle, pi, expires)
	if err := gen.New(f.pool).InsertShopOrderItem(f.ctx, gen.ShopOrderItemRow{OrderID: order, VariantID: &f.variant,
		ProductTitle: "Snapshot A", Qty: 3, UnitPriceMinor: 1000, TotalMinor: 3000}); err != nil {
		f.t.Fatalf("order item: %v", err)
	}
	return f.id(`INSERT INTO shop_subscription_charges (cycle_id, attempt_no, lifecycle_no, kind, payment_intent_id, shop_order_id, state)
		VALUES ($1, 1, 1, 'link', $2, $3, $4) RETURNING id`, cycle, pi, order, state)
}

func (f *ssubFixture) journalCount(kind string) int {
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM shop_subscription_events WHERE subscription_id = $1 AND kind = $2`,
		f.sub, kind).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestShopSubEmail_NoDuplicateOnReplay(t *testing.T) {
	f := newSSubFixture(t)
	f.exec(`UPDATE shop_subscriptions SET status = 'paused', pause_reason = 'operator', next_charge_at = NULL WHERE id = $1`, f.sub)
	p := shopsub.LetterPayload{Kind: shopsub.EmailKindPaused, EventID: uuid.NewString()}
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- f.send(p)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("handler: %v", err)
		}
	}
	f.run(p)
	if n := f.sender.count(); n != 1 {
		t.Fatalf("sent %d letters for one event; want 1", n)
	}
	if n := f.journalCount(shopsub.EventLetterSent); n != 1 {
		t.Fatalf("letter_sent entries %d; want 1", n)
	}
	// Another event of the same kind is another letter.
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindPaused, EventID: uuid.NewString()})
	if n := f.sender.count(); n != 2 {
		t.Fatalf("sent %d letters for two events; want 2", n)
	}
}

func TestShopSubEmail_UsesOrderSnapshotAfterChange(t *testing.T) {
	f := newSSubFixture(t)
	cy := f.cycle(2, "paid")
	charge := f.attempt(cy, "succeeded", "paid", time.Now().Add(time.Hour))
	// After the payment the buyer changes the box and the product is renamed:
	// the paid letter still prints what was paid.
	f.exec(`UPDATE shop_products SET title = 'Renamed B' WHERE org_id = $1`, f.org)
	f.exec(`UPDATE shop_subscription_items SET qty = 6 WHERE item_set_id IN (SELECT id FROM shop_subscription_item_sets WHERE subscription_id = $1)`, f.sub)
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindPaid, EventID: charge.String()})
	if f.sender.count() != 1 {
		t.Fatalf("sent %d letters; want 1", f.sender.count())
	}
	m := f.sender.sent[0]
	if !strings.Contains(m.TextBody, "Snapshot A") || strings.Contains(m.TextBody, "Renamed B") || !strings.Contains(m.TextBody, "× 3") {
		t.Fatalf("the paid letter does not print the order's snapshot:\n%s", m.TextBody)
	}
}

func TestShopSubEmail_ReminderSkippedWhenLinkClosed(t *testing.T) {
	f := newSSubFixture(t)
	cy := f.cycle(2, "dunning")
	charge := f.attempt(cy, "link_closed", "expired", time.Now().Add(48*time.Hour))
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindPayLink, Purpose: shopsub.PurposeReminder, EventID: charge.String()})
	if n := f.sender.count(); n != 0 {
		t.Fatalf("a reminder of a closed link was sent (%d)", n)
	}
	// The same reminder of an open link goes out, with the page.
	cy2 := f.cycle(3, "dunning")
	open := f.attempt(cy2, "link_open", "pending_payment", time.Now().Add(48*time.Hour))
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindPayLink, Purpose: shopsub.PurposeReminder, EventID: open.String()})
	if n := f.sender.count(); n != 1 || !strings.Contains(f.sender.sent[0].TextBody, "https://pay.example/page") {
		t.Fatalf("the reminder of an open link: %d letters", n)
	}
}

func TestShopSubEmail_CancelLinkWorks(t *testing.T) {
	f := newSSubFixture(t)
	notice := time.Now().Add(-time.Hour).UTC()
	data, _ := json.Marshal(map[string]any{"status": "cancelled", "in_flight": 1, "revoking": 0, "unsent": 0, "cancel_notice_at": notice})
	event := f.id(`INSERT INTO shop_subscription_events (subscription_id, kind, actor_type, data)
		VALUES ($1, 'payments_stopped', 'buyer', $2) RETURNING id`, f.sub, data)
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindCancelled, EventID: event.String()})
	if f.sender.count() != 1 {
		t.Fatalf("sent %d letters; want 1", f.sender.count())
	}
	body := f.sender.sent[0].TextBody
	i := strings.Index(body, "https://shop.example/")
	if i < 0 {
		t.Fatalf("no subscription link in the letter:\n%s", body)
	}
	link := strings.Fields(body[i:])[0]
	frag := link[strings.Index(link, "#")+1:]
	signer := shopsub.NewLinkSigner(ssubLinkKey)
	parsed, err := signer.Parse(frag)
	if err != nil {
		t.Fatalf("the cancel link does not verify: %v", err)
	}
	got, err := shopsub.SubscriptionByLink(f.ctx, f.pool, parsed)
	if err != nil || got.ID != f.sub {
		t.Fatalf("the cancel link opens %v (%v); want the subscription", got.ID, err)
	}
	if !strings.Contains(body, "Effective from") || !strings.Contains(body, "still being processed") {
		t.Fatalf("no effective time or started-payment line in the letter:\n%s", body)
	}
}

func (f *ssubFixture) event(kind string, data map[string]any) uuid.UUID {
	raw, _ := json.Marshal(data)
	return f.id(`INSERT INTO shop_subscription_events (subscription_id, kind, actor_type, data)
		VALUES ($1, $2, 'system', $3) RETURNING id`, f.sub, kind, raw)
}

func TestShopSubEmail_SkippedReadsTheEvent(t *testing.T) {
	f := newSSubFixture(t)
	month := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	skip := f.event(shopsub.EventSkipped, map[string]any{"period_month": month, "skips_left": 1})
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindSkipped, EventID: skip.String()})
	undo := f.event(shopsub.EventUnskipped, map[string]any{"period_month": month, "skips_left": 2})
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindSkipped, EventID: undo.String()})
	if f.sender.count() != 2 {
		t.Fatalf("sent %d letters; want 2", f.sender.count())
	}
	first, second := f.sender.sent[0].TextBody, f.sender.sent[1].TextBody
	if !strings.Contains(first, "Month skipped — 03.2027") || !strings.Contains(first, "Skips left — 1") {
		t.Fatalf("skip letter:\n%s", first)
	}
	if !strings.Contains(second, "Skip undone — 03.2027") || !strings.Contains(second, "Skips left — 2") {
		t.Fatalf("unskip letter:\n%s", second)
	}
}

func TestShopSubEmail_BlockedOncePerCycleAndReason(t *testing.T) {
	f := newSSubFixture(t)
	cy := f.cycle(2, "scheduled")
	f.exec(`UPDATE shop_subscription_cycles SET state = 'blocked', block_reason = 'out_of_stock' WHERE id = $1`, cy)
	p := shopsub.LetterPayload{Kind: shopsub.EmailKindBlocked, EventID: cy.String(), Purpose: shopsub.BlockOutOfStock}
	f.run(p)
	f.run(p) // the hourly re-block queues nothing new; a replayed job sends nothing
	if n := f.sender.count(); n != 1 || !strings.Contains(f.sender.sent[0].TextBody, "out of stock") {
		t.Fatalf("blocked letters %d", n)
	}
	// A month settled before the letter left is not mailed.
	cy2 := f.cycle(3, "skipped")
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindBlocked, EventID: cy2.String(), Purpose: shopsub.BlockOutOfStock})
	if n := f.sender.count(); n != 1 {
		t.Fatalf("a settled month was mailed (%d)", n)
	}
}

func TestShopSubEmail_PaymentFailedUsesTheRecordedRetryDate(t *testing.T) {
	f := newSSubFixture(t)
	cy := f.cycle(2, "dunning")
	charge := f.attempt(cy, "declined", "expired", time.Now().Add(time.Hour)).String()
	p := shopsub.LetterPayload{Kind: shopsub.EmailKindPaymentFailed, EventID: charge}
	retry := time.Date(2027, 4, 9, 7, 0, 0, 0, time.UTC)
	f.event(shopsub.EventLetterQueued, map[string]any{"key": shopsub.LetterKey(p), "letter": p.Kind, "retry_at": retry})
	f.run(p)
	if n := f.sender.count(); n != 1 || !strings.Contains(f.sender.sent[0].TextBody, "Next attempt — 09.04.2027") {
		t.Fatalf("payment failed letters %d", n)
	}
	// Re-checked at send time: a month that left dunning is not announced.
	cy2 := f.cycle(3, "paid")
	charge2 := f.attempt(cy2, "declined", "expired", time.Now().Add(time.Hour)).String()
	p2 := shopsub.LetterPayload{Kind: shopsub.EmailKindPaymentFailed, EventID: charge2}
	f.event(shopsub.EventLetterQueued, map[string]any{"key": shopsub.LetterKey(p2), "letter": p2.Kind, "retry_at": retry})
	f.run(p2)
	if n := f.sender.count(); n != 1 {
		t.Fatalf("a refusal of a settled month was mailed (%d)", n)
	}
}

func TestShopSubEmail_CreatedTakesTheNextDateFromTheEvent(t *testing.T) {
	f := newSSubFixture(t)
	cy := f.cycle(1, "paid")
	charge := f.attempt(cy, "succeeded", "paid", time.Now().Add(time.Hour))
	next := time.Date(2027, 5, 5, 7, 0, 0, 0, time.UTC)
	f.event(shopsub.EventChargeSucceeded, map[string]any{"charge_id": charge.String(), "next_charge_at": next})
	// The subscription moved on since (a later change): the letter keeps the event's date.
	f.exec(`UPDATE shop_subscriptions SET next_charge_at = '2030-01-01T00:00:00Z' WHERE id = $1`, f.sub)
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindCreated, EventID: charge.String()})
	if n := f.sender.count(); n != 1 || !strings.Contains(f.sender.sent[0].TextBody, "Next payment — 05.05.2027") {
		t.Fatalf("created letter: %d", n)
	}
}

func TestShopSubEmail_CardChangedSentOncePerEvent(t *testing.T) {
	f := newSSubFixture(t)
	ev := f.event(shopsub.EventCardSaved, map[string]any{"state": "pending"})
	p := shopsub.LetterPayload{Kind: shopsub.EmailKindCardChanged, EventID: ev.String()}
	f.run(p)
	f.run(p)
	if n := f.sender.count(); n != 1 {
		t.Fatalf("card changed letters %d", n)
	}
}

func TestShopSubEmail_PausedAndResumedRecheckedAtSend(t *testing.T) {
	f := newSSubFixture(t)
	// The subscription is active again by the time the paused letter runs.
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindPaused, EventID: uuid.NewString()})
	if n := f.sender.count(); n != 0 {
		t.Fatalf("a stale paused letter was sent (%d)", n)
	}
	next := time.Date(2027, 6, 5, 7, 0, 0, 0, time.UTC)
	ev := f.event(shopsub.EventStatusChanged, map[string]any{"from": "paused", "to": "active", "next_charge_at": next})
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindResumed, EventID: ev.String()})
	if n := f.sender.count(); n != 1 || !strings.Contains(f.sender.sent[0].TextBody, "Next payment — 05.06.2027") {
		t.Fatalf("resumed letter: %d", n)
	}
	f.exec(`UPDATE shop_subscriptions SET status = 'paused', pause_reason = 'operator', next_charge_at = NULL WHERE id = $1`, f.sub)
	ev2 := f.event(shopsub.EventStatusChanged, map[string]any{"from": "paused", "to": "active", "next_charge_at": next})
	f.run(shopsub.LetterPayload{Kind: shopsub.EmailKindResumed, EventID: ev2.String()})
	if n := f.sender.count(); n != 1 {
		t.Fatalf("a resumed letter of a paused subscription was sent (%d)", n)
	}
}
